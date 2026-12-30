// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 Kenneth Blossom

package preview

import (
	"bytes"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Artist-Alley-Org/artist-alley/app/internal/jobs"
	"github.com/Artist-Alley-Org/artist-alley/app/internal/storage"
)

// ---------------------------------------------------------------------------
// #1834: an audio file's embedded picture must reach the "cover" variant.
//
// The worker wrote it to a file named cover.bin without naming a format.
// ffmpeg cannot pick one from that name, so every extraction failed, the
// job still succeeded, and has_cover was quietly dropped. The picture must
// also be the attached one: an ordinary video stream can come before it.
// Both tests below drive the real Handle path and read back what was stored.
// ---------------------------------------------------------------------------

// coverImage draws a simple picture (a square on a plain field) and returns
// its encoded bytes, "png" or "jpeg".
func coverImage(t *testing.T, format string, field, square color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 96))
	for y := range 96 {
		for x := range 96 {
			c := field
			if x >= 24 && x < 72 && y >= 24 && y < 72 {
				c = square
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	var err error
	if format == "jpeg" {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90})
	} else {
		err = png.Encode(&buf, img)
	}
	if err != nil {
		t.Fatalf("encode %s cover: %v", format, err)
	}
	return buf.Bytes()
}

// runAudioJob runs one preview.audio job and decodes its result.
func runAudioJob(t *testing.T, h *AudioHandler, id uuid.UUID, hash, ext string) AudioResult {
	t.Helper()
	payload, err := json.Marshal(AudioPayload{AssetID: id, FileHash: hash, FileExtension: ext})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	raw, err := h.Handle(t.Context(), &jobs.Claim{ID: uuid.New(), Type: jobs.TypePreviewAudio, Payload: payload})
	if err != nil {
		t.Fatalf("preview.audio Handle: %v", err)
	}
	var res AudioResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	return res
}

