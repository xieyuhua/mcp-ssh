// Package sshx maintains pooled SSH + SFTP connections to remote hosts.
package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"mcp-ssh/internal/config"
)

// keepAliveInterval is how often the pool pings pooled connections so dead
// sessions are detected and dropped before a tool call trips over them.
const keepAliveInterval = 30 * time.Second

// ErrClosed is returned when the pool is shutting down.
var ErrClosed = errors.New("connection pool closed")

// Pool lazily dials and caches one session per host. Each session owns an
// SSH client and one SFTP client. Sessions are closed when idle or on Shutdown.
type Pool struct {
	hosts map[string]config.Host

	mu       sync.Mutex
	sessions map[string]*session
	closed   bool

	stop         chan struct{}
	shutdownOnce sync.Once
}

type session struct {
	host    config.Host
	ssh     *ssh.Client
	sftp    *sftp.Client
	lastUse time.Time
	// connMu serialises multi-step SFTP operations.
	connMu sync.Mutex

	dead      atomic.Bool
	stop      chan struct{}
	closeOnce sync.Once
}

// New creates a pool for the given hosts.
func New(hosts []config.Host) *Pool {
	m := make(map[string]config.Host, len(hosts))
	for _, h := range hosts {
		m[h.Name] = h
	}
	p := &Pool{hosts: m, sessions: make(map[string]*session), stop: make(chan struct{})}
	go p.reap()
	return p
}

// reap closes idle sessions periodically until the pool is shut down.
func (p *Pool) reap() {
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-t.C:
			p.CloseIdle()
		}
	}
}

