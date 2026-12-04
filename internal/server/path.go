package server

import (
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"mcp-ssh/internal/sshx"
)

// ErrOutsideSandbox is returned when a requested path escapes the sandbox.
type ErrOutsideSandbox struct {
	Requested string
	Root      string
}

func (e *ErrOutsideSandbox) Error() string {
	return fmt.Sprintf("path %q escapes the sandbox root %q", e.Requested, e.Root)
}

// lexicalPath maps a caller path onto the sandbox without touching the
// network. It rejects obvious escapes so we can fail fast before dialing.
func lexicalPath(root, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	var abs string
	switch {
	case requested == "" || requested == ".":
		abs = root
	case strings.HasPrefix(requested, "/"):
		abs = path.Clean(requested)
	default:
		abs = path.Join(root, requested)
	}
	if !insideOrEqual(abs, root) {
		return "", &ErrOutsideSandbox{Requested: requested, Root: root}
	}
	return abs, nil
}

// resolvePath maps a caller-supplied path onto the host's sandbox, following
// the final symlink. Relative paths are interpreted relative to the sandbox
// root. The resolved target must remain inside the sandbox, so a sandbox
// cannot be escaped via a symlink planted on the remote host.
func resolvePath(h *sshx.SessionHandle, requested string) (string, error) {
	root := h.Host().SandboxRoot
	abs, err := lexicalPath(root, requested)
	if err != nil {
		return "", err
	}
	return resolveContained(h, abs, root, requested)
}

// resolveParentPath resolves the parent directory (verifying containment) but
// leaves the final path element untouched, so operations that act on a symlink
// itself — stat, move, delete — do not follow it. This avoids, for example,
// deleting a symlink's target instead of the link.
func resolveParentPath(h *sshx.SessionHandle, requested string) (string, error) {
	root := h.Host().SandboxRoot
	abs, err := lexicalPath(root, requested)
	if err != nil {
		return "", err
	}
	if abs == root {
		return resolveContained(h, abs, root, requested)
	}
	dir, err := resolveContained(h, path.Dir(abs), root, requested)
	if err != nil {
		return "", err
	}
	return path.Join(dir, path.Base(abs)), nil
}

// resolveContained fully resolves abs (following symlinks, including the
// final component) and confirms the result stays inside root.
func resolveContained(h *sshx.SessionHandle, abs, root, requested string) (string, error) {
	resolved, err := resolveSymlinks(h, abs, 0)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", filesystemLabel(requested), err)
	}
	realRoot, err := resolveSymlinks(h, root, 0)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox root: %w", err)
	}
	if !insideOrEqual(resolved, realRoot) {
		return "", &ErrOutsideSandbox{Requested: requested, Root: root}
	}
	return resolved, nil
}

// maxSymlinkDepth guards against symlink loops.
const maxSymlinkDepth = 40

// resolveSymlinks resolves symlinks client-side (Lstat + ReadLink) rather than
// relying on the server's realpath, which some SFTP servers implement without
// following symlinks. Non-existent trailing components are preserved so that
// create operations can target them. Every symlink hop is resolved, so a link
// pointing outside the sandbox cannot be laundered in.
func resolveSymlinks(h *sshx.SessionHandle, abs string, depth int) (string, error) {
	if depth > maxSymlinkDepth {
		return "", errTooManyLinks
	}
	abs = path.Clean(abs)

	// Find the deepest existing ancestor, capturing its Lstat; anything below
	// it does not exist yet.
	var (
		existing string
		info     os.FileInfo
		rest     []string
	)
	cur := abs
	for {
		fi, statErr := h.SFTP().Lstat(cur)
		if statErr == nil {
			existing, info = cur, fi
			break
		}
		parent := path.Dir(cur)
		if parent == cur {
			return path.Join(append([]string{cur}, rest...)...), nil
		}
		rest = append([]string{path.Base(cur)}, rest...)
		cur = parent
	}

	if info.Mode()&os.ModeSymlink == 0 {
		return path.Join(append([]string{existing}, rest...)...), nil
	}

	target, err := h.SFTP().ReadLink(existing)
	if err != nil {
		return "", err
	}
	if !path.IsAbs(target) {
		target = path.Join(path.Dir(existing), target)
	}
	next := path.Join(append([]string{target}, rest...)...)
	return resolveSymlinks(h, next, depth+1)
}

var errTooManyLinks = errors.New("too many levels of symbolic links")

func filesystemLabel(requested string) string {
	if requested == "" || requested == "." {
		return "sandbox root"
	}
	return requested
}

// workdir returns the absolute sandboxed working directory for commands.
func workdir(h *sshx.SessionHandle) (string, error) {
	root := h.Host().SandboxRoot
	rel := h.Host().Workdir
	if rel == "" || rel == "." {
		return root, nil
	}
	return resolvePath(h, rel)
}

// insideOrEqual reports whether p is root or below it (both cleaned,
// absolute POSIX paths).
func insideOrEqual(p, root string) bool {
	if p == root {
		return true
	}
	if root == "/" {
		return strings.HasPrefix(p, "/")
	}
	return strings.HasPrefix(p, root+"/")
}

// ensureRoot creates the sandbox root if missing.
func ensureRoot(h *sshx.SessionHandle) error {
	if _, err := h.SFTP().Stat(h.Host().SandboxRoot); err == nil {
		return nil
	}
	return h.SFTP().MkdirAll(h.Host().SandboxRoot)
}
