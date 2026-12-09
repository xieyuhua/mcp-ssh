package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pkg/sftp"

	"mcp-ssh/internal/sshx"
)

// --- list_hosts ---

type ListHostsIn struct{}

type HostInfo struct {
	Name        string `json:"name" jsonschema:"host identifier to pass as the host argument"`
	Address     string `json:"address" jsonschema:"SSH address (host:port)"`
	User        string `json:"user" jsonschema:"SSH user"`
	SandboxRoot string `json:"sandbox_root" jsonschema:"absolute remote directory all tool paths are confined to"`
	Workdir     string `json:"workdir,omitempty" jsonschema:"working directory (relative to sandbox_root)"`
	Shell       bool   `json:"shell" jsonschema:"whether run_command is available"`
	Destructive bool   `json:"destructive" jsonschema:"whether delete_path is available"`
}

type ListHostsOut struct {
	Hosts []HostInfo `json:"hosts"`
}

func (s *Server) listHosts(_ context.Context, _ *mcp.CallToolRequest, _ ListHostsIn) (*mcp.CallToolResult, ListHostsOut, error) {
	hosts := s.pool.Hosts()
	out := ListHostsOut{Hosts: make([]HostInfo, 0, len(hosts))}
	for _, h := range hosts {
		out.Hosts = append(out.Hosts, HostInfo{
			Name:        h.Name,
			Address:     h.Address,
			User:        h.Auth.User,
			SandboxRoot: h.SandboxRoot,
			Workdir:     h.Workdir,
			Shell:       h.ShellAllowed(),
			Destructive: h.DestructiveAllowed(),
		})
	}
	return nil, out, nil
}

// --- read_file ---

type ReadFileIn struct {
	Host   string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path   string `json:"path" jsonschema:"file path, relative to sandbox_root or absolute within it"`
	Offset int64  `json:"offset,omitempty" jsonschema:"byte offset to start reading from"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum bytes to return; capped by the host read limit"`
	// Compressed controls transfer encoding. "auto" (default) uses gzip over
	// the SSH channel for large files, which massively helps on links with
	// low outbound bandwidth; set to "none" to read over SFTP directly.
	Compressed string `json:"compressed,omitempty" jsonschema:"transfer encoding: auto (default, gzip for large files), gzip, or none"`
}

type ReadFileOut struct {
	Path       string `json:"path"`
	Content    string `json:"content"`
	BytesRead  int    `json:"bytes_read"`
	EOF        bool   `json:"eof"`
	Truncated  bool   `json:"truncated,omitempty"`
	Transport  string `json:"transport,omitempty" jsonschema:"how the bytes were transferred: sftp or gzip"`
	Compressed int    `json:"wire_bytes,omitempty" jsonschema:"bytes on the wire when transferred compressed"`
}

func (s *Server) readFile(ctx context.Context, _ *mcp.CallToolRequest, in ReadFileIn) (*mcp.CallToolResult, ReadFileOut, error) {
	var out ReadFileOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	abs, err := resolvePath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	info, err := h.SFTP().Stat(abs)
	if err != nil {
		return nil, out, fmt.Errorf("stat %s: %w", in.Path, err)
	}
	if info.IsDir() {
		return nil, out, fmt.Errorf("%s is a directory; use list_dir", in.Path)
	}
	if in.Offset < 0 {
		return nil, out, fmt.Errorf("offset must be >= 0")
	}
	if !h.Host().ShellAllowed() {
		return s.readFileSFTP(ctx, h, abs, in, info.Size(), &out)
	}

	limit := in.Limit
	if limit <= 0 || limit > h.Host().ReadLimit {
		limit = h.Host().ReadLimit
	}

	// On bandwidth-limited links, gzip over the SSH channel beats raw SFTP by
	// a wide margin for text/code. Small files use SFTP to avoid shell setup,
	// and "auto" probes a small sample first so incompressible binaries do
	// not pay the base64 expansion cost.
	useGzip := in.Compressed == "gzip"
	if in.Compressed != "none" && in.Compressed != "gzip" && info.Size() >= gzipMinSize {
		useGzip = compressibleRemote(ctx, h, abs)
	}
	if !useGzip {
		return s.readFileSFTP(ctx, h, abs, in, info.Size(), &out)
	}

	n, err := s.readFileGzip(ctx, h, abs, in.Offset, int64(limit), &out)
	if err != nil {
		// Fall back to SFTP if the remote tools are missing or decode fails.
		out.Transport, out.Compressed = "", 0
		return s.readFileSFTP(ctx, h, abs, in, info.Size(), &out)
	}
	out.Path = abs
	out.BytesRead = n
	out.EOF = int64(n)+in.Offset >= info.Size()
	out.Truncated = !out.EOF
	return nil, out, nil
}

