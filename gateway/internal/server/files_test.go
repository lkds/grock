package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 1x1 transparent PNG.
const tinyPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func rawGet(t *testing.T, base, path string) (*http.Response, []byte) {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func TestFileRawServesImageWithCacheAndRange(t *testing.T) {
	env := newTestEnv(t)
	png, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	path := filepath.Join(env.root, "generated", "pic.png")
	writeTestFile(t, path, png)

	resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("content-type = %q", got)
	}
	if got := resp.Header.Get("Cache-Control"); !strings.Contains(got, "max-age=300") || !strings.Contains(got, "private") {
		t.Fatalf("cache-control = %q", got)
	}
	if !bytes.Equal(body, png) {
		t.Fatalf("body mismatch: %d vs %d bytes", len(body), len(png))
	}

	// Range support is provided by http.ServeContent.
	req, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/files/raw?path="+url.QueryEscape(path), nil)
	req.Header.Set("Range", "bytes=0-3")
	rangeResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer rangeResp.Body.Close()
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d", rangeResp.StatusCode)
	}
}

func TestFileRawDownloadDispositionAndSensitiveFileAllowed(t *testing.T) {
	env := newTestEnv(t)
	path := filepath.Join(env.root, "notes", "todo.txt")
	writeTestFile(t, path, []byte("hello"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path)+"&download=1")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") || !strings.Contains(cd, "todo.txt") {
		t.Fatalf("content-disposition = %q", cd)
	}

	secret := filepath.Join(env.root, "gateway.env")
	writeTestFile(t, secret, []byte("GROCK_TOKEN=super-secret\n"))
	for _, ep := range []string{"/api/files/raw", "/api/files/preview"} {
		resp, body := rawGet(t, env.ts.URL, ep+"?path="+url.QueryEscape(secret))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s secret status = %d body=%s", ep, resp.StatusCode, body)
		}
		if !bytes.Contains(body, []byte("super-secret")) {
			t.Fatalf("%s did not return the file content: %s", ep, body)
		}
	}
}

func TestFileRawAllowsPathsOutsideRoot(t *testing.T) {
	env := newTestEnv(t)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	writeTestFile(t, outside, []byte("nope"))
	resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(outside))
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("nope")) {
		t.Fatalf("outside status = %d body=%s", resp.StatusCode, body)
	}

	// A symlink pointing outside the starting directory follows its target.
	link := filepath.Join(env.root, "escape.txt")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	resp, body = rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(link))
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("nope")) {
		t.Fatalf("symlink status = %d body=%s", resp.StatusCode, body)
	}
}

func TestFileRawAcceptsQueryToken(t *testing.T) {
	env := newTestEnvWithToken(t, "sekret")
	path := filepath.Join(env.root, "pic.png")
	png, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	writeTestFile(t, path, png)

	resp, _ := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d", resp.StatusCode)
	}
	resp, _ = rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path)+"&token=sekret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("query token status = %d", resp.StatusCode)
	}
}

func getPreview(t *testing.T, env *testEnv, path string) (int, filePreviewResponse) {
	t.Helper()
	resp, body := rawGet(t, env.ts.URL, "/api/files/preview?path="+url.QueryEscape(path))
	var out filePreviewResponse
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode preview: %v body=%s", err, body)
		}
	}
	return resp.StatusCode, out
}

func TestFilePreviewTextAndMarkdown(t *testing.T) {
	env := newTestEnv(t)
	path := filepath.Join(env.root, "DESIGN.md")
	content := "# Grock\n\n设计文档\n"
	writeTestFile(t, path, []byte(content))

	code, out := getPreview(t, env, path)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if out.Path != path || out.Name != "DESIGN.md" || out.Ext != ".md" {
		t.Fatalf("meta = %+v", out)
	}
	if out.Size != int64(len(content)) || out.Content != content {
		t.Fatalf("content/size = %+v", out)
	}
	if !out.IsText || !out.IsMarkdown || out.IsImage || out.IsBinary || out.Truncated {
		t.Fatalf("flags = %+v", out)
	}
	if !strings.HasPrefix(out.MimeType, "text/markdown") {
		t.Fatalf("mime = %q", out.MimeType)
	}
	if out.ModifiedAt == "" {
		t.Fatal("missing modifiedAt")
	}
}

func TestFilePreviewTruncatesLargeText(t *testing.T) {
	env := newTestEnv(t)
	path := filepath.Join(env.root, "big.log")
	large := strings.Repeat("a", maxPreviewBytes+4096)
	writeTestFile(t, path, []byte(large))

	code, out := getPreview(t, env, path)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !out.Truncated {
		t.Fatal("expected truncated")
	}
	if len(out.Content) != maxPreviewBytes {
		t.Fatalf("content len = %d, want %d", len(out.Content), maxPreviewBytes)
	}
	if out.Size != int64(len(large)) {
		t.Fatalf("size = %d", out.Size)
	}
}

