// Package server registers the MCP tools that expose a sandboxed view of
// remote hosts to an AI coding client.
package server

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-ssh/internal/config"
	"mcp-ssh/internal/sshx"
)

// Version is stamped into the MCP server info.
const Version = "0.1.0"

// Server bundles the tool layer with the connection pool.
type Server struct {
	pool *sshx.Pool
	log  *slog.Logger
	// exportDir is a local directory where diff exports are written. Empty
	// means exports are disabled.
	exportDir string
}

// Build creates the MCP server and registers every tool. The same server may
// be shared across HTTP sessions.
func Build(hosts []config.Host, logger *slog.Logger) (*mcp.Server, *sshx.Pool) {
	return BuildWithOptions(hosts, logger, Options{})
}

// Options configures optional behaviour of the tool layer.
type Options struct {
	// ExportDir is a local directory the export_diff tool writes patch files
	// to. When empty, export_diff still renders the diff but does not write a
	// file.
	ExportDir string
}

// BuildWithOptions is Build with explicit options.
func BuildWithOptions(hosts []config.Host, logger *slog.Logger, opts Options) (*mcp.Server, *sshx.Pool) {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Server{pool: sshx.New(hosts), log: logger, exportDir: opts.ExportDir}

	mcpServer := mcp.NewServer(&mcp.Implementation{
		Name:    "mcp-ssh",
		Version: Version,
	}, &mcp.ServerOptions{
		Instructions: instructions,
		Logger:       logger,
	})

	s.register(mcpServer)
	return mcpServer, s.pool
}

const instructions = `You are connected to remote development sandboxes over SSH.
Every path is relative to the target host's sandbox_root unless it is an absolute path that still resolves inside that root. Paths escaping the sandbox are rejected.
Start with list_hosts if you do not know the host name. When only one host is configured the host argument may be omitted.
Prefer read_file / write_file / list_dir over shell pipelines so edits are atomic and paths stay sandboxed.
run_command executes with 'sh -lc' inside the host's workdir and returns exit_code, stdout and stderr.`

func (s *Server) register(srv *mcp.Server) {
	hosts := s.pool.Hosts()
	shellOK, destrOK := false, false
	for _, h := range hosts {
		shellOK = shellOK || h.ShellAllowed()
		destrOK = destrOK || h.DestructiveAllowed()
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_hosts",
		Description: "List the configured remote hosts, their sandbox roots and working directories.",
		Annotations: readOnly(),
	}, s.listHosts)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "read_file",
		Description: "Read a UTF-8 text file from a host. Supports byte offset/limit; returns at most the host read limit.",
		Annotations: readOnly(),
	}, s.readFile)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "write_file",
		Description: "Write (create or replace) a text file atomically. Creates parent directories when create_dirs is true.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, s.writeFile)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_dir",
		Description: "List entries of a directory, showing type, size and name. Defaults to the sandbox root.",
		Annotations: readOnly(),
	}, s.listDir)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "stat_path",
		Description: "Show type, size, mode, modification time and symlink target for a path.",
		Annotations: readOnly(),
	}, s.statPath)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "make_dir",
		Description: "Create a directory and any missing parents inside the sandbox.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(false)},
	}, s.makeDir)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "move_path",
		Description: "Rename or move a file/directory within the same host. Refuses to overwrite unless overwrite is true.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
	}, s.movePath)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_code",
		Description: "Recursively search file contents with grep (extended regex by default). Returns matching lines with path:line prefixes.",
		Annotations: readOnly(),
	}, s.searchCode)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "git_status",
		Description: "Show the working tree state of the sandbox's git repo: branch, changed files (porcelain) and recent commits. Use after edits to see what changed.",
		Annotations: readOnly(),
	}, s.gitStatus)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "git_diff",
		Description: "Show the diff of uncommitted changes (working tree vs HEAD) or a single file, limited to the sandbox repo. Use after edits to review the exact changes.",
		Annotations: readOnly(),
	}, s.gitDiff)

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "export_diff",
		Description: "Write the sandbox repo's uncommitted diff to a local .patch file (when an export directory is configured) and return both the diff and the local path, so a human can review changes in a local editor.",
		Annotations: readOnly(),
	}, s.exportDiff)

	if shellOK {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "run_command",
			Description: "Run a shell command on a host inside its sandboxed workdir. Returns exit code, stdout and stderr. Output is capped.",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
		}, s.runCommandTool)
	}
	if destrOK {
		mcp.AddTool(srv, &mcp.Tool{
			Name:        "delete_path",
			Description: "Delete a file or directory inside the sandbox. Directories require recursive=true. The sandbox root cannot be deleted.",
			Annotations: &mcp.ToolAnnotations{DestructiveHint: boolPtr(true)},
		}, s.deletePath)
	}
}

func readOnly() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: boolPtr(false)}
}

func boolPtr(b bool) *bool { return &b }

// session resolves a host and ensures its sandbox exists. Any requested paths
// are lexically validated first so bad input fails before we dial.
func (s *Server) session(ctx context.Context, hostName string, requestedPaths ...string) (*sshx.SessionHandle, error) {
	hcfg, err := s.pool.Config(hostName)
	if err != nil {
		return nil, err
	}
	for _, p := range requestedPaths {
		if _, err := lexicalPath(hcfg.SandboxRoot, p); err != nil {
			return nil, err
		}
	}

	// A tool call begins with a Stat of the sandbox root, which doubles as a
	// liveness probe. If it fails on a broken connection, drop the session and
	// retry once with a fresh one so callers don't see a transient SSH failure.
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		h, err := s.pool.Session(ctx, hostName)
		if err != nil {
			return nil, err
		}
		err = ensureRoot(h)
		if err == nil {
			return h, nil
		}
		lastErr = err
		if !sshx.IsConnError(err) || attempt == 1 {
			h.DropOnError(err)
			break
		}
		h.Drop()
	}
	return nil, fmt.Errorf("prepare sandbox root: %w", lastErr)
}
