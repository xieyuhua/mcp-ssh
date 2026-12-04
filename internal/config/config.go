// Package config loads remote host definitions for the MCP SSH server.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Auth selects how SSH logs in. If Password is set it takes precedence;
// otherwise the key pair is used. A key with an empty path is rejected
// unless Password is set.
type Auth struct {
	User           string `json:"user"`
	Password       string `json:"password,omitempty"`
	PrivateKeyPath string `json:"private_key_path,omitempty"`
	PrivateKeyPEM  string `json:"private_key_pem,omitempty"`
	KeyPassphrase  string `json:"key_passphrase,omitempty"`
	KnownHostsFile string `json:"known_hosts_file,omitempty"`
	// InsecureSkipHostKey disables verification of the host key. It is only
	// meant for throwaway sandboxes that are not reachable by others.
	InsecureSkipHostKey bool `json:"insecure_skip_host_key,omitempty"`
}

// Host is one remote machine reachable through this MCP server.
type Host struct {
	Name    string `json:"name"`
	Address string `json:"address"` // host:port; port 22 is assumed when omitted
	Auth    Auth   `json:"auth"`

	// SandboxRoot is the absolute remote directory that all tool paths are
	// confined to. It is created on first use.
	SandboxRoot string `json:"sandbox_root"`

	// Workdir is the directory run_command starts in, relative to
	// SandboxRoot (or absolute and inside SandboxRoot). Defaults to ".".
	Workdir string `json:"workdir,omitempty"`

	// Env is injected into every run_command invocation.
	Env map[string]string `json:"env,omitempty"`

	// AllowShell controls whether the shell tools are exposed at all.
	// Defaults to true.
	AllowShell *bool `json:"allow_shell,omitempty"`

	// AllowDestructive enables the delete_path tool. Defaults to true.
	AllowDestructive *bool `json:"allow_destructive,omitempty"`

	// CommandTimeout bounds a single run_command call. Defaults to 120s.
	CommandTimeout time.Duration `json:"-"`

	// ReadLimit bounds how many bytes a single read_file call may return.
	// Defaults to 1 MiB.
	ReadLimit int `json:"-"`

	// IdleTimeout closes pooled connections that have been unused this long.
	// Defaults to 5 minutes.
	IdleTimeout time.Duration `json:"-"`
}

// File mirrors Host for JSON loading while keeping duration strings.
type File struct {
	Version int        `json:"version"`
	Hosts   []HostJSON `json:"hosts"`
}

// HostJSON is Host with human friendly duration strings.
type HostJSON struct {
	Name             string            `json:"name"`
	Address          string            `json:"address"`
	Auth             Auth              `json:"auth"`
	SandboxRoot      string            `json:"sandbox_root"`
	Workdir          string            `json:"workdir,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	AllowShell       *bool             `json:"allow_shell,omitempty"`
	AllowDestructive *bool             `json:"allow_destructive,omitempty"`
	CommandTimeout   string            `json:"command_timeout,omitempty"`
	ReadLimit        int               `json:"read_limit_bytes,omitempty"`
	IdleTimeout      string            `json:"idle_timeout,omitempty"`
}

const (
	DefaultCommandTimeout = 120 * time.Second
	DefaultReadLimit      = 1 << 20
	DefaultIdleTimeout    = 5 * time.Minute
)

// Load reads and validates a config file. Environment variables are expanded
// so secrets can live outside the file.
func Load(path string) ([]Host, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	data = []byte(os.ExpandEnv(string(data)))

	var file File
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	if file.Version != 0 && file.Version != 1 {
		return nil, fmt.Errorf("unsupported config version %d", file.Version)
	}

	seen := make(map[string]bool, len(file.Hosts))
	hosts := make([]Host, 0, len(file.Hosts))
	for i, hj := range file.Hosts {
		h, err := hj.toHost(filepath.Dir(path))
		if err != nil {
			return nil, fmt.Errorf("hosts[%d] %q: %w", i, hj.Name, err)
		}
		if seen[h.Name] {
			return nil, fmt.Errorf("duplicate host name %q", h.Name)
		}
		seen[h.Name] = true
		hosts = append(hosts, *h)
	}
	if len(hosts) == 0 {
		return nil, errors.New("config contains no hosts")
	}
	return hosts, nil
}

func (h HostJSON) toHost(baseDir string) (*Host, error) {
	out := &Host{
		Name:             strings.TrimSpace(h.Name),
		Address:          strings.TrimSpace(h.Address),
		Auth:             h.Auth,
		Workdir:          strings.TrimSpace(h.Workdir),
		Env:              h.Env,
		AllowShell:       h.AllowShell,
		AllowDestructive: h.AllowDestructive,
		CommandTimeout:   DefaultCommandTimeout,
		ReadLimit:        DefaultReadLimit,
		IdleTimeout:      DefaultIdleTimeout,
	}

	if out.Name == "" {
		return nil, errors.New("name is required")
	}
	if out.Address == "" {
		return nil, errors.New("address is required")
	}
	if !strings.Contains(out.Address, ":") {
		out.Address += ":22"
	}
	if out.Auth.User == "" {
		return nil, errors.New("auth.user is required")
	}
	if out.Auth.PrivateKeyPath != "" && !filepath.IsAbs(out.Auth.PrivateKeyPath) {
		out.Auth.PrivateKeyPath = filepath.Join(baseDir, out.Auth.PrivateKeyPath)
	}
	if out.Auth.KnownHostsFile != "" && !filepath.IsAbs(out.Auth.KnownHostsFile) {
		out.Auth.KnownHostsFile = filepath.Join(baseDir, out.Auth.KnownHostsFile)
	}
	if out.Auth.Password == "" && out.Auth.PrivateKeyPath == "" && out.Auth.PrivateKeyPEM == "" {
		return nil, errors.New("auth requires either password, private_key_path or private_key_pem")
	}

	root := filepath.ToSlash(strings.TrimSpace(h.SandboxRoot))
	if root == "" {
		return nil, errors.New("sandbox_root is required")
	}
	if !strings.HasPrefix(root, "/") {
		return nil, fmt.Errorf("sandbox_root must be an absolute remote path, got %q", root)
	}
	out.SandboxRoot = filepath.ToSlash(filepath.Clean(root))

	// Workdir stays relative; the sandbox joins and verifies it later.
	if out.Workdir != "" {
		out.Workdir = filepath.ToSlash(filepath.Clean("/" + out.Workdir))[1:]
		if out.Workdir == "" {
			out.Workdir = "."
		}
	}

	if h.CommandTimeout != "" {
		d, err := time.ParseDuration(h.CommandTimeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid command_timeout %q", h.CommandTimeout)
		}
		out.CommandTimeout = d
	}
	if h.IdleTimeout != "" {
		d, err := time.ParseDuration(h.IdleTimeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("invalid idle_timeout %q", h.IdleTimeout)
		}
		out.IdleTimeout = d
	}
	if h.ReadLimit < 0 {
		return nil, errors.New("read_limit_bytes must not be negative")
	}
	if h.ReadLimit > 0 {
		out.ReadLimit = h.ReadLimit
	}
	return out, nil
}

// ShellAllowed reports whether shell tools are exposed for this host.
func (h Host) ShellAllowed() bool {
	return h.AllowShell == nil || *h.AllowShell
}

// DestructiveAllowed reports whether delete_path is exposed for this host.
func (h Host) DestructiveAllowed() bool {
	return h.AllowDestructive == nil || *h.AllowDestructive
}
