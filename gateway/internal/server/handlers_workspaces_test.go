package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"grock/gateway/internal/driver"
)

type workspaceCreateResponse struct {
	Dir    string `json:"dir"`
	Name   string `json:"name"`
	Parent string `json:"parent"`
}

func realRoot(t *testing.T, env *testEnv) string {
	t.Helper()
	root, err := driver.ResolveWithinRoot(env.root, env.root)
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}
	return root
}

func createWorkspace(t *testing.T, env *testEnv, body map[string]any) (*http.Response, []byte) {
	t.Helper()
	return env.do(t, http.MethodPost, "/api/workspaces", body)
}

func decodeWorkspace(t *testing.T, data []byte) workspaceCreateResponse {
	t.Helper()
	var out workspaceCreateResponse
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode workspace response %s: %v", data, err)
	}
	return out
}

func listWorkspaceDirs(t *testing.T, env *testEnv, dir string) []workspaceEntry {
	t.Helper()
	path := "/api/workspaces"
	if dir != "" {
		path += "?dir=" + dir
	}
	resp, data := env.do(t, http.MethodGet, path, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, resp.StatusCode, data)
	}
	var out struct {
		Dirs []workspaceEntry `json:"dirs"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode workspaces: %v", err)
	}
	return out.Dirs
}

func hasWorkspaceDir(dirs []workspaceEntry, path string) bool {
	for _, d := range dirs {
		if d.Path == path {
			return true
		}
	}
	return false
}

func TestCreateWorkspaceViaParentAndName(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)

	resp, data := createWorkspace(t, env, map[string]any{"name": "my-app"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d %s", resp.StatusCode, data)
	}
	got := decodeWorkspace(t, data)
	want := filepath.Join(root, "my-app")
	if got.Dir != want || got.Name != "my-app" {
		t.Fatalf("create response = %+v, want dir %q", got, want)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("created dir missing: %v", err)
	}
	if dirs := listWorkspaceDirs(t, env, root); !hasWorkspaceDir(dirs, want) {
		t.Fatalf("created dir not visible in listing: %+v", dirs)
	}
}

func TestCreateWorkspaceNestedName(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)

	resp, data := createWorkspace(t, env, map[string]any{"name": "projects/my-app"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create nested = %d %s", resp.StatusCode, data)
	}
	got := decodeWorkspace(t, data)
	want := filepath.Join(root, "projects", "my-app")
	if got.Dir != want || got.Name != "my-app" {
		t.Fatalf("nested response = %+v, want dir %q", got, want)
	}
	if got.Parent != filepath.Join(root, "projects") {
		t.Fatalf("nested parent = %q", got.Parent)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("nested dir missing: %v", err)
	}
	if dirs := listWorkspaceDirs(t, env, filepath.Join(root, "projects")); !hasWorkspaceDir(dirs, want) {
		t.Fatalf("nested dir not visible: %+v", dirs)
	}
}

func TestCreateWorkspaceViaPath(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)
	target := filepath.Join(root, "by-path")

	resp, data := createWorkspace(t, env, map[string]any{"path": target})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create by path = %d %s", resp.StatusCode, data)
	}
	got := decodeWorkspace(t, data)
	if got.Dir != target || got.Name != "by-path" {
		t.Fatalf("path response = %+v, want dir %q", got, target)
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		t.Fatalf("path dir missing: %v", err)
	}
}

func TestCreateWorkspaceDuplicateConflict(t *testing.T) {
	env := newTestEnv(t)
	if resp, data := createWorkspace(t, env, map[string]any{"name": "dup"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("first create = %d %s", resp.StatusCode, data)
	}
	resp, data := createWorkspace(t, env, map[string]any{"name": "dup"})
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate create = %d %s, want 409", resp.StatusCode, data)
	}
}

func TestCreateWorkspaceExistingFile(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)
	if err := os.WriteFile(filepath.Join(root, "blocker.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	resp, data := createWorkspace(t, env, map[string]any{"name": "blocker.txt"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("existing file = %d %s, want 400", resp.StatusCode, data)
	}
}

func TestCreateWorkspaceInvalidNames(t *testing.T) {
	env := newTestEnv(t)
	for _, name := range []string{"../escape", ".", "", "/abs", "a//b", "a/./b"} {
		resp, data := createWorkspace(t, env, map[string]any{"name": name})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("name %q = %d %s, want 400", name, resp.StatusCode, data)
		}
	}
}

func TestCreateWorkspaceOutsideAllowedRoot(t *testing.T) {
	env := newTestEnv(t)
	outside := t.TempDir()
	target := filepath.Join(outside, "new-project")
	resp, data := createWorkspace(t, env, map[string]any{"path": target})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("outside path = %d %s, want 201", resp.StatusCode, data)
	}
	if st, err := os.Stat(target); err != nil || !st.IsDir() {
		t.Fatalf("outside workspace missing: %v", err)
	}
}

func TestCreateWorkspaceFollowsSymlinkOutsideRoot(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)
	outside := t.TempDir()
	link := filepath.Join(root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	resp, data := createWorkspace(t, env, map[string]any{"name": "link/newdir"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("symlink path = %d %s, want 201", resp.StatusCode, data)
	}
	if st, err := os.Stat(filepath.Join(outside, "newdir")); err != nil || !st.IsDir() {
		t.Fatalf("symlink target workspace missing: %v", err)
	}
}

func TestCreateWorkspaceSensitiveNamesAllowed(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)
	for _, name := range []string{".ssh", ".gemini/sub"} {
		resp, data := createWorkspace(t, env, map[string]any{"name": name})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("name %q = %d %s, want 201", name, resp.StatusCode, data)
		}
		want := filepath.Join(root, name)
		if st, err := os.Stat(want); err != nil || !st.IsDir() {
			t.Fatalf("workspace %q missing: %v", want, err)
		}
	}
}

func TestGetWorkspacesMissingDirNotFound(t *testing.T) {
	env := newTestEnv(t)
	root := realRoot(t, env)
	resp, data := env.do(t, http.MethodGet, "/api/workspaces?dir="+filepath.Join(root, "does-not-exist"), nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing dir = %d %s, want 404", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), "directory not found") {
		t.Fatalf("missing dir body = %s", data)
	}
}
