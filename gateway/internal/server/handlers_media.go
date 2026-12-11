package server

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	defaultThumbWidth = 360
	minThumbWidth     = 64
	maxThumbWidth     = 960
	thumbJPEGQuality  = 80
)

var errThumbUnsupported = errors.New("thumbnail not available for this file")

// thumbFlight deduplicates concurrent generation of the same cache key.
type thumbFlight struct {
	done chan struct{}
	err  error
}

// handleFileThumb implements GET /api/files/thumb?path=<abs>&w=<width>.
// Images are decoded and resized in pure Go when possible; other formats and
// videos fall back to ffmpeg for a JPEG poster/thumbnail.
func (s *Server) handleFileThumb(w http.ResponseWriter, r *http.Request) {
	path, err := s.resolveUserFile(r.URL.Query().Get("path"))
	if err != nil {
		writeFileError(w, err)
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	if !st.Mode().IsRegular() {
		writeError(w, http.StatusBadRequest, "not a regular file")
		return
	}

	width := defaultThumbWidth
	if raw := strings.TrimSpace(r.URL.Query().Get("w")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil {
			width = parsed
		}
	}
	if width < minThumbWidth {
		width = minThumbWidth
	}
	if width > maxThumbWidth {
		width = maxThumbWidth
	}

	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".svg" {
		s.serveSVGThumb(w, r, path, st)
		return
	}
	_, isImage := imageMimeByExt[ext]
	_, isVideo := videoMimeByExt[ext]
	if !isImage && !isVideo {
		writeError(w, http.StatusUnsupportedMediaType, errThumbUnsupported.Error())
		return
	}

	key := thumbCacheKey(path, st, width)
	cacheDir := s.thumbCacheDir()
	cachePath := filepath.Join(cacheDir, key+".jpg")
	if s.serveCachedThumb(w, r, cachePath, key) {
		return
	}

	if err := s.ensureThumb(r.Context(), path, ext, width, cachePath, isVideo); err != nil {
		writeError(w, http.StatusUnsupportedMediaType, errThumbUnsupported.Error())
		return
	}
	if !s.serveCachedThumb(w, r, cachePath, key) {
		writeError(w, http.StatusUnsupportedMediaType, errThumbUnsupported.Error())
	}
}

func (s *Server) thumbCacheDir() string {
	base := strings.TrimSpace(s.cfg.DataDir)
	if base == "" {
		return os.TempDir()
	}
	return filepath.Join(base, "thumbs")
}

func thumbCacheKey(path string, st os.FileInfo, width int) string {
	payload := fmt.Sprintf("%s|%d|%d|%d", path, st.Size(), st.ModTime().UnixNano(), width)
	sum := sha256.Sum256([]byte(payload))
	return fmt.Sprintf("%x", sum[:])
}

func (s *Server) serveSVGThumb(w http.ResponseWriter, r *http.Request, path string, st os.FileInfo) {
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", "image/svg+xml")
	h.Set("Cache-Control", "private, max-age=3600")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), f)
}

