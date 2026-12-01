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

// TestQoderCredentialDirsAreForbidden pins the file API hardening for Qoder:
// neither directory listings nor raw file reads may expose ~/.qoder/.auth or
// any credentials under ~/.qodersec.
func TestQoderCredentialDirsAreForbidden(t *testing.T) {
	env := newTestEnv(t)

	for _, dirName := range []string{".qoder", ".qodersec"} {
		dir := filepath.Join(env.root, dirName)
		auth := filepath.Join(dir, ".auth")
		writeTestFile(t, auth, []byte("qoder-secret-token"))

		resp, body := rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(dir))
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s tree status = %d body=%s", dirName, resp.StatusCode, body)
		}

		for _, ep := range []string{"/api/files/raw", "/api/files/preview"} {
			resp, body := rawGet(t, env.ts.URL, ep+"?path="+url.QueryEscape(auth))
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("%s %s status = %d body=%s", dirName, ep, resp.StatusCode, body)
			}
			if strings.Contains(string(body), "qoder-secret-token") {
				t.Fatalf("%s %s leaked credentials", dirName, ep)
			}
		}
	}

	// The root listing must hide both directories entirely.
	resp, body := rawGet(t, env.ts.URL, "/api/files/tree")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("root tree status = %d body=%s", resp.StatusCode, body)
	}
	for _, dirName := range []string{".qoder", ".qodersec"} {
		if strings.Contains(string(body), dirName) {
			t.Fatalf("root tree leaked %s: %s", dirName, body)
		}
	}
}

// TestBailianConfigDirIsForbidden pins the file API hardening for Aliyun
// Bailian: ~/.bailian/config.json holds API keys and the directory must never
// be listable or readable through the file endpoints.
func TestBailianConfigDirIsForbidden(t *testing.T) {
	env := newTestEnv(t)

	dir := filepath.Join(env.root, ".bailian")
	cfg := filepath.Join(dir, "config.json")
	writeTestFile(t, cfg, []byte("sk-sp-bailian-secret"))

	resp, body := rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(dir))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf(".bailian tree status = %d body=%s", resp.StatusCode, body)
	}

	for _, ep := range []string{"/api/files/raw", "/api/files/preview"} {
		resp, body := rawGet(t, env.ts.URL, ep+"?path="+url.QueryEscape(cfg))
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf(".bailian %s status = %d body=%s", ep, resp.StatusCode, body)
		}
		if strings.Contains(string(body), "sk-sp-bailian-secret") {
			t.Fatalf(".bailian %s leaked credentials", ep)
		}
	}

	resp, body = rawGet(t, env.ts.URL, "/api/files/tree")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("root tree status = %d body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), ".bailian") {
		t.Fatalf("root tree leaked .bailian: %s", body)
	}
}

// TestGitHubCLIHostsFileIsForbidden pins the file API hardening for the GitHub
// CLI: ~/.config/gh/hosts.yml stores OAuth tokens and must never be readable
// through the file endpoints.
func TestGitHubCLIHostsFileIsForbidden(t *testing.T) {
	env := newTestEnv(t)

	dir := filepath.Join(env.root, ".config", "gh")
	hosts := filepath.Join(dir, "hosts.yml")
	writeTestFile(t, hosts, []byte("oauth_token: dummy_oauth_token_value"))

	for _, ep := range []string{"/api/files/raw", "/api/files/preview"} {
		resp, body := rawGet(t, env.ts.URL, ep+"?path="+url.QueryEscape(hosts))
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s status = %d body=%s", ep, resp.StatusCode, body)
		}
		if strings.Contains(string(body), "dummy_oauth_token_value") {
			t.Fatalf("%s leaked OAuth token", ep)
		}
	}

	// Directory listings must hide the credential file as well.
	resp, body := rawGet(t, env.ts.URL, "/api/files/tree?dir="+url.QueryEscape(dir))
	if resp.StatusCode == http.StatusForbidden {
		return
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tree status = %d body=%s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "hosts.yml") {
		t.Fatalf("tree leaked hosts.yml: %s", body)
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