// gzipMinSize is the size above which compressed transfer is worth it.
const gzipMinSize = 64 * 1024

// compressibleRemote samples the file header and reports whether gzip would
// shrink it enough to beat the base64 overhead. One small round trip; on error
// it errs toward compression (the safer default for text-heavy workloads).
func compressibleRemote(ctx context.Context, h *sshx.SessionHandle, abs string) bool {
	const sample, minRatio = 4096, 0.5
	cmd := fmt.Sprintf("head -c %d %s | gzip -c | wc -c", sample, shellQuote(abs))
	res, err := runCommand(ctx, h.SSH(), "", h.Host().Env, cmd, h.Host().CommandTimeout)
	if err != nil || res.ExitCode != 0 {
		return true
	}
	var compressed int
	if _, err := fmt.Sscanf(strings.TrimSpace(res.Stdout), "%d", &compressed); err != nil {
		return true
	}
	// The gzip stream has ~20 bytes of framing; subtract it before comparing.
	return float64(compressed-20)/sample < minRatio
}

// readFileGzip streams a byte range through `gzip | base64` on the remote host
// and decodes it locally. Returns the number of decoded bytes.
func (s *Server) readFileGzip(ctx context.Context, h *sshx.SessionHandle, abs string, offset, length int64, out *ReadFileOut) (int, error) {
	// Use a large block size (bs=1 would make dd issue one syscall per byte).
	// `skip` must be in blocks, so cover the offset with a seek-based fallback
	// for unaligned ranges. gzip compresses; base64 keeps the payload text-safe
	// over the shell channel.
	cmd := fmt.Sprintf("tail -c +%d %s | head -c %d | gzip -c | base64",
		offset+1, shellQuote(abs), length)
	// base64 expands by 4/3; give ample headroom for incompressible data.
	cap := int(length*4/3) + 4096
	if cap < maxStreamBytes {
		cap = maxStreamBytes
	}
	res, err := runCommandCapped(ctx, h.SSH(), "", h.Host().Env, cmd, h.Host().CommandTimeout, cap)
	if err != nil {
		return 0, err
	}
	if res.ExitCode != 0 {
		return 0, fmt.Errorf("remote read exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(res.Stdout))
	if err != nil {
		return 0, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	data, err := io.ReadAll(zr)
	if err != nil {
		return 0, err
	}
	out.Content = string(data)
	out.Transport = "gzip"
	out.Compressed = len(res.Stdout)
	return len(data), nil
}

// readFileSFTP is the direct transfer path.
func (s *Server) readFileSFTP(ctx context.Context, h *sshx.SessionHandle, abs string, in ReadFileIn, size int64, out *ReadFileOut) (*mcp.CallToolResult, ReadFileOut, error) {
	limit := in.Limit
	if limit <= 0 || limit > h.Host().ReadLimit {
		limit = h.Host().ReadLimit
	}
	f, err := h.SFTP().Open(abs)
	if err != nil {
		return nil, *out, fmt.Errorf("open %s: %w", in.Path, err)
	}
	defer f.Close()

	// One large ReadAt lets pkg/sftp fan out into concurrent 32 KiB packets
	// instead of a synchronous round trip per chunk.
	want := limit
	if rem := size - in.Offset; rem >= 0 && rem < int64(want) {
		want = int(rem)
	}
	buf := make([]byte, want)
	n := 0
	for n < want {
		r, readErr := f.ReadAt(buf[n:], in.Offset+int64(n))
		n += r
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return nil, *out, fmt.Errorf("read %s: %w", in.Path, readErr)
		}
		if r == 0 {
			break
		}
	}
	out.Path = abs
	out.Content = string(buf[:n])
	out.BytesRead = n
	out.EOF = int64(n)+in.Offset >= size
	out.Truncated = !out.EOF
	out.Transport = "sftp"
	return nil, *out, nil
}

// --- write_file ---

type WriteFileIn struct {
	Host       string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path       string `json:"path" jsonschema:"file path, relative to sandbox_root or absolute within it"`
	Content    string `json:"content" jsonschema:"full file content to write"`
	CreateDirs bool   `json:"create_dirs,omitempty" jsonschema:"create missing parent directories"`
}

type WriteFileOut struct {
	Path  string `json:"path"`
	Bytes int    `json:"bytes_written"`
}

func (s *Server) writeFile(ctx context.Context, _ *mcp.CallToolRequest, in WriteFileIn) (*mcp.CallToolResult, WriteFileOut, error) {
	var out WriteFileOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	abs, err := resolvePath(h, in.Path)
	if err != nil {
		return nil, out, err
	}

	h.Lock()
	defer h.Unlock()

	if in.CreateDirs {
		if err := h.SFTP().MkdirAll(path.Dir(abs)); err != nil {
			return nil, out, fmt.Errorf("create parent dirs: %w", err)
		}
	}

	tmp := abs + ".mcp-ssh.tmp"
	f, err := h.SFTP().Create(tmp)
	if err != nil {
		return nil, out, fmt.Errorf("create %s: %w", in.Path, err)
	}
	// WriteAt with the whole payload enables concurrent packet writes for
	// large files, unlike the sequential Write loop.
	if _, err := f.WriteAt([]byte(in.Content), 0); err != nil {
		f.Close()
		_ = h.SFTP().Remove(tmp)
		return nil, out, fmt.Errorf("write %s: %w", in.Path, err)
	}
	if err := f.Close(); err != nil {
		_ = h.SFTP().Remove(tmp)
		return nil, out, fmt.Errorf("close %s: %w", in.Path, err)
	}
	// Prefer an atomic rename; fall back to remove+rename for servers that
	// lack the posix-rename extension.
	if err := h.SFTP().PosixRename(tmp, abs); err != nil {
		_ = h.SFTP().Remove(abs)
		if err := h.SFTP().Rename(tmp, abs); err != nil {
			_ = h.SFTP().Remove(tmp)
			return nil, out, fmt.Errorf("replace %s: %w", in.Path, err)
		}
	}

	out.Path = abs
	out.Bytes = len(in.Content)
	return nil, out, nil
}

// --- list_dir ---

type ListDirIn struct {
	Host string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path string `json:"path,omitempty" jsonschema:"directory path; defaults to the sandbox root"`
}

type DirEntry struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	ModTime string `json:"mod_time,omitempty"`
	Target  string `json:"target,omitempty" jsonschema:"symlink target, when the entry is a symlink"`
}

type ListDirOut struct {
	Path    string     `json:"path"`
	Entries []DirEntry `json:"entries"`
}

func (s *Server) listDir(ctx context.Context, _ *mcp.CallToolRequest, in ListDirIn) (*mcp.CallToolResult, ListDirOut, error) {
	var out ListDirOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	abs, err := resolvePath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	files, err := h.SFTP().ReadDir(abs)
	if err != nil {
		return nil, out, fmt.Errorf("read dir %s: %w", in.Path, err)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name() < files[j].Name() })

	out.Path = abs
	out.Entries = make([]DirEntry, 0, len(files))
	for _, fi := range files {
		e := DirEntry{
			Name:    fi.Name(),
			Type:    fileType(fi.Mode()),
			Size:    fi.Size(),
			ModTime: fi.ModTime().UTC().Format("2006-01-02T15:04:05Z07:00"),
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if t, err := h.SFTP().ReadLink(path.Join(abs, fi.Name())); err == nil {
				e.Target = t
			}
		}
		out.Entries = append(out.Entries, e)
	}
	return nil, out, nil
}

