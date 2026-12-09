package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

// runResult is the observable outcome of a remote command.
type runResult struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Truncated bool
	TimedOut  bool
	Duration  time.Duration
}

// Shell runner bounds. Output is capped to protect the model's context, and
// commands that exceed the timeout are killed.
const (
	maxStreamBytes = 256 * 1024 // per stream
	defaultTimeout = 120 * time.Second
)

// runCommand runs a command with `sh -lc` in dir. The environment is built
// from the host's Env plus caller overrides, so secrets never have to be
// interpolated into the command string by the caller.
func runCommand(ctx context.Context, client *ssh.Client, dir string, env map[string]string, command string, timeout time.Duration) (*runResult, error) {
	return runCommandCapped(ctx, client, dir, env, command, timeout, maxStreamBytes)
}

// runCommandCapped is runCommand with an explicit stdout cap, used when the
// caller legitimately expects a large payload (e.g. compressed file reads).
func runCommandCapped(ctx context.Context, client *ssh.Client, dir string, env map[string]string, command string, timeout time.Duration, stdoutLimit int) (*runResult, error) {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	sess, err := client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("new ssh session: %w", err)
	}
	defer sess.Close()

	stdout := newCapBuffer(stdoutLimit)
	stderr := newCapBuffer(maxStreamBytes)
	sess.Stdout = stdout
	sess.Stderr = stderr

	var envParts []string
	for k, v := range env {
		envParts = append(envParts, "export "+shellQuote(k)+"="+shellQuote(v))
	}
	script := command
	if len(envParts) > 0 {
		script = strings.Join(envParts, "\n") + "\n" + command
	}
	if dir != "" {
		script = "cd " + shellQuote(dir) + " && {\n" + script + "\n}"
	}

	start := time.Now()
	if err := sess.Start("sh -lc " + shellQuote(script)); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}

	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	var waitErr error
	select {
	case waitErr = <-done:
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
		// Wait briefly for the session to unwind after the kill.
		select {
		case waitErr = <-done:
		case <-time.After(3 * time.Second):
			waitErr = ctx.Err()
		}
	}

	res := &runResult{
		Stdout:    stdout.String(),
		Stderr:    stderr.String(),
		Truncated: stdout.Truncated() || stderr.Truncated(),
		Duration:  time.Since(start),
	}

	if ctx.Err() != nil {
		res.TimedOut = true
		res.ExitCode = -1
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Stderr += fmt.Sprintf("\ncommand exceeded timeout %s", timeout)
		} else {
			res.Stderr += fmt.Sprintf("\ncommand cancelled: %v", ctx.Err())
		}
		return res, nil
	}

	if waitErr != nil {
		var exitErr *ssh.ExitError
		if errors.As(waitErr, &exitErr) {
			res.ExitCode = exitErr.ExitStatus()
		} else if errors.Is(waitErr, io.EOF) {
			res.ExitCode = 0
		} else {
			return nil, fmt.Errorf("wait command: %w", waitErr)
		}
	}
	return res, nil
}

// shellQuote produces a single-quoted POSIX shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// capBuffer is an io.Writer that keeps at most limit bytes and records
// whether truncation happened.
type capBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newCapBuffer(limit int) *capBuffer { return &capBuffer{limit: limit} }

func (b *capBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *capBuffer) String() string  { return b.buf.String() }
func (b *capBuffer) Truncated() bool { return b.truncated }
