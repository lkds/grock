// Package web embeds the mobile-first Grock PWA directly into the gateway
// binary. There is no npm/webpack toolchain: the assets are plain HTML, CSS
// and ES modules served straight from an embed.FS.
package web

import (
	"embed"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// FS holds the embedded PWA assets. It is exported so tests and other
// packages can read individual files (e.g. the manifest) without HTTP.
//
//go:embed index.html app.css app.js studio.css studio.js manifest.json icon.svg
var FS embed.FS

// contentTypes pins the MIME types for the handful of embedded assets. We do
// not rely on extension sniffing so the values are identical on every host.
var contentTypes = map[string]string{
	"index.html":    "text/html; charset=utf-8",
	"app.css":       "text/css; charset=utf-8",
	"app.js":        "text/javascript; charset=utf-8",
	"studio.css":    "text/css; charset=utf-8",
	"studio.js":     "text/javascript; charset=utf-8",
	"manifest.json": "application/manifest+json; charset=utf-8",
	"icon.svg":      "image/svg+xml",
}

// Handler serves the embedded PWA. It handles exactly the app shell and its
// allowlisted assets; unknown paths return 404 so /api, /ws and /download
// behaviour is never shadowed (ServeMux also prefers those more specific patterns).
func Handler() http.Handler {
	return HandlerWithDir("")
}

// HandlerWithDir serves allowlisted PWA assets from dir on disk when set and
// present, falling back cleanly to the embedded FS on missing files.
func HandlerWithDir(dir string) http.Handler {
	cleanDir := ""
	if strings.TrimSpace(dir) != "" {
		cleanDir = filepath.Clean(strings.TrimSpace(dir))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := ""
		switch path.Clean(r.URL.Path) {
		case "/", "/index.html":
			name = "index.html"
		case "/app.css":
			name = "app.css"
		case "/app.js":
			name = "app.js"
		case "/studio.css":
			name = "studio.css"
		case "/studio.js":
			name = "studio.js"
		case "/manifest.json":
			name = "manifest.json"
		case "/icon.svg":
			name = "icon.svg"
		default:
			http.NotFound(w, r)
			return
		}

		var (
			data     []byte
			err      error
			fromDisk bool
		)
		if cleanDir != "" {
			if diskData, derr := os.ReadFile(filepath.Join(cleanDir, name)); derr == nil {
				data = diskData
				fromDisk = true
			} else {
				data, err = FS.ReadFile(name)
			}
		} else {
			data, err = FS.ReadFile(name)
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("Content-Type", contentTypes[name])
		h.Set("X-Content-Type-Options", "nosniff")
		if fromDisk {
			h.Set("Cache-Control", "no-store")
		} else {
			// The gateway ships with the binary: always revalidate so a rebuilt
			// gateway is picked up immediately by installed PWAs.
			h.Set("Cache-Control", "no-cache")
		}
		h.Set("Service-Worker-Allowed", "/")
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		_, _ = w.Write(data)
	})
}

// Asset returns an embedded file by name (used by tests).
func Asset(name string) ([]byte, error) {
	return FS.ReadFile(strings.TrimPrefix(name, "/"))
}