func TestFilePreviewImageAndBinary(t *testing.T) {
	env := newTestEnv(t)
	png, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	imgPath := filepath.Join(env.root, "pic.jpg")
	writeTestFile(t, imgPath, png)

	code, out := getPreview(t, env, imgPath)
	if code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if !out.IsImage || out.IsText || out.IsBinary || out.Content != "" {
		t.Fatalf("image flags = %+v", out)
	}
	if out.MimeType != "image/jpeg" {
		t.Fatalf("image mime = %q", out.MimeType)
	}

	binPath := filepath.Join(env.root, "blob.bin")
	writeTestFile(t, binPath, []byte{0x00, 0x01, 0x02, 0xff, 0x00})
	code, out = getPreview(t, env, binPath)
	if code != http.StatusOK {
		t.Fatalf("binary status = %d", code)
	}
	if out.IsText || out.IsImage || !out.IsBinary || out.Content != "" {
		t.Fatalf("binary flags = %+v", out)
	}

	pdfPath := filepath.Join(env.root, "doc.pdf")
	writeTestFile(t, pdfPath, []byte("%PDF-1.4\n1 0 obj\n"))
	code, out = getPreview(t, env, pdfPath)
	if code != http.StatusOK {
		t.Fatalf("pdf status = %d", code)
	}
	if out.IsText || !out.IsBinary || out.Content != "" || out.MimeType != "application/pdf" {
		t.Fatalf("pdf flags = %+v", out)
	}
}

func TestFileTreeDirsFirstAndIncludesEverything(t *testing.T) {
	env := newTestEnv(t)
	png, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	writeTestFile(t, filepath.Join(env.root, "zeta", "a.txt"), []byte("a"))
	writeTestFile(t, filepath.Join(env.root, "alpha", "b.txt"), []byte("b"))
	writeTestFile(t, filepath.Join(env.root, "b.md"), []byte("b"))
	writeTestFile(t, filepath.Join(env.root, "a.png"), png)
	writeTestFile(t, filepath.Join(env.root, "gateway.env"), []byte("GROCK_TOKEN=x"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/tree")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, body)
	}
	var out struct {
		Dir     string          `json:"dir"`
		Parent  string          `json:"parent"`
		Entries []fileTreeEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Dir != env.root {
		t.Fatalf("dir = %q want %q", out.Dir, env.root)
	}
	if len(out.Entries) != 5 {
		t.Fatalf("entries = %+v", out.Entries)
	}
	if !out.Entries[0].IsDir || out.Entries[0].Name != "alpha" {
		t.Fatalf("first entry = %+v", out.Entries[0])
	}
	if !out.Entries[1].IsDir || out.Entries[1].Name != "zeta" {
		t.Fatalf("second entry = %+v", out.Entries[1])
	}
	if out.Entries[2].Name != "a.png" || !out.Entries[2].IsImage || out.Entries[2].Size == 0 {
		t.Fatalf("image file entry = %+v", out.Entries[2])
	}
	if out.Entries[3].Name != "b.md" || out.Entries[3].IsDir {
		t.Fatalf("markdown entry = %+v", out.Entries[3])
	}
	if out.Entries[4].Name != "gateway.env" || out.Entries[4].IsDir {
		t.Fatalf("credential file should now be visible: %+v", out.Entries[4])
	}

	// Subdirectory listing returns a parent inside the root.
	resp, body = rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(filepath.Join(env.root, "alpha")))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("subdir status = %d body=%s", resp.StatusCode, body)
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	if out.Parent != env.root || len(out.Entries) != 1 || out.Entries[0].Name != "b.txt" {
		t.Fatalf("subdir = %+v", out)
	}
}

func TestFileRawContentTypes(t *testing.T) {
	env := newTestEnv(t)
	png, _ := base64.StdEncoding.DecodeString(tinyPNGBase64)
	cases := map[string]string{
		"a.png":  "image/png",
		"b.jpg":  "image/jpeg",
		"c.jpeg": "image/jpeg",
		"d.webp": "image/webp",
		"e.gif":  "image/gif",
		"f.svg":  "image/svg+xml",
		"g.pdf":  "application/pdf",
	}
	for name, want := range cases {
		path := filepath.Join(env.root, name)
		data := png
		if name == "f.svg" {
			data = []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`)
		} else if name == "g.pdf" {
			data = []byte("%PDF-1.4\n")
		}
		writeTestFile(t, path, data)
		resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", name, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Content-Type"); got != want {
			t.Fatalf("%s content-type = %q, want %q", name, got, want)
		}
	}
}
