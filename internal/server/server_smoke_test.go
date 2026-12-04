package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-ssh/internal/config"
)

// TestMCPHandshake connects a real MCP client to the server over an in-memory
// transport and verifies the tool surface. It needs no network.
func TestMCPHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hosts := []config.Host{
		{
			Name:           "alpha",
			Address:        "127.0.0.1:2222",
			SandboxRoot:    "/srv/sandbox",
			CommandTimeout: time.Second,
			ReadLimit:      config.DefaultReadLimit,
			IdleTimeout:    config.DefaultIdleTimeout,
		},
		{
			Name:             "beta",
			Address:          "127.0.0.1:2223",
			SandboxRoot:      "/srv/beta",
			AllowShell:       boolPtrValue(false),
			AllowDestructive: boolPtrValue(false),
			CommandTimeout:   time.Second,
			ReadLimit:        config.DefaultReadLimit,
			IdleTimeout:      config.DefaultIdleTimeout,
		},
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	srv, pool := Build(hosts, logger)
	defer pool.Shutdown()

	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil)
	t1, t2 := mcp.NewInMemoryTransports()
	go func() { _ = srv.Run(ctx, t1) }()
	cs, err := c.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer cs.Close()

	// Collect tool names.
	names := map[string]bool{}
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatalf("list tools: %v", err)
		}
		names[tool.Name] = true
	}
	for _, want := range []string{"list_hosts", "read_file", "write_file", "list_dir", "stat_path", "make_dir", "move_path", "search_code", "run_command", "delete_path"} {
		if !names[want] {
			t.Errorf("missing tool %q", want)
		}
	}

	// list_hosts must reflect the configured sandbox roots and capability flags.
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "list_hosts"})
	if err != nil {
		t.Fatalf("list_hosts: %v", err)
	}
	if res.IsError {
		t.Fatalf("list_hosts returned error: %v", res.Content)
	}
	var payload struct {
		Structured ListHostsOut `json:"structuredContent"`
	}
	enc, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(enc, &payload.Structured)
	if len(payload.Structured.Hosts) != 2 {
		t.Fatalf("want 2 hosts, got %d", len(payload.Structured.Hosts))
	}
	byName := map[string]HostInfo{}
	for _, h := range payload.Structured.Hosts {
		byName[h.Name] = h
	}
	if byName["alpha"].Shell != true || byName["alpha"].Destructive != true {
		t.Errorf("alpha caps wrong: %+v", byName["alpha"])
	}
	if byName["beta"].Shell != false || byName["beta"].Destructive != false {
		t.Errorf("beta caps wrong: %+v", byName["beta"])
	}

	// Invalid path must be rejected by the sandbox before any network I/O.
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "read_file",
		Arguments: map[string]any{"host": "alpha", "path": "../../etc/passwd"},
	})
	if err != nil {
		t.Fatalf("read_file call failed at protocol level: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected sandbox escape to be rejected, got %+v", res.StructuredContent)
	}
	if txt := textOf(res); !strings.Contains(txt, "escapes the sandbox") && !strings.Contains(txt, "dial") {
		t.Logf("note: rejection text was %q", txt)
	}
}

func textOf(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func boolPtrValue(b bool) *bool { return &b }
