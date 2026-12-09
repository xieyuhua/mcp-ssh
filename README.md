# mcp-ssh

A Go [MCP](https://modelcontextprotocol.io) server that lets an AI coding tool
(Claude Code, Cursor, Cline, etc.) read/write files and run commands on remote
machines over SSH + SFTP, confined to a per-host **sandbox directory**.

> **中文教程见 [TUTORIAL.md](TUTORIAL.md)。**

- Works over **stdio** (default, for local AI tools) and **Streamable HTTP**
  (with bearer-token auth, for remote/shared use).
- **Multiple hosts** from one JSON config, or a single host via CLI flags.
- Every path is validated against the host's `sandbox_root`; obvious escapes are
  rejected before dialing, and symlinked escapes are caught by resolving each
  link client-side, so the check works regardless of the server's realpath.
- Auth by private key (with optional passphrase) and/or password, verified
  against `known_hosts` (with an explicit opt-out for throwaway sandboxes).

## Tools

| Tool | Read-only | Purpose |
|------|-----------|---------|
| `list_hosts` | yes | List hosts, sandbox roots, workdirs and capability flags |
| `read_file` | yes | Read a text file (offset/limit, capped per host); auto-gzips large compressible files over the SSH channel |
| `write_file` | no (additive) | Atomic write via temp file + rename |
| `list_dir` | yes | Directory listing with type/size/mtime/symlink target |
| `stat_path` | yes | Type, size, mode, mtime, symlink target |
| `make_dir` | no (additive) | Create a directory and parents |
| `move_path` | yes | Rename/move; refuses silent overwrite |
| `search_code` | yes | `grep -rnH` (extended regex by default) |
| `git_status` | yes | Branch, changed files and recent commits in the sandbox repo |
| `git_diff` | yes | Uncommitted diff (optionally one path / staged) |
| `export_diff` | yes | Write the diff to a local `.patch` file for review in a local editor |
| `run_command` | yes | `sh -lc` in the workdir; returns exit code/stdout/stderr |
| `delete_path` | yes | Delete a file/dir (`recursive=true`), never the root |

`run_command` and `delete_path` can be disabled per host with `allow_shell`
and `allow_destructive`. When every host disables them the tools are not
exposed at all.

## Build

Requires Go 1.24+ (developed against 1.26).

```bash
go build -o mcp-ssh .
```

### One-shot multi-platform build

```bash
# bash / macOS / Linux
VERSION=0.1.0 ./scripts/build.sh
./scripts/build.sh linux        # only linux/amd64 + linux/arm64
```

```powershell
# Windows PowerShell
$env:VERSION="0.1.0"; .\scripts\build.ps1
.\scripts\build.ps1 -Filter darwin
```

Artifacts land in `dist/` as `mcp-ssh_<version>_<os>_<arch>[.exe]` plus a
`SHA256SUMS` file. All builds are static (`CGO_ENABLED=0`).

## Configure

Copy `hosts.example.json` and adjust. Relative `private_key_path` and
`known_hosts_file` are resolved against the config file's directory.
`${VAR}` is expanded from the environment, so secrets can stay out of the file.

```json
{
  "version": 1,
  "hosts": [{
    "name": "dev",
    "address": "10.0.0.10:22",
    "auth": { "user": "deploy", "private_key_path": "keys/id_ed25519" },
    "sandbox_root": "/home/deploy/sandboxes/app",
    "workdir": ".",
    "env": { "GOFLAGS": "-mod=mod" },
    "command_timeout": "120s"
  }]
}
```

Key fields:

- `sandbox_root` (required): absolute remote directory everything is confined to.
- `workdir`: directory `run_command` starts in, relative to the sandbox.
- `allow_shell` / `allow_destructive`: default `true`.
- `command_timeout`: per-call ceiling, default `120s` (a call may request less).
- `read_limit_bytes`: max bytes per `read_file`, default 1 MiB.
- `insecure_skip_host_key`: skip `known_hosts` (only for disposable labs).

## Run

### stdio (local AI tools)

```bash
./mcp-ssh -config hosts.json
```

Register with Claude Code:

```bash
claude mcp add mcp-ssh -- /absolute/path/mcp-ssh -config /absolute/path/hosts.json
```

Or a `.mcp.json` entry:

```json
{
  "mcpServers": {
    "mcp-ssh": {
      "command": "/absolute/path/mcp-ssh",
      "args": ["-config", "/absolute/path/hosts.json"]
    }
  }
}
```

Single host without a config file:

```bash
./mcp-ssh -host-address 10.0.0.10:22 -host-user deploy \
  -host-key ~/.ssh/id_ed25519 -host-sandbox /home/deploy/sandboxes/app
```

(CLI flags can also override/extend a `-config` host of the same `-host-name`.)

### Streamable HTTP

```bash
./mcp-ssh -config hosts.json -http :8090 -token "$MCP_TOKEN"
# endpoint: http://<host>:8090/mcp
# headers:  Authorization: Bearer <token>
```

Without `-token` the server only allows binding to loopback (override with
`-insecure-http`, not recommended). `GET /healthz` is unauthenticated for
liveness probes.

## Sandbox model

1. Relative paths join `sandbox_root`; absolute paths must already be inside it.
2. The lexical check runs before any network connection is opened.
3. Every symlink on the path (final component included) is resolved client-side
   via `Lstat`/`ReadLink`, so a link pointing outside the sandbox cannot be
   laundered in — independent of the server's realpath behaviour.
4. `stat_path`, `move_path` and `delete_path` act on the link itself rather than
   following it; `delete_path` refuses the sandbox root.

## Notes

- Writes go to `<path>.mcp-ssh.tmp` then rename (posix-rename when available),
  so a crash mid-write does not corrupt the original.
- Connections are pooled per host, reused across calls, and closed when idle
  (`idle_timeout`) or on shutdown. A connection-broken error drops the cached
  session so the next call reconnects.
- `run_command` output is capped at 256 KiB per stream; a non-zero exit is
  returned as the tool result (with `exit_code`, `stdout`, `stderr`) rather
  than as a protocol error.

## Test

```bash
go test ./...
```

The suite includes an in-process SSH/SFTP server that drives the full stack
(write/read/list/stat/search/move/delete and sandbox-escape refusal) without
network access.