// assertAudioCover checks everything a job leaves behind for the cover: the
// stored bytes and content type, the has_cover flag the viewer reads, and
// the job result. want nil means the file has no picture. The waveform must
// be there either way.
func assertAudioCover(t *testing.T, rig *previewTestRig, id uuid.UUID, hash string, res AudioResult, want []byte, wantType string) {
	t.Helper()
	ctx := t.Context()

	if _, err := rig.storage.Backend.Stat(ctx, hash, "col"); err != nil {
		t.Errorf("waveform variant missing: %v", err)
	}
	var hasCover bool
	if err := rig.pool.QueryRow(ctx,
		`SELECT COALESCE((metadata #>> '{audio,has_cover}')::boolean, false) FROM assets WHERE id = $1`, id,
	).Scan(&hasCover); err != nil {
		t.Fatalf("read has_cover: %v", err)
	}
	if hasCover != (want != nil) {
		t.Errorf("asset metadata has_cover = %v, want %v", hasCover, want != nil)
	}
	if got := slices.Contains(res.Variants, "cover"); got != (want != nil) {
		t.Errorf("job result variants = %v, want cover listed: %v", res.Variants, want != nil)
	}

	rc, _, err := rig.storage.Download(ctx, hash, "cover")
	if want == nil {
		if !errors.Is(err, storage.ErrNotFound) {
			if rc != nil {
				_ = rc.Close()
			}
			t.Errorf("audio with no picture has a cover variant (err = %v)", err)
		}
		return
	}
	if err != nil {
		t.Fatalf("cover variant was not stored: %v", err)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("read cover: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("stored cover is not the embedded picture: %d bytes, want %d identical bytes", len(got), len(want))
	}
	var ctype string
	if err := rig.pool.QueryRow(ctx,
		`SELECT content_type FROM storage_variants WHERE object_hash = $1 AND variant_key = 'cover'`, hash,
	).Scan(&ctype); err != nil {
		t.Fatalf("read cover content type: %v", err)
	}
	if ctype != wantType {
		t.Errorf("cover content type = %q, want %q", ctype, wantType)
	}
}

// The command contract, checked where ffmpeg is absent (the Go test image).
// The stand-in refuses what real ffmpeg refuses (an output name with no
// known image extension and no format named for it), and hands back another
// valid picture when any stream but the expected one is mapped, so a wrong
// map shows up as the wrong cover.
func TestPreviewAudio_CoverCommandMapsTheAttachedPicture(t *testing.T) {
	field, square := color.RGBA{R: 31, G: 111, B: 120, A: 255}, color.RGBA{R: 242, G: 177, B: 52, A: 255}
	pngCover, jpegCover := coverImage(t, "png", field, square), coverImage(t, "jpeg", field, square)
	const (
		audio0   = `{"index":0,"codec_type":"audio","codec_name":"mp3","disposition":{"attached_pic":0}}`
		video0   = `{"index":0,"codec_type":"video","codec_name":"h264","disposition":{"attached_pic":0}}`
		audio1   = `{"index":1,"codec_type":"audio","codec_name":"aac","disposition":{"attached_pic":0}}`
		pngPic1  = `{"index":1,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}`
		jpegPic1 = `{"index":1,"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":1}}`
		pngPic2  = `{"index":2,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}`
	)
	for _, tc := range []struct {
		name, ctype string
		streams     []string
		wantMap     string
		cover       []byte
	}{
		{"png", "image/png", []string{audio0, pngPic1}, "0:1", pngCover},
		{"jpeg", "image/jpeg", []string{audio0, jpegPic1}, "0:1", jpegCover},
		{"video before the picture", "image/png", []string{video0, audio1, pngPic2}, "0:2", pngCover},
		{"two pictures", "image/png", []string{audio0, pngPic1, pngPic2}, "0:1", pngCover},
		{"no picture", "", []string{audio0}, "", nil},
		{"video but no picture", "", []string{video0, audio1}, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newPreviewTestRig(t)
			id, hash := rig.seedPreviewAsset(t, "mp3", []byte("stand-in; the shims don't read it"))
			// A space in the path keeps the shims' quoting honest.
			shimDir := filepath.Join(t.TempDir(), "with space")
			if err := os.Mkdir(shimDir, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			wave, cover := filepath.Join(shimDir, "wave.png"), filepath.Join(shimDir, "cover")
			other := filepath.Join(shimDir, "other")
			writeWaveformPNG(t, wave, 2048, 384)
			if err := os.WriteFile(cover, tc.cover, 0o600); err != nil {
				t.Fatalf("write cover fixture: %v", err)
			}
			if err := os.WriteFile(other, coverImage(t, "png", square, field), 0o600); err != nil {
				t.Fatalf("write other fixture: %v", err)
			}
			coverArgs := filepath.Join(shimDir, "cover-args")

			h := NewAudioHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
			h.TempDir = t.TempDir()
			h.FFprobePath = writeShim(t, shimDir, "ffprobe", `
echo '{"format":{"duration":"12.5"},"streams":[`+strings.Join(tc.streams, ",")+`]}'
`)
			h.FFmpegPath = writeShim(t, shimDir, "ffmpeg", `
for last; do :; done
case "$last" in
  *.png) cp '`+wave+`' "$last"; exit 0 ;;
esac
echo "$*" > '`+coverArgs+`'
case "$*" in
  *" -f image2pipe "*) ;;
  *) echo "Unable to find a suitable output format for '$last'" >&2; exit 1 ;;
esac
case "$*" in
  *" -map `+tc.wantMap+` "*) cp '`+cover+`' "$last" ;;
  *) cp '`+other+`' "$last" ;;
esac
`)

			res := runAudioJob(t, h, id, hash, "mp3")
			args, err := os.ReadFile(coverArgs)
			if tc.cover == nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Errorf("a cover was extracted from audio with no picture (err = %v): %s", err, args)
				}
			} else if !strings.Contains(string(args), " -map "+tc.wantMap+" ") {
				t.Errorf("cover command does not map stream %s: %s", tc.wantMap, args)
			}
			assertAudioCover(t, rig, id, hash, res, tc.cover, tc.ctype)
		})
	}
}

