package server

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// fakeSSH is an in-process SSH/SFTP server for integration tests. Exec
// requests are delegated to execFunc so tests can assert on the command the
// client built and return deterministic output without needing a shell.
type fakeSSH struct {
	Addr        string
	HostKeyLine string // authorized_keys line including the "[host]:port" prefix
	execFunc    func(command string) (stdout, stderr string, code int)

	listener net.Listener
	config   *ssh.ServerConfig
	key      ssh.Signer
}

func newFakeSSH(t *testing.T, execFunc func(string) (string, string, int)) *fakeSSH {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	pub := signer.PublicKey()
	authLine := fmt.Sprintf("[127.0.0.1]:%s %s", port, string(ssh.MarshalAuthorizedKey(pub)))

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "test" && string(pass) == "test" {
				return nil, nil
			}
			return nil, fmt.Errorf("denied")
		},
	}
	cfg.AddHostKey(signer)

	f := &fakeSSH{Addr: ln.Addr().String(), HostKeyLine: authLine, execFunc: execFunc, listener: ln, config: cfg, key: signer}
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

// knownHostsFile writes the host key line to a temp known_hosts file.
func (f *fakeSSH) knownHostsFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(p, []byte(f.HostKeyLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func (f *fakeSSH) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handleConn(conn)
	}
}

func (f *fakeSSH) handleConn(conn net.Conn) {
	defer conn.Close()
	sconn, chans, reqs, err := ssh.NewServerConn(conn, f.config)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)

	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only session channels")
			continue
		}
		go f.handleChannel(nc)
	}
}

func (f *fakeSSH) handleChannel(nc ssh.NewChannel) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	for req := range reqs {
		switch req.Type {
		case "subsystem":
			var p struct{ Subsystem string }
			_ = ssh.Unmarshal(req.Payload, &p)
			if p.Subsystem != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			srv, err := sftp.NewServer(ch)
			if err != nil {
				_ = ch.Close()
				return
			}
			_ = srv.Serve()
			_ = ch.Close()
			return
		case "exec":
			var p struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &p)
			_ = req.Reply(true, nil)
			go f.exec(ch, p.Command)
			// keep draining subsequent requests; the channel closes itself
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func (f *fakeSSH) exec(ch ssh.Channel, command string) {
	stdout, stderr, code := "ok", "", 0
	if f.execFunc != nil {
		stdout, stderr, code = f.execFunc(command)
	}
	if stdout != "" {
		_, _ = ch.Write([]byte(stdout))
	}
	if stderr != "" {
		_, _ = ch.Stderr().Write([]byte(stderr))
	}
	status := struct{ Status uint32 }{Status: uint32(code)}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&status))
	_ = ch.CloseWrite()
	_ = ch.Close()
}
