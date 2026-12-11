package server

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeSolidPNG(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, buf.Bytes())
}

func decodeJPEG(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode thumbnail JPEG: %v (len=%d)", err, len(data))
	}
	return img
}

func TestThumbnailPNGResizeAndDiskCache(t *testing.T) {
	env := newTestEnv(t)
	src := filepath.Join(env.root, "photos", "wide.png")
	writeSolidPNG(t, src, 800, 600)

	thumbURL := env.ts.URL + "/api/files/thumb?w=200&path=" + url.QueryEscape(src)
	resp, body := rawGet(t, env.ts.URL, strings.TrimPrefix(thumbURL, env.ts.URL))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("thumb status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("content-type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); got != "private, max-age=86400" {
		t.Fatalf("cache-control = %q", got)
	}
	img := decodeJPEG(t, body)
	if got := img.Bounds().Dx(); got != 200 {
		t.Fatalf("thumb width = %d, want 200", got)
	}
	if got := img.Bounds().Dy(); got != 150 {
		t.Fatalf("thumb height = %d, want 150", got)
	}

	st, err := os.Stat(src)
	if err != nil {
		t.Fatal(err)
	}
	key := thumbCacheKey(src, st, 200)
	cachePath := filepath.Join(env.srv.thumbCacheDir(), key+".jpg")
	cached, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("cache file missing: %v", err)
	}

	// A second request must be served from the cache without rewriting it.
	time.Sleep(10 * time.Millisecond)
	resp2, body2 := rawGet(t, env.ts.URL, strings.TrimPrefix(thumbURL, env.ts.URL))
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("second thumb status = %d body=%s", resp2.StatusCode, body2)
	}
	if !bytes.Equal(body, body2) {
		t.Fatal("second thumbnail differs from first")
	}
	cached2, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if !cached.ModTime().Equal(cached2.ModTime()) {
		t.Fatalf("cache modtime changed: %v -> %v", cached.ModTime(), cached2.ModTime())
	}
}

func TestThumbnailVideoPoster(t *testing.T) {
	ffmpeg := findFFmpeg()
	if ffmpeg == "" {
		t.Skip("ffmpeg not available")
	}
	env := newTestEnv(t)
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")
	cmd := exec.Command(ffmpeg, "-y", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc=duration=1:size=160x120:rate=10",
		"-pix_fmt", "yuv420p", clip)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot synthesize test video: %v: %s", err, out)
	}

	resp, body := rawGet(t, env.ts.URL, "/api/files/thumb?w=120&path="+url.QueryEscape(clip))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("video thumb status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("content-type = %q", got)
	}
	img := decodeJPEG(t, body)
	if got := img.Bounds().Dx(); got != 120 {
		t.Fatalf("poster width = %d, want 120", got)
	}
	if img.Bounds().Dy() <= 0 {
		t.Fatalf("poster height = %d", img.Bounds().Dy())
	}
}

func TestThumbnailNonMediaReturns415(t *testing.T) {
	env := newTestEnv(t)
	text := filepath.Join(env.root, "notes.txt")
	writeTestFile(t, text, []byte("not media"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/thumb?path="+url.QueryEscape(text))
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text thumb status = %d body=%s, want 415", resp.StatusCode, body)
	}
}