func (s *Server) serveCachedThumb(w http.ResponseWriter, r *http.Request, cachePath, key string) bool {
	f, err := os.Open(cachePath)
	if err != nil {
		return false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() == 0 {
		return false
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "private, max-age=86400")
	h.Set("ETag", `"`+key[:16]+`"`)
	http.ServeContent(w, r, filepath.Base(cachePath), st.ModTime(), f)
	return true
}

// ensureThumb coalesces concurrent requests for the same key and caps overall
// generation concurrency at four.
func (s *Server) ensureThumb(ctx context.Context, path, ext string, width int, cachePath string, isVideo bool) error {
	s.thumbMu.Lock()
	if s.thumbInflight == nil {
		s.thumbInflight = make(map[string]*thumbFlight)
	}
	key := filepath.Base(cachePath)
	if flight, ok := s.thumbInflight[key]; ok {
		s.thumbMu.Unlock()
		select {
		case <-flight.done:
			return flight.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	flight := &thumbFlight{done: make(chan struct{})}
	s.thumbInflight[key] = flight
	s.thumbMu.Unlock()

	err := s.generateThumb(ctx, path, ext, width, cachePath, isVideo)

	s.thumbMu.Lock()
	flight.err = err
	delete(s.thumbInflight, key)
	close(flight.done)
	s.thumbMu.Unlock()
	return err
}

func (s *Server) generateThumb(ctx context.Context, path, ext string, width int, cachePath string, isVideo bool) error {
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err != nil {
		return err
	}
	select {
	case s.thumbSem <- struct{}{}:
		defer func() { <-s.thumbSem }()
	case <-ctx.Done():
		return ctx.Err()
	}

	if !isVideo && isStdlibImageExt(ext) {
		if err := writeResizedJPEG(path, cachePath, width); err == nil {
			return nil
		}
		// Fall through to ffmpeg for corrupt/unsupported encodings.
	}
	return runFFmpegThumb(ctx, path, cachePath, width, isVideo)
}

func isStdlibImageExt(ext string) bool {
	switch ext {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	default:
		return false
	}
}

// writeResizedJPEG decodes with the Go standard library, proportionally
// downscales, and atomically writes a JPEG.
func writeResizedJPEG(srcPath, dstPath string, maxWidth int) error {
	f, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".thumb-*.jpg")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}()

	dstWidth, dstHeight := fitThumbSize(src.Bounds().Dx(), src.Bounds().Dy(), maxWidth)
	if err := jpeg.Encode(tmp, resizeBilinear(src, dstWidth, dstHeight), &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dstPath)
}

func fitThumbSize(srcW, srcH, maxWidth int) (int, int) {
	if srcW <= 0 || srcH <= 0 {
		return 1, 1
	}
	if srcW <= maxWidth && srcH <= maxWidth {
		return srcW, srcH
	}
	scale := float64(maxWidth) / float64(srcW)
	if srcH > srcW {
		scale = float64(maxWidth) / float64(srcH)
	}
	dstW := int(float64(srcW)*scale + 0.5)
	dstH := int(float64(srcH)*scale + 0.5)
	if dstW < 1 {
		dstW = 1
	}
	if dstH < 1 {
		dstH = 1
	}
	if dstW > maxWidth {
		dstW = maxWidth
	}
	if dstH > maxWidth {
		dstH = maxWidth
	}
	return dstW, dstH
}

// resizeBilinear resamples with bilinear interpolation. It is deliberately
// dependency-free so thumbnails never pull extra modules into go.mod.
func resizeBilinear(src image.Image, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 {
		return dst
	}
	scaleX := float64(srcW) / float64(dstW)
	scaleY := float64(srcH) / float64(dstH)
	for y := 0; y < dstH; y++ {
		sy := (float64(y)+0.5)*scaleY - 0.5
		y0 := int(sy)
		fy := sy - float64(y0)
		if y0 < 0 {
			y0 = 0
			fy = 0
		}
		y1 := y0 + 1
		if y1 >= srcH {
			y1 = srcH - 1
		}
		for x := 0; x < dstW; x++ {
			sx := (float64(x)+0.5)*scaleX - 0.5
			x0 := int(sx)
			fx := sx - float64(x0)
			if x0 < 0 {
				x0 = 0
				fx = 0
			}
			x1 := x0 + 1
			if x1 >= srcW {
				x1 = srcW - 1
			}
			c00 := rgbaAt(src, b.Min.X+x0, b.Min.Y+y0)
			c10 := rgbaAt(src, b.Min.X+x1, b.Min.Y+y0)
			c01 := rgbaAt(src, b.Min.X+x0, b.Min.Y+y1)
			c11 := rgbaAt(src, b.Min.X+x1, b.Min.Y+y1)
			r := blendChannel(c00.R, c10.R, c01.R, c11.R, fx, fy)
			g := blendChannel(c00.G, c10.G, c01.G, c11.G, fx, fy)
			bl := blendChannel(c00.B, c10.B, c01.B, c11.B, fx, fy)
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: bl, A: 255})
		}
	}
	return dst
}

func rgbaAt(img image.Image, x, y int) color.RGBA {
	return color.RGBAModel.Convert(img.At(x, y)).(color.RGBA)
}

func blendChannel(c00, c10, c01, c11 uint8, fx, fy float64) uint8 {
	top := float64(c00)*(1-fx) + float64(c10)*fx
	bottom := float64(c01)*(1-fx) + float64(c11)*fx
	value := top*(1-fy) + bottom*fy
	if value < 0 {
		value = 0
	}
	if value > 255 {
		value = 255
	}
	return uint8(value + 0.5)
}

func findFFmpeg() string {
	if path, err := exec.LookPath("ffmpeg"); err == nil {
		return path
	}
	const fallback = "/usr/local/bin/ffmpeg"
	if st, err := os.Stat(fallback); err == nil && !st.IsDir() {
		return fallback
	}
	return ""
}

// runFFmpegThumb extracts/scales a single JPEG frame. Videos first seek to
// one second (avoids black intro frames); very short videos retry at zero.
func runFFmpegThumb(ctx context.Context, srcPath, dstPath string, width int, isVideo bool) error {
	ffmpeg := findFFmpeg()
	if ffmpeg == "" {
		return errThumbUnsupported
	}
	seeks := []string{""}
	if isVideo {
		seeks = []string{"00:00:01", "0"}
	}
	var lastErr error
	for _, seek := range seeks {
		// Write to a unique sibling temp file so an aborted or timed-out
		// ffmpeg run can never leave a partial JPEG in the shared cache.
		tmp, err := os.CreateTemp(filepath.Dir(dstPath), ".ffthumb-*.jpg")
		if err != nil {
			return err
		}
		tmpPath := tmp.Name()
		if closeErr := tmp.Close(); closeErr != nil {
			_ = os.Remove(tmpPath)
			return closeErr
		}
		runCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		args := []string{"-y", "-loglevel", "error"}
		if seek != "" {
			args = append(args, "-ss", seek)
		}
		args = append(args, "-i", srcPath, "-frames:v", "1", "-an",
			"-vf", fmt.Sprintf("scale='min(%d,iw)':-2", width), "-q:v", "4", tmpPath)
		cmd := exec.CommandContext(runCtx, ffmpeg, args...)
		output, err := cmd.CombinedOutput()
		cancel()
		if err == nil {
			if st, statErr := os.Stat(tmpPath); statErr == nil && st.Size() > 0 {
				if renameErr := os.Rename(tmpPath, dstPath); renameErr == nil {
					return nil
				} else {
					lastErr = renameErr
				}
			} else {
				lastErr = errors.New("ffmpeg produced an empty thumbnail")
			}
		} else {
			lastErr = fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(string(output)))
		}
		_ = os.Remove(tmpPath)
	}
	if lastErr == nil {
		lastErr = errThumbUnsupported
	}
	return lastErr
}
