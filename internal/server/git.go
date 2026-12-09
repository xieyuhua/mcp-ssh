package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-ssh/internal/sshx"
)

// Git tools run inside the sandbox's workdir and are read-only. When the
// directory is not a repository they return is_repo=false plus a hint instead
// of a raw git error.

type GitStatusIn struct {
	Host string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
}

type GitChange struct {
	Status string `json:"status" jsonschema:"porcelain status code, e.g. M, A, ??, D"`
	Path   string `json:"path"`
}

type GitStatusOut struct {
	IsRepo  bool        `json:"is_repo"`
	Branch  string      `json:"branch,omitempty"`
	Workdir string      `json:"workdir"`
	Changes []GitChange `json:"changes"`
	Recent  []string    `json:"recent,omitempty" jsonschema:"recent commit subjects, newest first"`
	Hint    string      `json:"hint,omitempty"`
}

func (s *Server) gitStatus(ctx context.Context, _ *mcp.CallToolRequest, in GitStatusIn) (*mcp.CallToolResult, GitStatusOut, error) {
	var out GitStatusOut
	h, err := s.session(ctx, in.Host)
	if err != nil {
		return nil, out, err
	}
	dir, err := workdir(h)
	if err != nil {
		return nil, out, err
	}
	out.Workdir = dir
	out.Changes = []GitChange{}

	if !isGitRepo(ctx, h, dir) {
		out.Hint = gitInitHint
		return nil, out, nil
	}
	out.IsRepo = true

	if br, err := runGit(ctx, h, dir, "rev-parse", "--abbrev-ref", "HEAD"); err != nil {
		return nil, out, err
	} else if br.ExitCode == 0 {
		out.Branch = strings.TrimSpace(br.Stdout)
	}
	if st, err := runGit(ctx, h, dir, "status", "--porcelain"); err != nil {
		return nil, out, err
	} else if st.ExitCode == 0 {
		out.Changes = parseGitStatus(st.Stdout)
	}
	if lg, err := runGit(ctx, h, dir, "log", "--oneline", "-10", "--format=%h %s"); err != nil {
		return nil, out, err
	} else if lg.ExitCode == 0 {
		out.Recent = nonEmptyLines(lg.Stdout)
	}
	return nil, out, nil
}

type GitDiffIn struct {
	Host   string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path   string `json:"path,omitempty" jsonschema:"limit the diff to this path (relative to the sandbox)"`
	Staged bool   `json:"staged,omitempty" jsonschema:"diff staged (index) changes instead of the working tree"`
}

type GitDiffOut struct {
	IsRepo  bool   `json:"is_repo"`
	Workdir string `json:"workdir"`
	Diff    string `json:"diff"`
	Empty   bool   `json:"empty" jsonschema:"true when there are no uncommitted changes"`
	Hint    string `json:"hint,omitempty"`
}

func (s *Server) gitDiff(ctx context.Context, _ *mcp.CallToolRequest, in GitDiffIn) (*mcp.CallToolResult, GitDiffOut, error) {
	var out GitDiffOut
	h, err := s.session(ctx, in.Host)
	if err != nil {
		return nil, out, err
	}
	dir, err := workdir(h)
	if err != nil {
		return nil, out, err
	}
	out.Workdir = dir

	if !isGitRepo(ctx, h, dir) {
		out.Hint = gitInitHint
		return nil, out, nil
	}
	out.IsRepo = true

	args := []string{"diff", "--no-color"}
	if in.Staged {
		args = append(args, "--cached")
	}
	if strings.TrimSpace(in.Path) != "" {
		// Resolve so the path stays inside the sandbox, then make it relative.
		abs, err := resolvePath(h, in.Path)
		if err != nil {
			return nil, out, err
		}
		args = append(args, "--", relToRoot(abs, h.Host().SandboxRoot))
	}
	d, err := runGit(ctx, h, dir, args...)
	if err != nil {
		return nil, out, err
	}
	out.Diff = d.Stdout
	out.Empty = strings.TrimSpace(d.Stdout) == ""
	if out.Empty {
		out.Hint = "no uncommitted changes (untracked files do not appear in diff; see git_status)"
	}
	return nil, out, nil
}

