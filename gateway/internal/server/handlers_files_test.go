package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

// TestAuthenticatedUsersCanViewDotfilesAndSensitiveDirs verifies the file API
// no longer applies a sensitive-path blacklist. GROCK_TOKEN auth remains the
// only boundary: without a token the same request is rejected with 401.
func TestAuthenticatedUsersCanViewDotfilesAndSensitiveDirs(t *testing.T) {
	env := newTestEnvWithToken(t, "sekret")

	type sample struct {
		path string
		body string
	}
	samples := []sample{
		{filepath.Join(env.root, ".qoder", ".auth"), "qoder-secret-token"},
		{filepath.Join(env.root, ".qodersec", "config.json"), "qoder-security"},
		{filepath.Join(env.root, ".bailian", "config.json"), "sk-sp-bailian-secret"},
		{filepath.Join(env.root, ".config", "gh", "hosts.yml"), "oauth_token: dummy"},
		{filepath.Join(env.root, ".ssh", "id_rsa"), "PRIVATE-KEY"},
	}
	for _, item := range samples {
		writeTestFile(t, item.path, []byte(item.body))
	}

	for _, item := range samples {
		// Unauthenticated requests are still blocked by the auth middleware.
		resp, _ := http.Get(env.ts.URL + "/api/files/raw?path=" + url.QueryEscape(item.path))
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status = %d, want 401", item.path, resp.StatusCode)
		}
		resp.Body.Close()

		resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(item.path)+"&token=sekret")
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), item.body) {
			t.Fatalf("authenticated raw %s = %d body=%s", item.path, resp.StatusCode, body)
		}

		resp, body = rawGet(t, env.ts.URL, "/api/files/preview?path="+url.QueryEscape(item.path)+"&token=sekret")
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), item.body) {
			t.Fatalf("authenticated preview %s = %d body=%s", item.path, resp.StatusCode, body)
		}
	}

	for _, dirName := range []string{".qoder", ".qodersec", ".bailian", ".ssh"} {
		dir := filepath.Join(env.root, dirName)
		resp, body := rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(dir)+"&token=sekret")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s tree status = %d body=%s", dirName, resp.StatusCode, body)
		}
	}

	// The root listing includes every directory that exists.
	resp, body := rawGet(t, env.ts.URL, "/api/files/tree?token=sekret")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("root tree status = %d body=%s", resp.StatusCode, body)
	}
	for _, dirName := range []string{".qoder", ".qodersec", ".bailian", ".ssh"} {
		if !strings.Contains(string(body), dirName) {
			t.Fatalf("root tree missing %s: %s", dirName, body)
		}
	}
}

// TestActiveDocumentsInlineWithSandboxCSP ensures HTML now streams inline (so
// the viewer can render it) while CSP: sandbox prevents script execution.
func TestActiveDocumentsInlineWithSandboxCSP(t *testing.T) {
	env := newTestEnv(t)
	writeTestFile(t, filepath.Join(env.root, "page.html"), []byte(`<html><body><script>alert(1)</script></body></html>`))
	writeTestFile(t, filepath.Join(env.root, "page.xhtml"), []byte(`<html xmlns="http://www.w3.org/1999/xhtml"></html>`))
	writeTestFile(t, filepath.Join(env.root, "vector.svg"), []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))
	writeTestFile(t, filepath.Join(env.root, "data.xml"), []byte(`<root/>`))

	for _, name := range []string{"page.html", "page.xhtml", "vector.svg", "data.xml"} {
		path := filepath.Join(env.root, name)
		resp, body := rawGet(t, env.ts.URL, "/api/files/raw?path="+url.QueryEscape(path))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", name, resp.StatusCode, body)
		}
		if got := resp.Header.Get("Content-Security-Policy"); got != "sandbox" {
			t.Errorf("%s CSP = %q", name, got)
		}
		if got := resp.Header.Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("%s nosniff = %q", name, got)
		}
		if got := resp.Header.Get("Content-Disposition"); got != "" {
			t.Errorf("%s content-disposition = %q, want inline", name, got)
		}
	}

	// An explicit ?download=1 remains an attachment.
	path := filepath.Join(env.root, "page.html")
	resp, body := rawGet(t, env.ts.URL, "/api/files/raw?download=1&path="+url.QueryEscape(path))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Disposition"); !strings.HasPrefix(got, "attachment") {
		t.Fatalf("download content-disposition = %q", got)
	}
}

func decodePreview(t *testing.T, body []byte) filePreviewResponse {
	t.Helper()
	var resp filePreviewResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode preview: %v body=%s", err, body)
	}
	return resp
}

