package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"grock/gateway/internal/driver"
)

// maxPreviewBytes caps how much text the preview endpoint returns. Mobile
// clients render the preview inline, so anything beyond half a megabyte is
// considered truncated and offered as a download instead.
const maxPreviewBytes = 512 << 10

var errFileForbidden = errors.New("file is not accessible")

// sensitiveDirSegments are directory names that are never traversable through
// the file API, regardless of where they appear inside the allowed root.
var sensitiveDirSegments = map[string]bool{
	".ssh":      true,
	".gnupg":    true,
	".aws":      true,
	".kube":     true,
	".gemini":   true,
	".codex":    true,
	".qoder":    true,
	".qodersec": true,
	".bailian":  true,
}

// sensitiveBaseNames are credential/database files that must never be exposed
// through the file API, even though they may live inside the allowed root
// (e.g. data/gateway.env contains GROCK_TOKEN).
var sensitiveBaseNames = map[string]bool{
	".env":                      true,
	"gateway.env":               true,
	"grock.env":                 true,
	"id_rsa":                    true,
	"id_ed25519":                true,
	"id_ecdsa":                  true,
	"id_dsa":                    true,
	"authorized_keys":           true,
	"credentials.json":          true,
	"auth.json":                 true,
	"hosts.yml":                 true,
	"grock.db":                  true,
	"grock.db-wal":              true,
	"grock.db-shm":              true,
	"codex-session-config.json": true,
	"grock-session-config.json": true,
	"agy-session-mode.json":     true,
}

var sensitiveSuffixes = []string{
	".env", ".jks", ".keystore", ".p12", ".pfx", ".pem", ".key",
}

var imageMimeByExt = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
	".bmp":  "image/bmp",
	".ico":  "image/x-icon",
	".avif": "image/avif",
}

var videoMimeByExt = map[string]string{
	".mp4":  "video/mp4",
	".m4v":  "video/mp4",
	".webm": "video/webm",
	".mov":  "video/quicktime",
	".ogv":  "video/ogg",
	".mkv":  "video/x-matroska",
	".avi":  "video/x-msvideo",
	".m2ts": "video/mp2t",
}

var audioMimeByExt = map[string]string{
	".mp3":  "audio/mpeg",
	".wav":  "audio/wav",
	".ogg":  "audio/ogg",
	".oga":  "audio/ogg",
	".opus": "audio/ogg",
	".m4a":  "audio/mp4",
	".aac":  "audio/mp4",
	".flac": "audio/flac",
}

var textMimeByExt = map[string]string{
	".md":       "text/markdown; charset=utf-8",
	".markdown": "text/markdown; charset=utf-8",
	".txt":      "text/plain; charset=utf-8",
	".log":      "text/plain; charset=utf-8",
	".json":     "application/json; charset=utf-8",
	".jsonl":    "application/x-ndjson; charset=utf-8",
	".yaml":     "application/yaml; charset=utf-8",
	".yml":      "application/yaml; charset=utf-8",
	".toml":     "application/toml; charset=utf-8",
	".ini":      "text/plain; charset=utf-8",
	".conf":     "text/plain; charset=utf-8",
	".sh":       "text/x-shellscript; charset=utf-8",
	".bash":     "text/x-shellscript; charset=utf-8",
	".zsh":      "text/x-shellscript; charset=utf-8",
	".py":       "text/x-python; charset=utf-8",
	".go":       "text/x-go; charset=utf-8",
	".rs":       "text/x-rust; charset=utf-8",
	".c":        "text/x-c; charset=utf-8",
	".h":        "text/x-c; charset=utf-8",
	".cc":       "text/x-c++src; charset=utf-8",
	".cpp":      "text/x-c++src; charset=utf-8",
	".java":     "text/x-java; charset=utf-8",
	".kt":       "text/x-kotlin; charset=utf-8",
	".ts":       "text/typescript; charset=utf-8",
	".tsx":      "text/typescript; charset=utf-8",
	".js":       "text/javascript; charset=utf-8",
	".jsx":      "text/javascript; charset=utf-8",
	".mjs":      "text/javascript; charset=utf-8",
	".css":      "text/css; charset=utf-8",
	".scss":     "text/x-scss; charset=utf-8",
	".html":     "text/html; charset=utf-8",
	".htm":      "text/html; charset=utf-8",
	".xml":      "text/xml; charset=utf-8",
	".svg":      "image/svg+xml",
	".csv":      "text/csv; charset=utf-8",
	".tsv":      "text/tab-separated-values; charset=utf-8",
	".sql":      "text/x-sql; charset=utf-8",
	".env":      "text/plain; charset=utf-8",
}