type ExportDiffIn struct {
	Host   string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path   string `json:"path,omitempty" jsonschema:"limit the diff to this path (relative to the sandbox)"`
	Staged bool   `json:"staged,omitempty" jsonschema:"export staged (index) changes instead of the working tree"`
}

type ExportDiffOut struct {
	IsRepo    bool   `json:"is_repo"`
	Workdir   string `json:"workdir"`
	Empty     bool   `json:"empty"`
	LocalPath string `json:"local_path,omitempty" jsonschema:"absolute path of the written patch file, empty if export is disabled"`
	Bytes     int    `json:"bytes"`
	Diff      string `json:"diff"`
	Hint      string `json:"hint,omitempty"`
}

// exportDiff reuses gitDiff to obtain the diff, then writes it to a local
// patch file so a human can open it in a local editor while the files stay on
// the remote host.
func (s *Server) exportDiff(ctx context.Context, req *mcp.CallToolRequest, in ExportDiffIn) (*mcp.CallToolResult, ExportDiffOut, error) {
	var out ExportDiffOut
	_, d, err := s.gitDiff(ctx, req, GitDiffIn{Host: in.Host, Path: in.Path, Staged: in.Staged})
	if err != nil {
		return nil, out, err
	}
	out.IsRepo = d.IsRepo
	out.Workdir = d.Workdir
	out.Empty = d.Empty
	out.Diff = d.Diff
	out.Hint = d.Hint
	out.Bytes = len(d.Diff)

	if !d.IsRepo || d.Empty {
		return nil, out, nil
	}
	if s.exportDir == "" {
		out.Hint = "export dir not configured; run with -export-dir to write patch files locally"
		return nil, out, nil
	}
	if err := os.MkdirAll(s.exportDir, 0o755); err != nil {
		return nil, out, fmt.Errorf("create export dir: %w", err)
	}
	name := fmt.Sprintf("mcp-ssh-%s-%s.patch", sanitizeName(in.Host), time.Now().Format("20060102-150405"))
	dest := filepath.Join(s.exportDir, name)
	if err := os.WriteFile(dest, []byte(d.Diff), 0o644); err != nil {
		return nil, out, fmt.Errorf("write patch: %w", err)
	}
	abs, _ := filepath.Abs(dest)
	out.LocalPath = abs
	return nil, out, nil
}

func sanitizeName(s string) string {
	if s == "" {
		return "host"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

const gitInitHint = "not a git repository; run `git init && git add -A && git commit -m initial` in the sandbox to enable change tracking"

func isGitRepo(ctx context.Context, h *sshx.SessionHandle, dir string) bool {
	r, err := runGit(ctx, h, dir, "rev-parse", "--is-inside-work-tree")
	return err == nil && r.ExitCode == 0 && strings.TrimSpace(r.Stdout) == "true"
}

// runGit executes git in dir through the sandboxed shell runner.
func runGit(ctx context.Context, h *sshx.SessionHandle, dir string, args ...string) (*runResult, error) {
	cmd := strings.Join(quoteArgs(append([]string{"git"}, args...)), " ")
	return runCommand(ctx, h.SSH(), dir, h.Host().Env, cmd, h.Host().CommandTimeout)
}

// parseGitStatus parses `git status --porcelain` lines (XY path, with rename
// arrows preserved in the path).
func parseGitStatus(stdout string) []GitChange {
	changes := make([]GitChange, 0)
	for _, line := range nonEmptyLines(stdout) {
		if len(line) < 3 {
			continue
		}
		changes = append(changes, GitChange{
			Status: strings.TrimSpace(line[:2]),
			Path:   strings.TrimSpace(line[3:]),
		})
	}
	return changes
}

func nonEmptyLines(s string) []string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if l = strings.TrimRight(l, "\r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}