// Real ffmpeg, real files: the stored cover is byte for byte the picture
// that was embedded. Skipped where ffmpeg is absent; the shim test above
// covers the command there.
func TestPreviewAudio_RealFFmpeg_StoresTheEmbeddedPicture(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not on PATH; the shim test covers the command contract")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not on PATH; the shim test covers the command contract")
	}
	encoders, err := exec.Command(ffmpeg, "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Fatalf("list ffmpeg encoders: %v", err)
	}

	field, square := color.RGBA{R: 31, G: 111, B: 120, A: 255}, color.RGBA{R: 242, G: 177, B: 52, A: 255}
	pngFront := coverImage(t, "png", field, square)
	pngBack := coverImage(t, "png", square, field)
	jpegFront := coverImage(t, "jpeg", field, square)

	for _, tc := range []struct {
		name, ext, encoder string
		video              bool // an ordinary video stream comes first
		pictures           [][]byte
		ctype              string
	}{
		{"mp3 png", "mp3", "libmp3lame", false, [][]byte{pngFront}, "image/png"},
		{"mp3 jpeg", "mp3", "libmp3lame", false, [][]byte{jpegFront}, "image/jpeg"},
		{"flac png", "flac", "flac", false, [][]byte{pngFront}, "image/png"},
		{"flac jpeg", "flac", "flac", false, [][]byte{jpegFront}, "image/jpeg"},
		{"m4a png", "m4a", "aac", false, [][]byte{pngFront}, "image/png"},
		{"m4a jpeg", "m4a", "aac", false, [][]byte{jpegFront}, "image/jpeg"},
		{"m4a video before the picture", "m4a", "aac", true, [][]byte{pngFront}, "image/png"},
		{"flac two pictures", "flac", "flac", false, [][]byte{pngFront, pngBack}, "image/png"},
		{"flac no picture", "flac", "flac", false, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(string(encoders), " "+tc.encoder+" ") {
				t.Skipf("this ffmpeg has no %s encoder", tc.encoder)
			}
			rig := newPreviewTestRig(t)
			dir := t.TempDir()

			// Two seconds of seeded noise with the pictures attached.
			args := []string{"-hide_banner", "-loglevel", "error", "-y", "-f", "lavfi", "-i", "anoisesrc=d=2:c=pink:s=1834"}
			tail := []string{"-map", "0:a", "-c:v", "copy"}
			inputs, videos := 1, 0
			if tc.video {
				args = append(args, "-f", "lavfi", "-i", "testsrc2=s=96x96:d=2:r=5")
				tail = []string{"-map", "1:v", "-map", "0:a", "-c:v", "copy", "-c:v:0", "mpeg4"}
				inputs, videos = 2, 1
			}
			for i, pic := range tc.pictures {
				p := filepath.Join(dir, "picture"+strconv.Itoa(i))
				if err := os.WriteFile(p, pic, 0o600); err != nil {
					t.Fatalf("write picture: %v", err)
				}
				args = append(args, "-i", p)
				tail = append(tail, "-map", strconv.Itoa(inputs+i)+":v", "-disposition:v:"+strconv.Itoa(videos+i), "attached_pic")
			}
			src := filepath.Join(dir, "src."+tc.ext)
			args = append(append(args, tail...), "-c:a", tc.encoder, src)
			if out, err := exec.Command(ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("synthesise %s: %v\n%s", tc.name, err, out)
			}
			body, err := os.ReadFile(src)
			if err != nil {
				t.Fatalf("read source: %v", err)
			}

			id, hash := rig.seedPreviewAsset(t, tc.ext, body)
			h := NewAudioHandler(rig.pool, rig.storage, rig.sysCfg, rig.logger)
			h.FFmpegPath, h.FFprobePath, h.TempDir = ffmpeg, ffprobe, t.TempDir()
			res := runAudioJob(t, h, id, hash, tc.ext)

			var want []byte
			if len(tc.pictures) > 0 {
				want = tc.pictures[0]
			}
			assertAudioCover(t, rig, id, hash, res, want, tc.ctype)
		})
	}
}