// Hosts returns the configured hosts in name-sorted order.
func (p *Pool) Hosts() []config.Host {
	out := make([]config.Host, 0, len(p.hosts))
	for _, h := range p.hosts {
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Host returns the config for a named host.
func (p *Pool) Host(name string) (config.Host, bool) {
	h, ok := p.hosts[name]
	return h, ok
}

// Config resolves a host name without dialing. An empty name is accepted
// only when exactly one host is configured.
func (p *Pool) Config(name string) (config.Host, error) {
	return p.resolveHost(name)
}

// Session returns the live session for a host, dialing if needed. A host
// without a configured name falls back to the first host when only one exists.
func (p *Pool) Session(ctx context.Context, name string) (*SessionHandle, error) {
	h, err := p.resolveHost(name)
	if err != nil {
		return nil, err
	}

	var stale *session
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if s := p.sessions[h.Name]; s != nil && !p.idleExpired(s) && s.alive() {
		s.lastUse = time.Now()
		p.mu.Unlock()
		return &SessionHandle{sess: s, pool: p}, nil
	} else if s != nil {
		// Stale or dead: evict now, close after releasing the lock.
		delete(p.sessions, h.Name)
		stale = s
	}
	p.mu.Unlock()
	if stale != nil {
		stale.close()
	}

	s, err := dial(ctx, h)
	if err != nil {
		return nil, err
	}

	var toClose *session
	p.mu.Lock()
	if p.closed {
		s.close()
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if existing := p.sessions[h.Name]; existing != nil && existing.alive() {
		// Another goroutine won the race; keep the newer connection.
		s.close()
		existing.lastUse = time.Now()
		p.mu.Unlock()
		return &SessionHandle{sess: existing, pool: p}, nil
	} else if existing != nil {
		// Another goroutine inserted a session that has since died.
		toClose = existing
	}
	s.lastUse = time.Now()
	p.sessions[h.Name] = s
	p.mu.Unlock()
	if toClose != nil {
		toClose.close()
	}
	return &SessionHandle{sess: s, pool: p}, nil
}

func (p *Pool) resolveHost(name string) (config.Host, error) {
	if name != "" {
		h, ok := p.hosts[name]
		if !ok {
			return config.Host{}, fmt.Errorf("unknown host %q", name)
		}
		return h, nil
	}
	if len(p.hosts) == 1 {
		for _, h := range p.hosts {
			return h, nil
		}
	}
	return config.Host{}, errors.New("host is required when multiple hosts are configured")
}

func (p *Pool) idleExpired(s *session) bool {
	return time.Since(s.lastUse) > s.host.IdleTimeout
}

// CloseIdle closes sessions that have been idle past their timeout.
func (p *Pool) CloseIdle() {
	p.mu.Lock()
	var drop []*session
	for name, s := range p.sessions {
		if p.idleExpired(s) {
			drop = append(drop, s)
			delete(p.sessions, name)
		}
	}
	p.mu.Unlock()
	for _, s := range drop {
		s.close()
	}
}

// Shutdown stops the reaper and closes every pooled session.
func (p *Pool) Shutdown() {
	p.shutdownOnce.Do(func() { close(p.stop) })

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	sessions := make([]*session, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.sessions = make(map[string]*session)
	p.mu.Unlock()

	for _, s := range sessions {
		s.close()
	}
}

// SessionHandle is a borrowed session. It must not be closed by callers; the
// pool owns the lifecycle.
type SessionHandle struct {
	sess *session
	pool *Pool
}

// Host returns the session's host configuration.
func (h *SessionHandle) Host() config.Host { return h.sess.host }

// SSH returns the underlying SSH client for exec requests.
func (h *SessionHandle) SSH() *ssh.Client { return h.sess.ssh }

// SFTP returns the underlying SFTP client.
func (h *SessionHandle) SFTP() *sftp.Client { return h.sess.sftp }

// Lock guards multi-step SFTP operations; callers should hold it while running
// sequences that must not interleave with other tool calls on the same host.
func (h *SessionHandle) Lock()   { h.sess.connMu.Lock() }
func (h *SessionHandle) Unlock() { h.sess.connMu.Unlock() }

// Dead reports whether the connection has been marked unusable (keepalive
// failure, I/O error, or a concurrent drop).
func (h *SessionHandle) Dead() bool { return h.sess.dead.Load() }

// DropOnError drops the session if err indicates a broken connection, so the
// next call reconnects instead of reusing a dead client.
func (h *SessionHandle) DropOnError(err error) {
	if err != nil && IsConnError(err) {
		h.Drop()
	}
}

// IsConnError reports whether err is a transport-level failure rather than a
// logical one (missing file, permission denied, non-zero exit, ...).
func IsConnError(err error) bool {
	if err == nil {
		return false
	}
	var sftpErr *sftp.StatusError
	if errors.As(err, &sftpErr) {
		return false
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	return false
}

// Drop removes the session from the pool and closes it. Use after a
// connection-fatal error so the next call reconnects.
func (h *SessionHandle) Drop() {
	h.pool.mu.Lock()
	if h.pool.sessions[h.sess.host.Name] == h.sess {
		delete(h.pool.sessions, h.sess.host.Name)
	}
	h.pool.mu.Unlock()
	h.sess.close()
}

func (s *session) alive() bool {
	return !s.dead.Load() && s.ssh != nil && s.sftp != nil
}

// keepAlive pings the peer until the session is closed or fails. A failed
// ping marks the session dead so the next Session() call redials instead of
// handing out a broken connection.
func (s *session) keepAlive() {
	t := time.NewTicker(keepAliveInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			if _, _, err := s.ssh.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				s.dead.Store(true)
				return
			}
		}
	}
}

func (s *session) close() {
	s.closeOnce.Do(func() {
		s.dead.Store(true)
		close(s.stop)
		if s.sftp != nil {
			_ = s.sftp.Close()
		}
		if s.ssh != nil {
			_ = s.ssh.Close()
		}
	})
}

func dial(ctx context.Context, h config.Host) (*session, error) {
	cfg, err := sshConfig(h)
	if err != nil {
		return nil, err
	}

	dialer := net.Dialer{Timeout: 15 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", h.Address)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", h.Address, err)
	}

	// Tie handshake to the caller's context.
	c, chans, reqs, err := ssh.NewClientConn(conn, h.Address, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ssh handshake with %s: %w", h.Address, err)
	}
	client := ssh.NewClient(c, chans, reqs)

	// Large transfers go through File.WriteAt/ReadAt, which only parallelise
	// when concurrent writes are enabled and the buffer spans several packets.
	sc, err := sftp.NewClient(client,
		sftp.UseConcurrentWrites(true),
		sftp.UseConcurrentReads(true),
	)
	if err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("start sftp on %s: %w", h.Address, err)
	}
	s := &session{host: h, ssh: client, sftp: sc, stop: make(chan struct{})}
	go s.keepAlive()
	return s, nil
}

func sshConfig(h config.Host) (*ssh.ClientConfig, error) {
	var auths []ssh.AuthMethod

	if h.Auth.PrivateKeyPEM != "" || h.Auth.PrivateKeyPath != "" {
		var pem []byte
		if h.Auth.PrivateKeyPEM != "" {
			pem = []byte(h.Auth.PrivateKeyPEM)
		} else {
			b, err := os.ReadFile(h.Auth.PrivateKeyPath)
			if err != nil {
				return nil, fmt.Errorf("read private key: %w", err)
			}
			pem = b
		}
		var signer ssh.Signer
		var err error
		if h.Auth.KeyPassphrase != "" {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(pem, []byte(h.Auth.KeyPassphrase))
		} else {
			signer, err = ssh.ParsePrivateKey(pem)
		}
		if err != nil {
			return nil, fmt.Errorf("parse private key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}
	if h.Auth.Password != "" {
		auths = append(auths, ssh.Password(h.Auth.Password))
	}
	if len(auths) == 0 {
		return nil, errors.New("no usable auth method configured")
	}

	hostKey, err := hostKeyCallback(h)
	if err != nil {
		return nil, err
	}

	return &ssh.ClientConfig{
		User:            h.Auth.User,
		Auth:            auths,
		HostKeyCallback: hostKey,
		Timeout:         20 * time.Second,
	}, nil
}

func hostKeyCallback(h config.Host) (ssh.HostKeyCallback, error) {
	if h.Auth.InsecureSkipHostKey {
		return ssh.InsecureIgnoreHostKey(), nil //nolint:gosec // explicit opt-in
	}
	path := h.Auth.KnownHostsFile
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("locate known_hosts: %w", err)
		}
		path = home + "/.ssh/known_hosts"
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("load known_hosts %s (set auth.insecure_skip_host_key to bypass for a sandbox): %w", path, err)
	}
	return cb, nil
}
