// Command mcp-ssh is an MCP server that exposes one or more remote hosts to
// an AI coding client through SSH + SFTP, confined to per-host sandbox
// directories.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"mcp-ssh/internal/config"
	"mcp-ssh/internal/server"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "mcp-ssh:", err)
		os.Exit(1)
	}
}

type options struct {
	configPath   string
	httpAddr     string
	token        string
	corsOrigin   string
	insecureHTTP bool
	exportDir    string
	verbose      bool

	hostName         string
	hostAddress      string
	hostUser         string
	hostPassword     string
	hostKeyPath      string
	hostKeyPEM       string
	hostKeyPass      string
	hostSandbox      string
	hostWorkdir      string
	hostInsecureHost bool
}

func run() error {
	var o options
	fs := flag.NewFlagSet("mcp-ssh", flag.ContinueOnError)
	fs.StringVar(&o.configPath, "config", "", "path to hosts config JSON (default: hosts.local.json or hosts.json next to the executable)")
	fs.StringVar(&o.httpAddr, "http", "", "serve Streamable HTTP on this address (e.g. :8090); default is stdio")
	fs.StringVar(&o.token, "token", "", "bearer token required by the HTTP transport")
	fs.StringVar(&o.corsOrigin, "cors-origin", "*", "allowed CORS origin for the HTTP transport")
	fs.BoolVar(&o.insecureHTTP, "insecure-http", false, "allow serving HTTP without a token on a non-loopback address")
	fs.StringVar(&o.exportDir, "export-dir", "", "local directory for export_diff patch files (default: exports next to the executable)")
	fs.BoolVar(&o.verbose, "v", false, "verbose logging")

	fs.StringVar(&o.hostName, "host-name", "default", "name for the command-line host")
	fs.StringVar(&o.hostAddress, "host-address", "", "host:port for the command-line host")
	fs.StringVar(&o.hostUser, "host-user", "", "SSH user for the command-line host")
	fs.StringVar(&o.hostPassword, "host-password", "", "SSH password for the command-line host")
	fs.StringVar(&o.hostKeyPath, "host-key", "", "private key file for the command-line host")
	fs.StringVar(&o.hostKeyPEM, "host-key-pem", "", "inline private key PEM for the command-line host")
	fs.StringVar(&o.hostKeyPass, "host-key-passphrase", "", "passphrase for the command-line private key")
	fs.StringVar(&o.hostSandbox, "host-sandbox", "", "absolute sandbox root for the command-line host")
	fs.StringVar(&o.hostWorkdir, "host-workdir", "", "workdir (relative to sandbox) for the command-line host")
	fs.BoolVar(&o.hostInsecureHost, "host-insecure-hostkey", false, "skip known_hosts verification for the command-line host")

	if err := fs.Parse(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	level := slog.LevelInfo
	if o.verbose {
		level = slog.LevelDebug
	}
	// stdio transport owns stdout, so all logs go to stderr.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(logger)

	if o.configPath == "" {
		o.configPath = defaultConfigPath(logger)
	}

	hosts, err := loadHosts(o)
	if err != nil {
		return err
	}

	if o.exportDir == "" {
		o.exportDir = defaultExportDir()
	}
	mcpServer, pool := server.BuildWithOptions(hosts, logger, server.Options{ExportDir: o.exportDir})
	defer pool.Shutdown()
	logger.Info("diff export dir", "path", o.exportDir)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if o.httpAddr == "" {
		logger.Info("serving MCP over stdio", "hosts", hostNames(hosts))
		if err := mcpServer.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("stdio server: %w", err)
		}
		return nil
	}
	return serveHTTP(ctx, logger, mcpServer, hosts, o)
}

// defaultConfigPath looks for a config next to the executable. AI tools start
// MCP servers with an arbitrary working directory, so relative lookups there
// are unreliable; the binary's own directory is the one stable anchor.
func defaultConfigPath(logger *slog.Logger) string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Dir(exe)
	for _, name := range []string{"hosts.local.json", "hosts.json"} {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			logger.Info("using config next to executable", "path", p)
			return p
		}
	}
	return ""
}

// resolveConfigPath makes a relative -config path relative to the executable,
// falling back to the process working directory only if that fails.
func resolveConfigPath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(exe), p)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return p
}

// defaultExportDir places exported patches in a predictable local folder next
// to the executable, so the path is easy to open in an editor.
func defaultExportDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "diff-exports")
}