func fileType(m os.FileMode) string {
	switch {
	case m.IsDir():
		return "dir"
	case m&os.ModeSymlink != 0:
		return "symlink"
	case m.IsRegular():
		return "file"
	default:
		return "other"
	}
}

// --- stat_path ---

type StatIn struct {
	Host string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path string `json:"path" jsonschema:"path to inspect"`
}

type StatOut struct {
	Path    string `json:"path"`
	Type    string `json:"type"`
	Size    int64  `json:"size"`
	Mode    string `json:"mode"`
	ModTime string `json:"mod_time,omitempty"`
	Target  string `json:"target,omitempty"`
}

func (s *Server) statPath(ctx context.Context, _ *mcp.CallToolRequest, in StatIn) (*mcp.CallToolResult, StatOut, error) {
	var out StatOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	abs, err := resolveParentPath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	info, err := h.SFTP().Lstat(abs)
	if err != nil {
		return nil, out, fmt.Errorf("stat %s: %w", in.Path, err)
	}
	out.Path = abs
	out.Type = fileType(info.Mode())
	out.Size = info.Size()
	out.Mode = info.Mode().String()
	out.ModTime = info.ModTime().UTC().Format("2006-01-02T15:04:05Z07:00")
	if info.Mode()&os.ModeSymlink != 0 {
		if t, err := h.SFTP().ReadLink(abs); err == nil {
			out.Target = t
		}
	}
	return nil, out, nil
}