// isSensitivePath reports whether any path segment is a protected directory,
// or the basename is a credential/database file. The comparison is
// case-insensitive so a mis-cased symlink cannot bypass the blacklist.
func isSensitivePath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	clean := filepath.ToSlash(filepath.Clean(path))
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if sensitiveDirSegments[strings.ToLower(seg)] {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	if sensitiveBaseNames[base] {
		return true
	}
	if strings.HasPrefix(base, ".env.") {
		return true
	}
	for _, suffix := range sensitiveSuffixes {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	return false
}

// isSecretFileName is kept as a thin compatibility alias for callers/tests
// from previous releases.
func isSecretFileName(path string) bool { return isSensitivePath(path) }

// resolveUserFile validates a caller-supplied path against the allowed root
// and rejects gateway credential files.
func (s *Server) resolveUserFile(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("path is required")
	}
	resolved, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, raw)
	if err != nil {
		return "", err
	}
	if isSensitivePath(resolved) {
		return "", errFileForbidden
	}
	return resolved, nil
}

func writeFileError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errFileForbidden), errors.Is(err, driver.ErrOutsideAllowedRoot):
		writeError(w, http.StatusForbidden, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}

func contentTypeForFile(name string, head []byte) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ct, ok := imageMimeByExt[ext]; ok {
		return ct
	}
	if ct, ok := videoMimeByExt[ext]; ok {
		return ct
	}
	if ct, ok := audioMimeByExt[ext]; ok {
		return ct
	}
	if ct, ok := textMimeByExt[ext]; ok {
		return ct
	}
	if ext == ".pdf" {
		return "application/pdf"
	}
	if len(head) > 0 {
		return http.DetectContentType(head)
	}
	return "application/octet-stream"
}

// handleFileRaw streams a file byte-for-byte. It backs both <img src> tags and
// downloads, so auth also accepts ?token=. http.ServeContent provides Range
// and conditional-cache support for free.
func (s *Server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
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
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()

	head := make([]byte, 512)
	n, _ := io.ReadFull(f, head)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	ext := strings.ToLower(filepath.Ext(path))
	h := w.Header()
	h.Set("Content-Type", contentTypeForFile(path, head[:n]))
	h.Set("Cache-Control", "private, max-age=300")
	h.Set("X-Content-Type-Options", "nosniff")
	// Active documents must never execute in the gateway origin: a hostile
	// .html/.svg served from /root could read localStorage and steal the API
	// token. sandbox neutralizes scripts even when the file is opened inline.
	if ext == ".html" || ext == ".htm" || ext == ".xhtml" || ext == ".svg" || ext == ".xml" {
		h.Set("Content-Security-Policy", "sandbox")
	}
	name := strings.ReplaceAll(strings.ReplaceAll(filepath.Base(path), "\\", "_"), "\"", "'")
	download := r.URL.Query().Get("download") == "1" || r.URL.Query().Get("download") == "true"
	// HTML is always downloaded, even without ?download=1.
	if download || ext == ".html" || ext == ".htm" || ext == ".xhtml" {
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", name))
	}
	http.ServeContent(w, r, filepath.Base(path), st.ModTime(), f)
}

type filePreviewResponse struct {
	Path       string `json:"path"`
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	MimeType   string `json:"mimeType"`
	Ext        string `json:"ext"`
	IsImage    bool   `json:"isImage"`
	IsVideo    bool   `json:"isVideo"`
	IsAudio    bool   `json:"isAudio"`
	IsText     bool   `json:"isText"`
	IsMarkdown bool   `json:"isMarkdown"`
	IsBinary   bool   `json:"isBinary"`
	Truncated  bool   `json:"truncated"`
	Content    string `json:"content,omitempty"`
	ModifiedAt string `json:"modifiedAt"`
}

