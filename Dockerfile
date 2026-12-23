# artist-alley — production image.
#
# Single artifact: the Go binary with the SvelteKit frontend baked in
# via //go:embed (-tags embed_web). Multi-arch ready via docker buildx
# — set TARGETOS / TARGETARCH on the build to pick a platform.
#
# Stages
#   web-build   build the SvelteKit bundle (npm ci + npm run build)
#   go-build    compile the Go binary with the embedded bundle
#   runtime     minimal Alpine + non-root user + the binary
#
# Layer caching follows the canonical Go + npm patterns: copy lock
# files first to cache the deps install layer, copy sources after.
#
# Build args
#   GO_VERSION       Go toolchain image tag (default: pin in sync with
#                    app/go.mod's `go` directive)
#   NODE_VERSION     Node toolchain image tag
#   BUILD_VERSION    embedded into the binary via `-X main.Version=`

# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26
ARG NODE_VERSION=24

# ---- web-build ------------------------------------------------------------
#
# BUILDPLATFORM = the host running buildx (not the target). The
# SvelteKit bundle is platform-agnostic so we always build it on the
# host to avoid emulation overhead for arm64 cross-builds.

FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS web-build

WORKDIR /web

# Lockfile first → install layer caches across source changes.
COPY web/package.json web/package-lock.json* ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --no-audit --no-fund

# The OpenAPI spec lives outside web/ but is needed by the
# `generate:api` step that runs as a postinstall hook. Mount it at the
# path the script expects.
COPY app/api/openapi.yaml /opt/openapi.yaml
ENV AA_OPENAPI_SPEC=/opt/openapi.yaml

COPY web/ ./
RUN npm run build

# ---- go-build -------------------------------------------------------------
#
# Debian-bookworm base instead of alpine: the WebP variant encoder
# (chai2010/webp) is cgo'd against libwebp, and matching glibc on
# both build and runtime keeps the binary portable. We still build
# on $BUILDPLATFORM and emit for $TARGETPLATFORM; cross-arch builds
# need the appropriate libwebp-dev:arch — buildx pulls it via
# Debian's multiarch when TARGETARCH != $(dpkg --print-architecture).

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-bookworm AS go-build

ARG TARGETOS
ARG TARGETARCH
ARG BUILD_VERSION=dev

