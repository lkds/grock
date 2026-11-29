package server

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"grock/gateway/internal/driver"
)

const (
	gitMaxDiffBytes = 256 << 10
	gitCommandLimit = 5 * time.Second
)

type gitFileStatus struct {
	Path      string `json:"path"`
	FullPath  string `json:"fullPath"`
	Status    string `json:"status"`
	Staged    bool   `json:"staged"`
	Untracked bool   `json:"untracked"`
	Added     int    `json:"added"`
	Deleted   int    `json:"deleted"`
}

type gitStatusResponse struct {
	IsRepo bool            `json:"isRepo"`
	Root   string          `json:"root,omitempty"`
	Dir    string          `json:"dir,omitempty"`
	Branch string          `json:"branch,omitempty"`
	Files  []gitFileStatus `json:"files"`
}

type gitDiffResponse struct {
	Path      string `json:"path"`
	FullPath  string `json:"fullPath"`
	Status    string `json:"status"`
	Diff      string `json:"diff"`
	Truncated bool   `json:"truncated"`
}

// handleFileGit implements the read-only GET /api/files/git endpoint.
func (s *Server) handleFileGit(w http.ResponseWriter, r *http.Request) {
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
	if err != nil || !st.IsDir() {
		writeError(w, http.StatusBadRequest, "not a directory")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), gitCommandLimit)
	defer cancel()
	top, err := runGit(ctx, resolved, "rev-parse", "--show-toplevel")
	if err != nil {
		writeJSON(w, http.StatusOK, gitStatusResponse{IsRepo: false, Dir: resolved, Files: []gitFileStatus{}})
		return
	}
	root, err := driver.ResolveWithinRoot(s.cfg.AllowedRoot, strings.TrimSpace(top))
	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return
	}
	if isSensitivePath(root) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}

	if rawPath := strings.TrimSpace(r.URL.Query().Get("path")); rawPath != "" {
		s.handleGitDiff(ctx, w, root, rawPath)
		return
	}

	branch := gitBranch(ctx, root)
	files, err := gitStatusFiles(ctx, root)
	if err != nil {
		writeError(w, http.StatusBadGateway, "git status: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, gitStatusResponse{IsRepo: true, Root: root, Branch: branch, Files: files})
}

func (s *Server) handleGitDiff(ctx context.Context, w http.ResponseWriter, root, rawPath string) {
	rel, full, err := resolveGitRelative(s.cfg.AllowedRoot, root, rawPath)
	if err != nil {
		writeFileError(w, err)
		return
	}
	if isSensitivePath(full) {
		writeError(w, http.StatusForbidden, errFileForbidden.Error())
		return
	}
	status, untracked, _ := gitFileStage(ctx, root, rel)
	var diff string
	if untracked {
		diff = untrackedDiff(full, rel)
	} else {
		out, derr := runGit(ctx, root, "diff", "HEAD", "--", rel)
		if derr != nil || strings.TrimSpace(out) == "" {
			out, derr = runGit(ctx, root, "diff", "--", rel)
		}
		if derr != nil {
			writeError(w, http.StatusBadGateway, "git diff: "+derr.Error())
			return
		}
		diff = out
	}
	diff, truncated := truncateGitDiff(diff)
	writeJSON(w, http.StatusOK, gitDiffResponse{
		Path:      rel,
		FullPath:  full,
		Status:    status,
		Diff:      diff,
		Truncated: truncated,
	})
}

func resolveGitRelative(allowedRoot, repoRoot, raw string) (string, string, error) {
	var full string
	if filepath.IsAbs(raw) {
		resolved, err := driver.ResolveWithinRoot(allowedRoot, raw)
		if err != nil {
			return "", "", err
		}
		full = resolved
	} else {
		resolved, err := driver.ResolveWithinRoot(allowedRoot, filepath.Join(repoRoot, filepath.FromSlash(raw)))
		if err != nil {
			return "", "", err
		}
		full = resolved
	}
	rel, err := filepath.Rel(repoRoot, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("%w: %s is outside repository", driver.ErrOutsideAllowedRoot, full)
	}
	return filepath.ToSlash(rel), full, nil
}

// gitStatusFiles parses `git status --porcelain=v1 -z` and enriches each entry
// with numstat line counts.
func gitStatusFiles(ctx context.Context, root string) ([]gitFileStatus, error) {
	out, err := runGit(ctx, root, "status", "--porcelain=v1", "-z")
	if err != nil {
		return nil, err
	}
	records := strings.Split(out, "\x00")
	files := make([]gitFileStatus, 0)
	for i := 0; i < len(records); i++ {
		rec := records[i]
		if len(rec) < 4 {
			continue
		}
		code := rec[:2]
		if code == "!!" {
			continue
		}
		rel := rec[3:]
		if code[0] == 'R' || code[0] == 'C' || code[1] == 'R' || code[1] == 'C' {
			// The next NUL-separated record is the original path.
			i++
		}
		full := filepath.Join(root, filepath.FromSlash(rel))
		if isSensitivePath(full) {
			continue
		}
		untracked := code == "??" || code[0] == '?'
		staged := !untracked && code[0] != ' '
		status := statusLetter(code)
		item := gitFileStatus{
			Path:      filepath.ToSlash(rel),
			FullPath:  full,
			Status:    status,
			Staged:    staged,
			Untracked: untracked,
		}
		if untracked {
			item.Added = countLines(full)
		} else {
			item.Added, item.Deleted = gitNumstat(ctx, root, rel)
		}
		files = append(files, item)
	}
	return files, nil
}

func statusLetter(code string) string {
	if code == "??" {
		return "?"
	}
	if code[1] != ' ' && code[1] != '?' {
		return string(code[1])
	}
	if code[0] != ' ' && code[0] != '?' {
		return string(code[0])
	}
	return "?"
}

func gitNumstat(ctx context.Context, root, rel string) (int, int) {
	out, err := runGit(ctx, root, "diff", "HEAD", "--numstat", "--", rel)
	if err != nil || strings.TrimSpace(out) == "" {
		out, err = runGit(ctx, root, "diff", "--numstat", "--", rel)
	}
	if err != nil {
		return 0, 0
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 {
		return 0, 0
	}
	fields := strings.Split(lines[0], "\t")
	if len(fields) < 2 {
		return 0, 0
	}
	added, _ := strconv.Atoi(fields[0])
	deleted, _ := strconv.Atoi(fields[1])
	return added, deleted
}

func gitFileStage(ctx context.Context, root, rel string) (string, bool, bool) {
	out, err := runGit(ctx, root, "status", "--porcelain=v1", "-z", "--", rel)
	if err != nil {
		return "?", false, false
	}
	records := strings.Split(out, "\x00")
	for _, rec := range records {
		if len(rec) < 4 {
			continue
		}
		code := rec[:2]
		untracked := code == "??"
		staged := !untracked && code[0] != ' '
		return statusLetter(code), untracked, staged
	}
	return "?", false, false
}

func countLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	buf := make([]byte, 64<<10)
	count := 0
	last := byte('\n')
	total := 0
	for {
		n, err := f.Read(buf)
		if n > 0 {
			total += n
			if total > 8<<20 {
				break
			}
			if bytes.IndexByte(buf[:n], 0) >= 0 {
				return 0
			}
			count += bytes.Count(buf[:n], []byte{'\n'})
			last = buf[n-1]
		}
		if err != nil {
			break
		}
	}
	if last != '\n' {
		count++
	}
	return count
}

func untrackedDiff(full, rel string) string {
	data, err := os.ReadFile(full)
	if err != nil {
		return ""
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return "Binary file not shown\n"
	}
	if len(data) > gitMaxDiffBytes {
		data = data[:gitMaxDiffBytes]
		for len(data) > 0 && !utf8.Valid(data) {
			data = data[:len(data)-1]
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "diff --git a/%s b/%s\nnew file mode 100644\n--- /dev/null\n+++ b/%s\n", rel, rel, rel)
	text := string(data)
	if text != "" {
		for _, line := range strings.SplitAfter(text, "\n") {
			if line == "" {
				continue
			}
			line = strings.TrimSuffix(line, "\n")
			b.WriteString("+")
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return b.String()
}

func truncateGitDiff(diff string) (string, bool) {
	if len(diff) <= gitMaxDiffBytes {
		return diff, false
	}
	cut := diff[:gitMaxDiffBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "\n... [diff 已截断] ...\n", true
}

func gitBranch(ctx context.Context, root string) string {
	if out, err := runGit(ctx, root, "symbolic-ref", "--short", "HEAD"); err == nil && strings.TrimSpace(out) != "" {
		return strings.TrimSpace(out)
	}
	if out, err := runGit(ctx, root, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
		return strings.TrimSpace(out)
	}
	return ""
}

// runGit executes git without a shell, bounded by the caller's context.
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	full := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("%s", msg)
	}
	return string(out), nil
}
