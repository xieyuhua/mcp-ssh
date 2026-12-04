package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type RunCommandIn struct {
	Host    string            `json:"host,omitempty" jsonschema:"target host name; optional when only one host is configured"`
	Command string            `json:"command" jsonschema:"shell command; runs via 'sh -lc' in the host workdir"`
	Timeout int               `json:"timeout_seconds,omitempty" jsonschema:"per-call timeout in seconds; capped by the host command timeout"`
	Env     map[string]string `json:"env,omitempty" jsonschema:"extra environment variables for this call"`
}

type RunCommandOut struct {
	Command   string `json:"command"`
	Workdir   string `json:"workdir"`
	ExitCode  int    `json:"exit_code"`
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	TimedOut  bool   `json:"timed_out,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Duration  string `json:"duration"`
}

func (s *Server) runCommandTool(ctx context.Context, _ *mcp.CallToolRequest, in RunCommandIn) (*mcp.CallToolResult, RunCommandOut, error) {
	var out RunCommandOut
	if strings.TrimSpace(in.Command) == "" {
		return nil, out, fmt.Errorf("command is required")
	}
	h, err := s.session(ctx, in.Host)
	if err != nil {
		return nil, out, err
	}
	if !h.Host().ShellAllowed() {
		return nil, out, fmt.Errorf("shell access is disabled for host %q", h.Host().Name)
	}
	dir, err := workdir(h)
	if err != nil {
		return nil, out, err
	}

	timeout := h.Host().CommandTimeout
	if in.Timeout > 0 {
		req := time.Duration(in.Timeout) * time.Second
		if req < timeout {
			timeout = req
		}
	}

	env := mergeEnv(h.Host().Env, in.Env)

	res, err := runCommand(ctx, h.SSH(), dir, env, in.Command, timeout)
	if err != nil {
		h.DropOnError(err)
		return nil, out, err
	}

	out = RunCommandOut{
		Command:   in.Command,
		Workdir:   dir,
		ExitCode:  res.ExitCode,
		Stdout:    res.Stdout,
		Stderr:    res.Stderr,
		TimedOut:  res.TimedOut,
		Truncated: res.Truncated,
		Duration:  res.Duration.Round(time.Millisecond).String(),
	}
	if out.ExitCode != 0 {
		// Surface non-zero exits as a tool error, while still returning the
		// full structured output so the client can inspect stdout/stderr.
		result := &mcp.CallToolResult{}
		result.SetError(fmt.Errorf("command exited with code %d", out.ExitCode))
		result.Content = []mcp.Content{&mcp.TextContent{Text: renderCommandOutput(&out)}}
		return result, out, nil
	}
	return nil, out, nil
}

func renderCommandOutput(o *RunCommandOut) string {
	var b strings.Builder
	b.WriteString("exit_code=")
	b.WriteString(fmt.Sprint(o.ExitCode))
	b.WriteString(" duration=")
	b.WriteString(o.Duration)
	if o.TimedOut {
		b.WriteString(" timed_out=true")
	}
	if o.Truncated {
		b.WriteString(" output_truncated=true")
	}
	b.WriteString("\n--- stdout ---\n")
	b.WriteString(o.Stdout)
	if o.Stderr != "" {
		b.WriteString("\n--- stderr ---\n")
		b.WriteString(o.Stderr)
	}
	return b.String()
}

func mergeEnv(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v
	}
	return out
}
