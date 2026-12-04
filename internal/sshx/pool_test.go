package sshx

import (
	"errors"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/pkg/sftp"

	"mcp-ssh/internal/config"
)

func TestIsConnError(t *testing.T) {
	connErrs := []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		net.ErrClosed,
		sftp.ErrSSHFxConnectionLost,
		fmt.Errorf("wrapped: %w", sftp.ErrSSHFxConnectionLost),
	}
	for _, err := range connErrs {
		if !IsConnError(err) {
			t.Errorf("expected connection error for %v", err)
		}
	}

	logicalErrs := []error{
		nil,
		errors.New("file does not exist"),
		&sftp.StatusError{Code: 2}, // No such file: a logical error, not transport
	}
	for _, err := range logicalErrs {
		if IsConnError(err) {
			t.Errorf("did not expect connection error for %v", err)
		}
	}
}

func TestHostsSorted(t *testing.T) {
	p := New([]config.Host{
		{Name: "zeta"}, {Name: "alpha"}, {Name: "mike"},
	})
	hosts := p.Hosts()
	for i := 1; i < len(hosts); i++ {
		if hosts[i-1].Name > hosts[i].Name {
			t.Fatalf("hosts not sorted: %v", hosts)
		}
	}
}

func TestResolveHostSingle(t *testing.T) {
	p := New([]config.Host{{Name: "only"}})
	if h, err := p.Config(""); err != nil || h.Name != "only" {
		t.Fatalf("single host fallback failed: %v %v", h, err)
	}

	p2 := New([]config.Host{{Name: "a"}, {Name: "b"}})
	if _, err := p2.Config(""); err == nil {
		t.Fatal("expected error when multiple hosts and no name")
	}
	if _, err := p2.Config("missing"); err == nil {
		t.Fatal("expected error for unknown host")
	}
}
