package server

import (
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
