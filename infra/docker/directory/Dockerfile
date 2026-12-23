# artist-alley federation directory image (#1520).
#
# The reference directory server, app/cmd/aa-directory, implementing
# docs/spec/federation-directory/v1.md, as one small unprivileged service.
# Build from the repository root (the compose file next to this one does):
#
#   docker build -f infra/docker/directory/Dockerfile -t aa-directory:dev .
#
# Same shape as infra/docker/app/Dockerfile: a Go build stage, then a
# debian-slim runtime with tini as PID 1 and an in-image user whose UID/GID
# match the owner of the host data directory.

ARG GO_VERSION=1.26
ARG BUILD_VERSION=dev
# The runtime user's UID/GID. Set them to the owner of the host data
# directory so the bind-mounted store, key and token stay writable.
ARG UID=1000
ARG GID=1000

# ---- build stage ----------------------------------------------------------
FROM golang:${GO_VERSION}-bookworm AS build

WORKDIR /src/app

# Cache the module download layer separately from sources.
COPY app/go.mod app/go.sum* ./
RUN go mod download

COPY app/ ./

ARG BUILD_VERSION
ARG GOFLAGS=""
ARG GOMAXPROCS=""
# aa-directory is pure Go (no cgo), so the binary is static.
RUN CGO_ENABLED=0 GOOS=linux GOFLAGS="${GOFLAGS}" GOMAXPROCS="${GOMAXPROCS}" go build \
    -trimpath \
    -ldflags "-s -w -X main.Version=${BUILD_VERSION}" \
    -o /out/aa-directory \
    ./cmd/aa-directory

# ---- runtime stage --------------------------------------------------------
FROM debian:bookworm-slim AS runtime

ARG UID
ARG GID

# ca-certificates: TLS roots for any outbound HTTPS. curl: the compose
# healthcheck. tini: PID 1, so signals reach the server and it shuts down
# cleanly (store writes are atomic renames).
#
# The group is created only if GID is free: a host data directory owned by
# an existing group, such as 100 (users), reuses that group.
#
# /var/lib/aa-directory is the data directory: store.json, operator.pub,
# operator.priv and auth-token all live there. It is mounted from the host
# in deployment; the directory created here only matters if someone runs
# the image without a mount.
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl tini \
 && rm -rf /var/lib/apt/lists/* \
 && (getent group "${GID}" >/dev/null || groupadd --gid "${GID}" directory) \
 && useradd --uid "${UID}" --gid "${GID}" --no-create-home --shell /usr/sbin/nologin directory \
 && mkdir -p /var/lib/aa-directory \
 && chown "${UID}:${GID}" /var/lib/aa-directory \
 && chmod 0700 /var/lib/aa-directory

COPY --from=build /out/aa-directory /usr/local/bin/aa-directory

USER directory
WORKDIR /var/lib/aa-directory

EXPOSE 8090

# Fixed listener and data path. The operator's canonical HTTPS URL, name
# and contact are not baked in: the compose file passes them as flags,
# and the operator URL has no usable default (it is required there).
# DNS-TXT verification of registrations is always on: this image never
# passes --dev-skip-dns.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/aa-directory", "-addr=:8090", "-data=/var/lib/aa-directory"]
