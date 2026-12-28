// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

import (
	"bytes"
	"context"
	"image/color"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/auth"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/cache"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/openapi"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/posts"
)

// ---------------------------------------------------------------------------
// #1834: a post made while its audio is still processing must pick up the
// embedded title, artist, duration and cover once the job is done.
//
// Creating or opening the post caches it with the asset as it was then. The
// job wrote only the asset row, so every later read of the post, reloads
// included, kept the old copy until something else dropped it or the process
// restarted. Each test warms the post through the real read path first, runs
// the real Handle path, and reads again through the same posts handler.
//
// These tests set Caches themselves, so they do not cover the line in
// internal/http/server.go that sets it for the running server.
// ---------------------------------------------------------------------------

// audioPostFixture is one post holding one audio asset whose job has not run.
type audioPostFixture struct {
	rig     *previewTestRig
	owner   int64
	post    uuid.UUID
	asset   uuid.UUID
	hash    string
	handler *AudioHandler
}

func newAudioPostFixture(t *testing.T) *audioPostFixture {
	t.Helper()
	rig := newPreviewTestRig(t)
	id, hash := rig.seedPreviewAsset(t, "mp3", []byte("stand-in; the shims don't read it"))
	f := &audioPostFixture{rig: rig, asset: id, hash: hash, post: uuid.New()}

	// Cleanups outlive t.Context(), so they use their own.
	ctx := context.Background()
	if err := rig.pool.QueryRow(ctx,
		`INSERT INTO "user" (username, approved) VALUES ($1, 1) RETURNING ref`,
		"audio-post-"+uuid.NewString()[:8]).Scan(&f.owner); err != nil {
		t.Fatalf("seed owner: %v", err)
	}
	t.Cleanup(func() { _, _ = rig.pool.Exec(ctx, `DELETE FROM "user" WHERE ref = $1`, f.owner) })
	if _, err := rig.pool.Exec(ctx, `UPDATE assets SET owner_user_ref = $2 WHERE id = $1`, id, f.owner); err != nil {
		t.Fatalf("own asset: %v", err)
	}
	if _, err := rig.pool.Exec(ctx,
		`INSERT INTO posts (id, author_user_ref, title, visibility) VALUES ($1, $2, 'audio post', 'public')`,
		f.post, f.owner); err != nil {
		t.Fatalf("seed post: %v", err)
	}
	t.Cleanup(func() {
		_, _ = rig.pool.Exec(ctx, `DELETE FROM post_assets WHERE post_id = $1`, f.post)
		_, _ = rig.pool.Exec(ctx, `DELETE FROM posts WHERE id = $1`, f.post)
	})
	if _, err := rig.pool.Exec(ctx,
		`INSERT INTO post_assets (post_id, asset_id, sort_order) VALUES ($1, $2, 0)`, f.post, id); err != nil {
		t.Fatalf("seed member: %v", err)
	}

	shimDir := t.TempDir()
	wave, cover := filepath.Join(shimDir, "wave.png"), filepath.Join(shimDir, "cover")
	writeWaveformPNG(t, wave, 2048, 384)
	if err := os.WriteFile(cover, coverImage(t, "png", color.RGBA{0, 90, 90, 255}, color.RGBA{250, 200, 0, 255}), 0o600); err != nil {
		t.Fatalf("write cover fixture: %v", err)
	}
	h := NewAudioHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
	h.TempDir = t.TempDir()
	h.FFprobePath = writeShim(t, shimDir, "ffprobe", `
echo '{"format":{"duration":"12.5","tags":{"title":"Embedded Title","artist":"Embedded Artist"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3"},{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}]}'
`)
	h.FFmpegPath = writeShim(t, shimDir, "ffmpeg", `
for last; do :; done
case "$last" in
  *.png) cp '`+wave+`' "$last" ;;
  *) cp '`+cover+`' "$last" ;;
esac
`)
	f.handler = h
	return f
}

// audio reads the post through h, as GET /posts/{id} does, and returns its
// member's "audio" metadata, nil while there is none.
func (f *audioPostFixture) audio(t *testing.T, h *posts.Handler) map[string]any {
	t.Helper()
	ctx := auth.WithIdentity(t.Context(), &auth.Identity{UserRef: f.owner, AuthMethod: "session"})
	resp, err := h.GetPost(ctx, openapi.GetPostRequestObject{Id: openapi_types.UUID(f.post)})
	if err != nil {
		t.Fatalf("GetPost: %v", err)
	}
	got, ok := resp.(openapi.GetPost200JSONResponse)
	if !ok {
		t.Fatalf("GetPost returned %T, want 200", resp)
	}
	if len(got.Members) != 1 || got.Members[0].Asset == nil {
		t.Fatalf("the post does not show its one member: %+v", got.Members)
	}
	if got.Members[0].Asset.Metadata == nil {
		return nil
	}
	audio, _ := (*got.Members[0].Asset.Metadata)["audio"].(map[string]any)
	return audio
}