func loadHosts(o options) ([]config.Host, error) {
	var hosts []config.Host
	if o.configPath != "" {
		h, err := config.Load(resolveConfigPath(o.configPath))
		if err != nil {
			return nil, err
		}
		hosts = h
	}

	if o.hostAddress != "" {
		override, err := buildCLIHost(o)
		if err != nil {
			return nil, err
		}
		replaced := false
		for i := range hosts {
			if hosts[i].Name == override.Name {
				hosts[i] = override
				replaced = true
				break
			}
		}
		if !replaced {
			hosts = append(hosts, override)
		}
	}

	if len(hosts) == 0 {
		return nil, errors.New("no hosts configured: pass -config and/or -host-address (see -h)")
	}
	return hosts, nil
}

func buildCLIHost(o options) (config.Host, error) {
	if o.hostUser == "" {
		return config.Host{}, errors.New("-host-user is required with -host-address")
	}
	if o.hostSandbox == "" {
		return config.Host{}, errors.New("-host-sandbox is required with -host-address")
	}
	if !strings.HasPrefix(o.hostSandbox, "/") {
		return config.Host{}, errors.New("-host-sandbox must be an absolute remote path")
	}
	addr := o.hostAddress
	if !strings.Contains(addr, ":") {
		addr += ":22"
	}
	// Trim trailing slashes but keep a bare root "/" intact.
	root := strings.TrimRight(o.hostSandbox, "/")
	if root == "" {
		root = "/"
	}
	return config.Host{
		Name:    o.hostName,
		Address: addr,
		Auth: config.Auth{
			User:                o.hostUser,
			Password:            o.hostPassword,
			PrivateKeyPath:      o.hostKeyPath,
			PrivateKeyPEM:       o.hostKeyPEM,
			KeyPassphrase:       o.hostKeyPass,
			InsecureSkipHostKey: o.hostInsecureHost,
		},
		SandboxRoot:    root,
		Workdir:        o.hostWorkdir,
		CommandTimeout: config.DefaultCommandTimeout,
		ReadLimit:      config.DefaultReadLimit,
		IdleTimeout:    config.DefaultIdleTimeout,
	}, nil
}

func serveHTTP(ctx context.Context, logger *slog.Logger, mcpServer *mcp.Server, hosts []config.Host, o options) error {
	if o.token == "" {
		if !isLoopback(o.httpAddr) && !o.insecureHTTP {
			return fmt.Errorf("refusing to expose HTTP on %s without -token; pass -token or -insecure-http", o.httpAddr)
		}
		logger.Warn("HTTP transport has no auth token; only safe for local use")
	}

	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return mcpServer
	}, &mcp.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		Logger:       logger,
	})

	// Some MCP clients send a narrow Accept header (e.g. only
	// application/json). The SDK requires both media types on POST, so we
	// normalise it here to stay compatible with those clients.
	mcpHandler := acceptCompat(handler)

	mux := http.NewServeMux()
	mux.Handle("/mcp", authMiddleware(o.token, o.corsOrigin, mcpHandler))
	mux.Handle("/mcp/", authMiddleware(o.token, o.corsOrigin, mcpHandler))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// Everything else is 404. In particular, OAuth discovery probes such as
	// /.well-known/oauth-protected-resource must NOT be answered with a 401:
	// clients like Claude Code would then treat the plain-text body as an
	// OAuth error response and fail with a JSON parse error instead of
	// surfacing the real 401.
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found"}`))
	})

	srv := &http.Server{
		Addr:              o.httpAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("serving MCP over HTTP", "addr", o.httpAddr, "path", "/mcp", "auth", o.token != "", "hosts", hostNames(hosts))
		errCh <- srv.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func authMiddleware(token, corsOrigin string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if corsOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", corsOrigin)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version, Last-Event-ID")
			w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if token != "" {
			h := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if !strings.HasPrefix(h, prefix) ||
				subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(h, prefix)), []byte(token)) != 1 {
				// A bare `Bearer` challenge makes MCP clients attempt OAuth
				// discovery. Returning an RFC 6750 error code tells them to
				// surface the 401 (bad credentials) rather than parse the
				// body as an OAuth authorization-server response.
				w.Header().Set("WWW-Authenticate", `Bearer realm="mcp-ssh", error="invalid_token"`)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":"invalid_token","error_description":"missing or invalid bearer token"}`))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// acceptCompat ensures POST requests carry an Accept header that includes both
// media types the SDK requires, while leaving the client's other headers
// (notably the negotiated Content-Type) untouched. This keeps us compatible
// with MCP clients that advertise only a subset — a common source of
// "Accept must contain both 'application/json' and 'text/event-stream'".
func acceptCompat(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			accept := r.Header.Get("Accept")
			if !strings.Contains(accept, "application/json") ||
				!strings.Contains(accept, "text/event-stream") {
				r.Header.Set("Accept", "application/json, text/event-stream")
			}
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	// An empty host (e.g. ":8090") binds all interfaces, not loopback.
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func hostNames(hosts []config.Host) []string {
	names := make([]string, len(hosts))
	for i, h := range hosts {
		names[i] = h.Name
	}
	return names
}