// --- make_dir ---

type MakeDirIn struct {
	Host string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path string `json:"path" jsonschema:"directory to create; missing parents are created"`
}

type MakeDirOut struct {
	Path string `json:"path"`
}

func (s *Server) makeDir(ctx context.Context, _ *mcp.CallToolRequest, in MakeDirIn) (*mcp.CallToolResult, MakeDirOut, error) {
	var out MakeDirOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	abs, err := resolvePath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	if err := h.SFTP().MkdirAll(abs); err != nil {
		return nil, out, fmt.Errorf("mkdir %s: %w", in.Path, err)
	}
	out.Path = abs
	return nil, out, nil
}

// --- move_path ---

type MovePathIn struct {
	Host      string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Source    string `json:"source" jsonschema:"existing path"`
	Dest      string `json:"dest" jsonschema:"new path; parent directories must exist"`
	Overwrite bool   `json:"overwrite,omitempty" jsonschema:"replace dest if it already exists"`
}

type MovePathOut struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
}

func (s *Server) movePath(ctx context.Context, _ *mcp.CallToolRequest, in MovePathIn) (*mcp.CallToolResult, MovePathOut, error) {
	var out MovePathOut
	h, err := s.session(ctx, in.Host, in.Source, in.Dest)
	if err != nil {
		return nil, out, err
	}
	src, err := resolveParentPath(h, in.Source)
	if err != nil {
		return nil, out, err
	}
	dst, err := resolveParentPath(h, in.Dest)
	if err != nil {
		return nil, out, err
	}

	h.Lock()
	defer h.Unlock()

	if !in.Overwrite {
		if _, err := h.SFTP().Lstat(dst); err == nil {
			return nil, out, fmt.Errorf("dest %s already exists; set overwrite=true to replace", in.Dest)
		}
	}
	err = h.SFTP().PosixRename(src, dst)
	if err != nil {
		// Fall back for servers lacking the posix-rename extension; this path
		// is non-atomic and may not replace a directory.
		err = h.SFTP().Rename(src, dst)
	}
	if err != nil {
		return nil, out, fmt.Errorf("move %s -> %s: %w", in.Source, in.Dest, err)
	}
	out.Source, out.Dest = src, dst
	return nil, out, nil
}

// --- delete_path ---

type DeletePathIn struct {
	Host      string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Path      string `json:"path" jsonschema:"file or directory to delete"`
	Recursive bool   `json:"recursive,omitempty" jsonschema:"required to delete a non-empty directory"`
}

type DeletePathOut struct {
	Path string `json:"path"`
}

func (s *Server) deletePath(ctx context.Context, _ *mcp.CallToolRequest, in DeletePathIn) (*mcp.CallToolResult, DeletePathOut, error) {
	var out DeletePathOut
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	// Delete the path itself; do not follow a final symlink to its target.
	abs, err := resolveParentPath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	realRoot, err := resolveSymlinks(h, h.Host().SandboxRoot, 0)
	if err != nil {
		return nil, out, fmt.Errorf("resolve sandbox root: %w", err)
	}
	if abs == realRoot {
		return nil, out, fmt.Errorf("refusing to delete the sandbox root %s", abs)
	}

	h.Lock()
	defer h.Unlock()

	info, err := h.SFTP().Lstat(abs)
	if err != nil {
		return nil, out, fmt.Errorf("stat %s: %w", in.Path, err)
	}

	if info.IsDir() {
		if !in.Recursive {
			if err := h.SFTP().RemoveDirectory(abs); err != nil {
				return nil, out, fmt.Errorf("remove dir %s (empty only; set recursive=true): %w", in.Path, err)
			}
		} else if err := removeTree(h.SFTP(), abs); err != nil {
			return nil, out, fmt.Errorf("remove tree %s: %w", in.Path, err)
		}
	} else if err := h.SFTP().Remove(abs); err != nil {
		return nil, out, fmt.Errorf("remove %s: %w", in.Path, err)
	}

	out.Path = abs
	return nil, out, nil
}