// warm caches the post in h and checks the copy predates the job.
func (f *audioPostFixture) warm(t *testing.T, h *posts.Handler) {
	t.Helper()
	if got := f.audio(t, h); got != nil {
		t.Fatalf("the post has audio metadata before the job ran: %v", got)
	}
}

// assertStored checks the job wrote the metadata to the asset row.
func (f *audioPostFixture) assertStored(t *testing.T) {
	t.Helper()
	var title string
	if err := f.rig.pool.QueryRow(t.Context(),
		`SELECT COALESCE(metadata #>> '{audio,tags,title}', '') FROM assets WHERE id = $1`, f.asset).Scan(&title); err != nil {
		t.Fatalf("read asset: %v", err)
	}
	if title != "Embedded Title" {
		t.Fatalf("stored audio title = %q, the job did not write its metadata", title)
	}
}

func assertEmbeddedAudio(t *testing.T, who string, got map[string]any) {
	t.Helper()
	tags, _ := got["tags"].(map[string]any)
	if tags["title"] != "Embedded Title" || tags["artist"] != "Embedded Artist" ||
		got["duration_s"] != 12.5 || got["has_cover"] != true {
		t.Errorf("%s: post audio metadata = %v, want the embedded title, artist, 12.5 s and a cover", who, got)
	}
}

func TestPreviewAudio_RefreshesPostsCachedBeforeTheJob(t *testing.T) {
	f := newAudioPostFixture(t)
	// The worker's own process. Its registry is not started, so nothing
	// can arrive by broadcast: the local copy must be gone when Handle
	// returns.
	local := cache.NewRegistry(f.rig.pool, f.rig.logger)
	localPosts := posts.NewHandler(f.rig.pool, f.rig.logger, local)
	f.handler.Caches = local
	// Another app process: its own pool, registry and cache. Start
	// returns once it is listening.
	peerPool := thumbhashTestPool(t)
	peer := cache.NewRegistry(peerPool, f.rig.logger)
	peerPosts := posts.NewHandler(peerPool, f.rig.logger, peer)
	if err := peer.Start(t.Context()); err != nil {
		t.Fatalf("start peer registry: %v", err)
	}
	t.Cleanup(peer.Stop)

	f.warm(t, localPosts)
	f.warm(t, peerPosts)

	runAudioJob(t, f.handler, f.asset, f.hash, "mp3")
	f.assertStored(t)
	assertEmbeddedAudio(t, "worker's process", f.audio(t, localPosts))

	got := f.audio(t, peerPosts)
	for deadline := time.Now().Add(5 * time.Second); got == nil && time.Now().Before(deadline); got = f.audio(t, peerPosts) {
		time.Sleep(20 * time.Millisecond)
	}
	assertEmbeddedAudio(t, "peer process", got)
}

// Without a registry the job still works. The warmed post staying as it was
// also shows that these fixtures really read the cached copy: if they did
// not, the test above would pass with no invalidation at all.
func TestPreviewAudio_WithoutARegistryTheJobStillSucceeds(t *testing.T) {
	f := newAudioPostFixture(t)
	postsHandler := posts.NewHandler(f.rig.pool, f.rig.logger, cache.NewRegistry(f.rig.pool, f.rig.logger))
	f.warm(t, postsHandler)

	res := runAudioJob(t, f.handler, f.asset, f.hash, "mp3")
	f.assertStored(t)
	if !res.Metadata.HasCover {
		t.Error("the job result has no cover")
	}
	if got := f.audio(t, postsHandler); got != nil {
		t.Errorf("the warmed post changed with nothing to invalidate it: %v", got)
	}
}

// A failed broadcast is logged and changes nothing about the job. The copy in
// the worker's own process is dropped all the same.
func TestPreviewAudio_AFailedBroadcastDoesNotFailTheJob(t *testing.T) {
	f := newAudioPostFixture(t)
	closed := thumbhashTestPool(t)
	closed.Close()
	registry := cache.NewRegistry(closed, f.rig.logger)
	postsHandler := posts.NewHandler(f.rig.pool, f.rig.logger, registry)
	var logs bytes.Buffer
	f.handler.Caches = registry
	f.handler.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	f.warm(t, postsHandler)

	runAudioJob(t, f.handler, f.asset, f.hash, "mp3")
	f.assertStored(t)
	if !strings.Contains(logs.String(), "preview.audio.posts_cache_invalidate_failed") {
		t.Errorf("the failed broadcast was not logged:\n%s", logs.String())
	}
	assertEmbeddedAudio(t, "worker's process", f.audio(t, postsHandler))
}