// handleFilePreview returns JSON metadata plus inline text content. Images and
// binaries omit content; callers render them through /api/files/raw.
func (s *Server) handleFilePreview(w http.ResponseWriter, r *http.Request) {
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
	ext := strings.ToLower(filepath.Ext(path))
	_, isImage := imageMimeByExt[ext]
	_, isVideo := videoMimeByExt[ext]
	_, isAudio := audioMimeByExt[ext]
	isPDF := ext == ".pdf"

	// Images, video and audio are streamed through /api/files/raw. Reading
	// up to 512 KiB of media into memory just to detect its type is wasteful
	// on mobile, so return metadata immediately.
	if isImage || isVideo || isAudio {
		resp := filePreviewResponse{
			Path:       path,
			Name:       filepath.Base(path),
			Size:       st.Size(),
			MimeType:   contentTypeForFile(path, nil),
			Ext:        ext,
			IsImage:    isImage,
			IsVideo:    isVideo,
			IsAudio:    isAudio,
			IsBinary:   false,
			Truncated:  false,
			ModifiedAt: st.ModTime().UTC().Format(time.RFC3339),
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusNotFound, "file not found")
		return
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxPreviewBytes+1))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	truncated := len(data) > maxPreviewBytes
	if truncated {
		data = data[:maxPreviewBytes]
	}

	_, knownText := textMimeByExt[ext]
	looksText := !isImage && !isVideo && !isAudio && !isPDF && bytes.IndexByte(data, 0) < 0 && utf8.Valid(data)
	// An empty file is valid text even if its extension is unknown.
	if len(data) == 0 {
		looksText = !isImage && !isVideo && !isAudio && !isPDF
	}
	isText := !isImage && !isVideo && !isAudio && (knownText || looksText)
	isMarkdown := ext == ".md" || ext == ".markdown"

	mimeType := contentTypeForFile(path, data)
	if isText {
		if ct, ok := textMimeByExt[ext]; ok {
			mimeType = ct
		} else {
			mimeType = "text/plain; charset=utf-8"
		}
	}

	resp := filePreviewResponse{
		Path:       path,
		Name:       filepath.Base(path),
		Size:       st.Size(),
		MimeType:   mimeType,
		Ext:        ext,
		IsImage:    isImage,
		IsVideo:    isVideo,
		IsAudio:    isAudio,
		IsText:     isText,
		IsMarkdown: isMarkdown,
		IsBinary:   !isText && !isImage && !isVideo && !isAudio,
		Truncated:  truncated,
		ModifiedAt: st.ModTime().UTC().Format(time.RFC3339),
	}
	if isText {
		resp.Content = validUTF8Prefix(string(data))
	}
	writeJSON(w, http.StatusOK, resp)
}

// validUTF8Prefix drops an incomplete trailing rune so JSON content never
// contains a replacement character introduced by byte slicing.
func validUTF8Prefix(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	for len(s) > 0 && !utf8.ValidString(s) {
		_, size := utf8.DecodeLastRuneInString(s)
		if size <= 1 {
			s = s[:len(s)-1]
			continue
		}
		s = s[:len(s)-size]
	}
	return s
}

type fileTreeEntry struct {
	Name       string `json:"name"`
	Path       string `json:"path"`
	IsDir      bool   `json:"isDir"`
	Size       int64  `json:"size"`
	IsImage    bool   `json:"isImage"`
	IsVideo    bool   `json:"isVideo"`
	IsAudio    bool   `json:"isAudio"`
	Ext        string `json:"ext"`
	ModifiedAt string `json:"modifiedAt"`
}

// handleFileTree lists directories and files below dir (default allowedRoot)
// for the mobile workspace browser.
func (s *Server) handleFileTree(w http.ResponseWriter, r *http.Request) {
	dir := strings.TrimSpace(r.URL.Query().Get("dir"))
	if dir == "" {
		dir = s.cfg.AllowedRoot
	}
	resolved, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, dir)
	if err != nil {
		writeFileError(w, err)
		return
	}
	if isSensitivePath(resolved) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}
	st, err := os.Stat(resolved)
	if err != nil {
		writeError(w, http.StatusNotFound, "directory not found")
		return
	}
	if !st.IsDir() {
		writeError(w, http.StatusBadRequest, "not a directory")
		return
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	dirs := make([]fileTreeEntry, 0, len(entries))
	files := make([]fileTreeEntry, 0, len(entries))
	for _, ent := range entries {
		full := filepath.Join(resolved, ent.Name())
		if !driver.IsWithinRoot(s.cfg.AllowedRoot, full) || isSensitivePath(full) {
			continue
		}
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		item := fileTreeEntry{
			Name:       ent.Name(),
			Path:       full,
			IsDir:      info.IsDir(),
			ModifiedAt: info.ModTime().UTC().Format(time.RFC3339),
		}
		if info.IsDir() {
			dirs = append(dirs, item)
			continue
		}
		item.Size = info.Size()
		item.Ext = strings.ToLower(filepath.Ext(ent.Name()))
		_, item.IsImage = imageMimeByExt[item.Ext]
		_, item.IsVideo = videoMimeByExt[item.Ext]
		_, item.IsAudio = audioMimeByExt[item.Ext]
		files = append(files, item)
	}
	sort.Slice(dirs, func(i, j int) bool { return strings.ToLower(dirs[i].Name) < strings.ToLower(dirs[j].Name) })
	sort.Slice(files, func(i, j int) bool { return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name) })
	list := append(dirs, files...)

	parent := filepath.Dir(resolved)
	if parent == resolved || !driver.IsWithinRoot(s.cfg.AllowedRoot, parent) {
		parent = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"dir":     resolved,
		"parent":  parent,
		"entries": list,
	})
}