# Build-time C toolchain + libwebp headers for chai2010/webp. The
# go-build stage is pinned to $BUILDPLATFORM (host amd64) for speed
# — Go itself cross-compiles fine — but cgo shells out to `cc`,
# which must match TARGETARCH. A native build installs only native
# packages. The amd64 -> arm64 cross build then adds the arm64
# architecture and installs the cross-gcc + arch-scoped libwebp-dev.
#
# libc6 is Multi-Arch: same, so libc6:arm64 must be exactly the native
# libc6 version. APT's own candidate for it can differ from the native
# one while Debian publishes the two architectures at different times
# (a security update reaching one first), and then nothing installs.
# So the native install runs first, under the normal sources, and
# libc6:arm64 is requested at the version it left; never a downgrade.
#
# pkg-config is what chai2010/webp uses to resolve the lib at link
# time. `PKG_CONFIG_PATH` picks the right per-arch lib pkgconfig dir.
RUN apt-get update && apt-get install -y --no-install-recommends \
        gcc libc6-dev pkg-config libwebp-dev \
 && host="$(dpkg --print-architecture)" \
 && if [ "${TARGETARCH}" != "${host}" ]; then \
      [ "${host}/${TARGETARCH}" = amd64/arm64 ] \
        || { echo "unsupported cross build ${host} -> ${TARGETARCH}" >&2; exit 1; } \
      && libc="$(dpkg-query -W -f='${Version}' libc6)" \
      && dpkg --add-architecture arm64 \
      && apt-get update \
      && apt-get install -y --no-install-recommends \
           gcc-aarch64-linux-gnu libc6-dev-arm64-cross \
           "libc6:arm64=${libc}" libwebp-dev:arm64; \
    fi \
 && rm -rf /var/lib/apt/lists/*

WORKDIR /src/app

# Module download caches independently from sources.
COPY app/go.mod app/go.sum* ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Sources, then the embedded frontend. The Go //go:embed directive
# reads from app/internal/http/static_assets/; copy the SvelteKit
# output into that directory so the next `go build` picks it up.
COPY app/ ./
COPY --from=web-build /web/build/ ./internal/http/static_assets/

# Per-arch cc + pkg-config selection. amd64 uses host gcc; arm64
# uses the aarch64-linux-gnu cross-gcc so cgo can assemble the
# arm64 .S emitted by mscrnt/webp.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    case "${TARGETARCH}" in \
      amd64) CC=gcc                    PKG_CFG=/usr/lib/x86_64-linux-gnu/pkgconfig ;; \
      arm64) CC=aarch64-linux-gnu-gcc  PKG_CFG=/usr/lib/aarch64-linux-gnu/pkgconfig ;; \
      *) echo "unsupported TARGETARCH=${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && CGO_ENABLED=1 CC=$CC PKG_CONFIG_PATH=$PKG_CFG \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
      -trimpath \
      -tags embed_web \
      -ldflags "-s -w -X main.Version=${BUILD_VERSION}" \
      -o /out/aa \
      ./cmd/aa

# The format identification helper (#1594): a separate static binary the
# server starts per identification, so the parser never runs in its
# process. Pure Go (CGO off), with the reviewed signature embedded; no
# signature is fetched or built here.
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
      -trimpath \
      -ldflags "-s -w" \
      -o /out/aa-format-identify \
      ./cmd/aa-format-identify

# ---- threejs-deps ---------------------------------------------------------
#
# The headless three.js preview worker's node_modules (puppeteer + three)
# for preview.model's 3D renderer (#498, ADR 0069). Multi-arch: buildx
# resolves node:24-bookworm-slim per TARGETPLATFORM, so the node binary +
# modules copied into the runtime below match the target arch. Puppeteer's
# bundled Chromium download is skipped — the runtime uses the apt
# `chromium` package, which exists on amd64 AND arm64. That is why arm64
# has 3D previews at all: the Blender tarball it replaced (#500) was
# x64-glibc only, so arm64 images shipped with no 3D renderer.

FROM node:${NODE_VERSION}-bookworm-slim AS threejs-deps
WORKDIR /app/threejs
ENV PUPPETEER_SKIP_DOWNLOAD=1
COPY scripts/threejs/package.json scripts/threejs/package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund

# ---- runtime --------------------------------------------------------------
#
# Debian-slim instead of Alpine: the binary is cgo'd against libwebp
# so it dynamically links libwebp.so.7 at runtime. Final image is
# larger with the 3D preview stack (Chromium + Node) baked in, but
# still one artifact that renders every preview kind. Curl stays for
# the HEALTHCHECK below.

FROM debian:bookworm-slim AS runtime

# These four are what an image built straight from this tree carries, and
# what `edge.yml` inherits for any key it does not pass as a `--label`.
# Tagged releases are labelled by docker/metadata-action in `release.yml`,
# whose `--label` args override a Dockerfile LABEL of the same key. It pins
# `description` and `licenses` explicitly, so the description below must
# stay byte-identical to the value pinned there, or edge and tagged images
# disagree about what they are (#1091). The GitHub repo description is a
# separate public setting and no longer feeds the tagged-image description;
# `title` still comes from the repo name, which matches the value here.
LABEL org.opencontainers.image.title="artist-alley"
LABEL org.opencontainers.image.description="Self-hosted art review and archive for game studios - artist-first, AGPL-3.0, Go + Postgres + SvelteKit."
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
LABEL org.opencontainers.image.source="https://github.com/Artist-Alley-Org/artist-alley"

# chromium: headless renderer for the three.js preview worker (#498). The
# apt package pulls its full runtime dep tree (nss, gtk, fonts, libgbm, …)
# so puppeteer launches it on SwiftShader software WebGL — no GPU. Present
# on amd64 AND arm64, so this stage is now arch-uniform: #500 removed the
# amd64-only Blender block that used to make it differ per platform, along
# with the GL/X libs (libgl1, libegl1, libxrender1, libxi6, libxxf86vm1,
# libxfixes3, libxkbcommon0, libxext6, libsm6, libice6) that existed
# solely for Blender's dlopens. Chromium brings the X/GL libs it needs
# through its own dependency tree. Those are RENDER-time dependencies, so
# a green build proves nothing about them — scripts/threejs/smoke.mjs,
# which CI runs against this image, is what actually proves it.
#
# tini: PID 1, so the orphaned grandchildren of a render get reaped
# (#890) — see the ENTRYPOINT at the bottom of this stage.
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates tzdata curl libwebp7 tini \
        ffmpeg librsvg2-bin poppler-utils ghostscript imagemagick unar \
        chromium \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --system app && useradd --system --gid app --no-create-home app \
 && mkdir -p /var/lib/aa-storage \
 && chown app:app /var/lib/aa-storage

# three.js preview worker (#498): Node runtime + node_modules + script.
# The Go ModelHandler defaults ThreeJSScript to /app/threejs/worker.mjs.
# Since #500 this is the ONLY 3D renderer in the image — Blender is gone
# (it was 1.3 GB of a 3.64 GB image and, once #498 routed every renderable
# format here, nothing called it) and comes back as an opt-in converter
# plugin for proprietary formats, #499. See ADR 0069, amended.
COPY --from=threejs-deps /usr/local/bin/node /usr/local/bin/node
COPY --from=threejs-deps --chown=app:app /app/threejs/node_modules /app/threejs/node_modules
COPY --chown=app:app scripts/threejs/worker.mjs scripts/threejs/render.html \
                     scripts/threejs/smoke.mjs scripts/threejs/package.json /app/threejs/
# The load path + lighting constants render.html imports are the web
# app's own modules (#689) — worker.mjs serves this directory at
# /shared/. Their canonical home is web/src/lib/3d/ because that is the
# one directory both build worlds can reach (the dev web container
# bind-mounts only ./web).
COPY --chown=app:app web/src/lib/3d/modelLoader.js web/src/lib/3d/defaultLighting.js \
                     /app/threejs/shared/
ENV PUPPETEER_SKIP_DOWNLOAD=1 \
    PUPPETEER_EXECUTABLE_PATH=/usr/bin/chromium

# Cap glibc's malloc arenas (#887).
#
# The binary is cgo'd: chai2010/webp compiles libwebp's C in, and every
# WebP variant the preview ladder writes allocates through glibc rather
# than the Go heap. glibc gives each thread its own arena, up to
# 8 × ncores — 192 on the 24-core CI host — and it only ever trims the
# MAIN arena's top. So the per-thread arenas grow to the storm's high
# water and stay there: measured 1.02 GB of non-Go anonymous RSS still
# resident at idle, with the Go heap collected down to 165 MB and every
# child process gone. With MALLOC_ARENA_MAX=2 the same storm settles at
# 0.14 GB, and it costs nothing measurable in time (163 s against 158 s
# for the rebuild, inside run-to-run spread).
#
# This is glibc-only. It works here because the runtime stage is
# debian-bookworm-slim (glibc 2.36, `ldd --version` inside the image);
# on a musl base it would be silently ignored, so an Alpine rebase has
# to re-measure rather than assume this line still does something.
ENV MALLOC_ARENA_MAX=2

USER app
WORKDIR /app

COPY --from=go-build --chown=app:app /out/aa /app/aa
# Format identification helper (#1594) at its fixed path, root-owned so
# the app user cannot replace it, with its attribution notice.
COPY --from=go-build /out/aa-format-identify /usr/local/libexec/artist-alley/aa-format-identify
COPY app/internal/formatid/signature/NOTICE /usr/share/doc/artist-alley/formatid/NOTICE

ENV AA_HTTP_ADDR=":8080" \
    AA_STORAGE_BACKEND="fs" \
    AA_STORAGE_FS_ROOT="/var/lib/aa-storage"

EXPOSE 8080
VOLUME ["/var/lib/aa-storage"]

# Lightweight HTTP health check against /healthz (the Go server's
# liveness endpoint).
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s --retries=3 \
  CMD curl -fsS http://127.0.0.1:8080/healthz || exit 1

# tini as PID 1 rather than /app/aa directly (#890).
#
# The preview pipeline spawns process TREES, not single children:
# node → headless chromium → chrome_crashpad_handler, plus ffmpeg,
# ghostscript, pdftoppm, unar and ImageMagick. os/exec reaps the DIRECT
# child of each exec.Command; the grandchildren those children leave
# behind are orphaned and reparented to PID 1. With the Go binary as
# PID 1 nothing ever called wait() for them, so one measured render
# storm ended with 328 zombies climbing monotonically — and a container
# that runs for weeks walks into PID exhaustion, which surfaces as a
# fork failure somewhere unrelated rather than as "we leaked PIDs".
#
# Deliberately NOT a SIGCHLD reap loop inside the Go process. A
# wait4(-1, WNOHANG) loop in `aa` races os/exec's own Cmd.Wait for the
# same children: whichever call wakes first consumes the exit status
# and the loser gets ECHILD, so a FAILED ffmpeg run stops reporting its
# real exit code. That is a worse defect than the zombies. tini cannot
# hit that race — a process only reaps its own children, and `aa`'s
# subprocesses are tini's GRANDchildren. They reach tini only after
# being orphaned, which is after os/exec has finished with them.
#
# In the image rather than `init: true` in compose, because reaping is
# a property of this image: every deployment of it gets the fix, not
# only the operators who run our compose file.
ENTRYPOINT ["/usr/bin/tini", "--", "/app/aa"]
