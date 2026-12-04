package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "hosts.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadMinimal(t *testing.T) {
	p := writeConfig(t, `{
	  "version": 1,
	  "hosts": [{
	    "name": "dev",
	    "address": "10.0.0.5",
	    "auth": {"user": "root", "password": "secret"},
	    "sandbox_root": "/srv/work/",
	    "workdir": "app",
	    "command_timeout": "30s"
	  }]
	}`)
	hosts, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 1 {
		t.Fatalf("want 1 host, got %d", len(hosts))
	}
	h := hosts[0]
	if h.Address != "10.0.0.5:22" {
		t.Errorf("address port not defaulted: %q", h.Address)
	}
	if h.SandboxRoot != "/srv/work" {
		t.Errorf("sandbox root not cleaned: %q", h.SandboxRoot)
	}
	if h.Workdir != "app" {
		t.Errorf("workdir: %q", h.Workdir)
	}
	if h.CommandTimeout != 30*time.Second {
		t.Errorf("timeout: %v", h.CommandTimeout)
	}
	if !h.ShellAllowed() || !h.DestructiveAllowed() {
		t.Errorf("defaults should allow shell and destructive")
	}
	if h.ReadLimit != DefaultReadLimit {
		t.Errorf("read limit default: %d", h.ReadLimit)
	}
}

func TestLoadEnvExpansionAndRelativeKey(t *testing.T) {
	t.Setenv("SSH_TEST_PASS", "hunter2")
	p := writeConfig(t, `{
	  "hosts": [{
	    "name": "dev",
	    "address": "host:2222",
	    "auth": {"user": "u", "password": "${SSH_TEST_PASS}", "private_key_path": "keys/id_ed25519"},
	    "sandbox_root": "/tmp/sandbox"
	  }]
	}`)
	hosts, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	h := hosts[0]
	if h.Auth.Password != "hunter2" {
		t.Errorf("env not expanded: %q", h.Auth.Password)
	}
	want := filepath.Join(filepath.Dir(p), "keys", "id_ed25519")
	if h.Auth.PrivateKeyPath != want {
		t.Errorf("relative key path = %q, want %q", h.Auth.PrivateKeyPath, want)
	}
}

func TestKnownHostsRelative(t *testing.T) {
	p := writeConfig(t, `{
	  "hosts": [{
	    "name": "dev",
	    "address": "h",
	    "auth": {"user": "u", "password": "p", "known_hosts_file": "keys/known_hosts"},
	    "sandbox_root": "/tmp/s"
	  }]
	}`)
	hosts, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(p), "keys", "known_hosts")
	if hosts[0].Auth.KnownHostsFile != want {
		t.Errorf("known_hosts = %q, want %q", hosts[0].Auth.KnownHostsFile, want)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := map[string]string{
		"relative sandbox": `{"hosts":[{"name":"a","address":"h","auth":{"user":"u","password":"p"},"sandbox_root":"rel/dir"}]}`,
		"no auth":          `{"hosts":[{"name":"a","address":"h","auth":{"user":"u"},"sandbox_root":"/s"}]}`,
		"no sandbox":       `{"hosts":[{"name":"a","address":"h","auth":{"user":"u","password":"p"}}]}`,
		"duplicate":        `{"hosts":[{"name":"a","address":"h","auth":{"user":"u","password":"p"},"sandbox_root":"/s"},{"name":"a","address":"h","auth":{"user":"u","password":"p"},"sandbox_root":"/t"}]}`,
		"empty":            `{"hosts":[]}`,
		"bad version":      `{"version":9,"hosts":[]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatalf("expected error for %s", name)
			}
		})
	}
}

func TestWorkdirNormalization(t *testing.T) {
	p := writeConfig(t, `{"hosts":[{"name":"a","address":"h","auth":{"user":"u","password":"p"},"sandbox_root":"/s","workdir":"../../etc"}]}`)
	hosts, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	// Workdir is clamped to a relative path; sandboxing happens at resolve time.
	if hosts[0].Workdir != "etc" {
		t.Errorf("workdir normalized to %q", hosts[0].Workdir)
	}
}
