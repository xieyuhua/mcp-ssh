package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-ssh/internal/config"
)

// TestEndToEnd exercises the full stack against an in-process SSH/SFTP server:
// file writes/reads, directory listing, search, sandbox escape refusal and the
// exec channel (via search_code which shells out to grep).
func TestEndToEnd(t *testing.T) {
	sandbox := filepath.ToSlash(t.TempDir())
	var lastCommand string
	fake := newFakeSSH(t, func(cmd string) (string, string, int) {
		lastCommand = cmd
		// Emulate grep output for search_code.
		if strings.Contains(cmd, "grep") {
			return sandbox + "/pkg/main.go:7:needle line\n", "", 0
		}
		return "hello\n", "", 0
	})

	host := config.Host{
		Name:        "dev",
		Address:     fake.Addr,
		SandboxRoot: sandbox,
		Auth: config.Auth{
			User:           "test",
			Password:       "test",
			KnownHostsFile: fake.knownHostsFile(t),
		},
		CommandTimeout: 5 * time.Second,
		ReadLimit:      config.DefaultReadLimit,
		IdleTimeout:    time.Minute,
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	srv, pool := Build([]config.Host{host}, logger)
	defer pool.Shutdown()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := mcp.NewClient(&mcp.Implementation{Name: "it", Version: "0"}, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, t1) }()
	cs, err := c.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: protocol error: %v", name, err)
		}
		return res
	}
	mustOK := func(name string, args map[string]any) map[string]any {
		t.Helper()
		res := call(name, args)
		if res.IsError {
			t.Fatalf("%s failed: %s", name, textOf(res))
		}
		m := map[string]any{}
		b, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(b, &m)
		return m
	}

	// Ensure sandbox exists, then write a nested file.
	mustOK("make_dir", map[string]any{"path": "pkg"})
	mustOK("write_file", map[string]any{
		"path":        "pkg/main.go",
		"content":     "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n// needle line\n",
		"create_dirs": true,
	})

	// Read it back.
	got := mustOK("read_file", map[string]any{"path": "pkg/main.go"})
	if !strings.Contains(got["content"].(string), "needle line") {
		t.Fatalf("read content missing: %v", got["content"])
	}

	// Verify on the real filesystem that the write landed inside the sandbox.
	onDisk, err := os.ReadFile(filepath.Join(sandbox, "pkg", "main.go"))
	if err != nil {
		t.Fatalf("file not on disk: %v", err)
	}
	if !strings.Contains(string(onDisk), "needle line") {
		t.Fatal("disk content mismatch")
	}

	// List the directory.
	list := mustOK("list_dir", map[string]any{"path": "pkg"})
	entries, _ := list["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry, got %d", len(entries))
	}

	// Stat it.
	st := mustOK("stat_path", map[string]any{"path": "pkg/main.go"})
	if st["type"] != "file" {
		t.Fatalf("stat type = %v", st["type"])
	}

	// Search uses the exec channel, which our fake records.
	search := mustOK("search_code", map[string]any{"pattern": "needle", "glob": "*.go"})
	matches, _ := search["matches"].([]any)
	if len(matches) != 1 {
		t.Fatalf("want 1 match, got %d", len(matches))
	}
	if !strings.Contains(lastCommand, "grep") || !strings.Contains(lastCommand, "--include") {
		t.Fatalf("grep command not built as expected: %s", lastCommand)
	}

	// Move and delete.
	mustOK("move_path", map[string]any{"source": "pkg/main.go", "dest": "pkg/renamed.go"})
	if _, err := os.Stat(filepath.Join(sandbox, "pkg", "renamed.go")); err != nil {
		t.Fatalf("rename did not happen: %v", err)
	}

	// Sandbox escape must be refused (and must not dial or touch the FS).
	for _, bad := range []string{"../../etc/passwd", "/etc/passwd", "pkg/../../x"} {
		res := call("read_file", map[string]any{"path": bad})
		if !res.IsError {
			t.Errorf("path %q should be rejected", bad)
		}
	}

	// Deleting the sandbox root must be refused.
	res := call("delete_path", map[string]any{"path": ".", "recursive": true})
	if !res.IsError {
		t.Error("deleting sandbox root should be refused")
	}

	// Symlink handling. Relative links store a path we can resolve portably;
	// absolute-link tests run only on POSIX (on Windows the in-process server
	// reports native C:\ targets, which don't model POSIX remotes).
	{
		// stat reports the link itself, and delete removes the link (not its
		// target). Use a relative link so this is platform-independent.
		target := filepath.Join(sandbox, "target.txt")
		if err := os.WriteFile(target, []byte("keep me"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(sandbox, "link.txt")
		if err := os.Symlink("target.txt", link); err == nil {
			lst := mustOK("stat_path", map[string]any{"path": "link.txt"})
			if lst["type"] != "symlink" || lst["target"] == nil {
				t.Fatalf("stat should report symlink + target, got %+v", lst)
			}
			mustOK("delete_path", map[string]any{"path": "link.txt"})
			if _, err := os.Lstat(link); !os.IsNotExist(err) {
				t.Fatal("symlink should be removed")
			}
			if b, err := os.ReadFile(target); err != nil || string(b) != "keep me" {
				t.Fatalf("target must survive deleting the link: %v %q", err, b)
			}
		}

		// A relative link to a target inside the sandbox resolves fine.
		innerTarget := filepath.Join(sandbox, "inner.txt")
		if err := os.WriteFile(innerTarget, []byte("inner data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("inner.txt", filepath.Join(sandbox, "inner-link.txt")); err == nil {
			if got := mustOK("read_file", map[string]any{"path": "inner-link.txt"}); got["content"] != "inner data" {
				t.Fatalf("inner symlink read = %v", got["content"])
			}
		}
	}

	// Escaping links (absolute target outside the sandbox) are POSIX-only.
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "secret.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(sandbox, "escape.txt")); err == nil {
			if res := call("read_file", map[string]any{"path": "escape.txt"}); !res.IsError {
				t.Error("reading a symlink that escapes the sandbox should be refused")
			}
		}
	}

	// Clean up a directory recursively.
	mustOK("delete_path", map[string]any{"path": "pkg", "recursive": true})
	if _, err := os.Stat(filepath.Join(sandbox, "pkg")); !os.IsNotExist(err) {
		t.Fatalf("pkg should be gone, err=%v", err)
	}

	// Concurrent writes to distinct files must all land without corruption,
	// exercising the shared pooled connection from multiple goroutines.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			name := fmt.Sprintf("concurrent/f%d.txt", n)
			res, err := cs.CallTool(ctx, &mcp.CallToolParams{
				Name:      "write_file",
				Arguments: map[string]any{"path": name, "content": fmt.Sprintf("id=%d", n), "create_dirs": true},
			})
			if err != nil {
				t.Errorf("concurrent write %d: %v", n, err)
				return
			}
			if res.IsError {
				t.Errorf("concurrent write %d failed: %s", n, textOf(res))
			}
		}(i)
	}
	wg.Wait()
	for i := 0; i < 8; i++ {
		p := filepath.Join(sandbox, "concurrent", fmt.Sprintf("f%d.txt", i))
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("missing concurrent file: %v", err)
		}
		if string(b) != fmt.Sprintf("id=%d", i) {
			t.Fatalf("file %d corrupted: %q", i, b)
		}
	}
}