func TestFilePreviewReportsVideoAndAudio(t *testing.T) {
	env := newTestEnv(t)

	mp4 := filepath.Join(env.root, "media", "clip.mp4")
	writeTestFile(t, mp4, []byte{0, 0, 0, 0x18, 'f', 't', 'y', 'p'})
	mp3 := filepath.Join(env.root, "media", "voice.mp3")
	writeTestFile(t, mp3, []byte("ID3\x04\x00\x00\x00\x00"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/preview?path="+url.QueryEscape(mp4))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mp4 preview status = %d body=%s", resp.StatusCode, body)
	}
	video := decodePreview(t, body)
	if !video.IsVideo {
		t.Fatalf("mp4 preview isVideo = false: %+v", video)
	}
	if video.IsBinary {
		t.Fatalf("mp4 preview isBinary = true, want false")
	}
	if video.MimeType != "video/mp4" {
		t.Fatalf("mp4 mimeType = %q", video.MimeType)
	}
	if video.Content != "" {
		t.Fatalf("mp4 preview must not inline content, got %q", video.Content)
	}
	if video.Truncated {
		t.Fatalf("mp4 preview truncated = true, want false")
	}

	resp, body = rawGet(t, env.ts.URL, "/api/files/preview?path="+url.QueryEscape(mp3))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("mp3 preview status = %d body=%s", resp.StatusCode, body)
	}
	audio := decodePreview(t, body)
	if !audio.IsAudio {
		t.Fatalf("mp3 preview isAudio = false: %+v", audio)
	}
	if audio.IsBinary {
		t.Fatalf("mp3 preview isBinary = true, want false")
	}
	if audio.MimeType != "audio/mpeg" {
		t.Fatalf("mp3 mimeType = %q", audio.MimeType)
	}
	if audio.Content != "" {
		t.Fatalf("mp3 preview must not inline content, got %q", audio.Content)
	}
}

func TestFileRawVideoSupportsRange(t *testing.T) {
	env := newTestEnv(t)
	payload := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'i', 's'}
	mp4 := filepath.Join(env.root, "media", "clip.mp4")
	writeTestFile(t, mp4, payload)

	req, err := http.NewRequest(http.MethodGet, env.ts.URL+"/api/files/raw?path="+url.QueryEscape(mp4), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Range", "bytes=0-3")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("range status = %d body=%s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("content-type = %q", got)
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("accept-ranges = %q", got)
	}
	if got := resp.Header.Get("Content-Range"); !strings.HasPrefix(got, "bytes 0-3/") {
		t.Fatalf("content-range = %q", got)
	}
	if !bytes.Equal(body, payload[:4]) {
		t.Fatalf("range body = %v, want %v", body, payload[:4])
	}
}

func TestFileTreeReportsMediaFlags(t *testing.T) {
	env := newTestEnv(t)
	dir := filepath.Join(env.root, "media")
	writeTestFile(t, filepath.Join(dir, "clip.mp4"), []byte{0, 0, 0, 0x18})
	writeTestFile(t, filepath.Join(dir, "voice.mp3"), []byte("ID3\x04"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(dir))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tree status = %d body=%s", resp.StatusCode, body)
	}
	var tree struct {
		Entries []fileTreeEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &tree); err != nil {
		t.Fatalf("decode tree: %v body=%s", err, body)
	}
	byName := map[string]fileTreeEntry{}
	for _, ent := range tree.Entries {
		byName[ent.Name] = ent
	}
	if ent, ok := byName["clip.mp4"]; !ok || !ent.IsVideo {
		t.Fatalf("clip.mp4 isVideo missing: %+v", tree.Entries)
	}
	if ent, ok := byName["voice.mp3"]; !ok || !ent.IsAudio {
		t.Fatalf("voice.mp3 isAudio missing: %+v", tree.Entries)
	}
}

func TestTypeScriptExtensionRemainsText(t *testing.T) {
	env := newTestEnv(t)
	ts := filepath.Join(env.root, "src", "main.ts")
	writeTestFile(t, ts, []byte("const answer: number = 42;\n"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/preview?path="+url.QueryEscape(ts))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ts preview status = %d body=%s", resp.StatusCode, body)
	}
	preview := decodePreview(t, body)
	if preview.IsVideo {
		t.Fatalf(".ts file must not be treated as video/mp2t: %+v", preview)
	}
	if !preview.IsText {
		t.Fatalf(".ts file must remain text: %+v", preview)
	}
	if !strings.Contains(preview.MimeType, "text/typescript") {
		t.Fatalf(".ts mimeType = %q", preview.MimeType)
	}
}