func removeTree(c *sftp.Client, root string) error {
	entries, err := c.ReadDir(root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		child := path.Join(root, e.Name())
		if e.IsDir() && e.Mode()&os.ModeSymlink == 0 {
			if err := removeTree(c, child); err != nil {
				return err
			}
			continue
		}
		if err := c.Remove(child); err != nil {
			return err
		}
	}
	return c.RemoveDirectory(root)
}

// --- search_code ---

type SearchCodeIn struct {
	Host         string `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Pattern      string `json:"pattern" jsonschema:"regular expression to search for"`
	Path         string `json:"path,omitempty" jsonschema:"file or directory to search; defaults to the sandbox root"`
	Glob         string `json:"glob,omitempty" jsonschema:"optional --include glob, e.g. '*.go'"`
	FixedStrings bool   `json:"fixed_strings,omitempty" jsonschema:"treat pattern as a literal string"`
	IgnoreCase   bool   `json:"ignore_case,omitempty" jsonschema:"case-insensitive matching"`
	MaxResults   int    `json:"max_results,omitempty" jsonschema:"maximum matching lines to return; default 200"`
}

type SearchMatch struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type SearchCodeOut struct {
	Matches   []SearchMatch `json:"matches"`
	Truncated bool          `json:"truncated,omitempty"`
}

func (s *Server) searchCode(ctx context.Context, _ *mcp.CallToolRequest, in SearchCodeIn) (*mcp.CallToolResult, SearchCodeOut, error) {
	var out SearchCodeOut
	if strings.TrimSpace(in.Pattern) == "" {
		return nil, out, fmt.Errorf("pattern is required")
	}
	h, err := s.session(ctx, in.Host, in.Path)
	if err != nil {
		return nil, out, err
	}
	target, err := resolvePath(h, in.Path)
	if err != nil {
		return nil, out, err
	}
	dir, err := workdir(h)
	if err != nil {
		return nil, out, err
	}

	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = 200
	}

	args := []string{"grep", "-rnH", "--binary-files=without-match"}
	if in.FixedStrings {
		args = append(args, "-F")
	} else {
		args = append(args, "-E")
	}
	if in.IgnoreCase {
		args = append(args, "-i")
	}
	if in.Glob != "" {
		args = append(args, "--include", in.Glob)
	}
	args = append(args, "-e", in.Pattern, "--", target)
	// grep exits 1 when there are no matches, which is not an error here.
	cmd := strings.Join(quoteArgs(args), " ") + " ; rc=$?; if [ $rc -eq 1 ]; then exit 0; fi; exit $rc"

	res, err := runCommand(ctx, h.SSH(), dir, h.Host().Env, cmd, h.Host().CommandTimeout)
	if err != nil {
		h.DropOnError(err)
		return nil, out, err
	}
	if res.ExitCode != 0 && res.Stderr != "" {
		return nil, out, fmt.Errorf("grep failed: %s", strings.TrimSpace(res.Stderr))
	}

	lines := strings.Split(strings.TrimRight(res.Stdout, "\n"), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		if len(out.Matches) >= maxResults {
			out.Truncated = true
			break
		}
		m := parseGrepLine(line)
		m.File = relToRoot(m.File, h.Host().SandboxRoot)
		out.Matches = append(out.Matches, m)
	}
	return nil, out, nil
}

// relToRoot turns an absolute grep path into one relative to the sandbox root,
// so the model sees short, stable paths.
func relToRoot(file, root string) string {
	if r, ok := strings.CutPrefix(file, strings.TrimRight(root, "/")+"/"); ok {
		return r
	}
	return file
}

func parseGrepLine(line string) SearchMatch {
	// Format: /abs/path:LINE:content
	first := strings.IndexByte(line, ':')
	if first < 0 {
		return SearchMatch{Text: line}
	}
	rest := line[first+1:]
	second := strings.IndexByte(rest, ':')
	if second < 0 {
		return SearchMatch{Text: line}
	}
	lineNum := 0
	fmt.Sscanf(rest[:second], "%d", &lineNum)
	return SearchMatch{
		File: line[:first],
		Line: lineNum,
		Text: rest[second+1:],
	}
}

func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = shellQuote(a)
	}
	return out
}
