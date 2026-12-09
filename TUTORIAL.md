# mcp-ssh 中文使用教程

`mcp-ssh` 是一个用 Go 编写的 [MCP](https://modelcontextprotocol.io) 服务器。它让 AI 编程工具
（Claude Code、Cursor、Cline 等）通过 SSH + SFTP 在你的远程服务器上**读写代码、执行命令**，
并且所有操作都被限制在每台主机各自的**沙箱目录**内。

读完本教程你将学会：编译、配置、接入 AI 工具、使用全部工具、以及避坑要点。

---

## 目录

1. [核心概念](#1-核心概念)
2. [安装与编译](#2-安装与编译)
3. [配置文件详解](#3-配置文件详解)
4. [三种启动方式](#4-三种启动方式)
5. [接入你的 AI 编程工具](#5-接入你的-ai-编程工具)
6. [工具使用手册](#6-工具使用手册)
7. [沙箱安全模型](#7-沙箱安全模型)
8. [HTTP 远程模式](#8-http-远程模式)
9. [常见问题排查](#9-常见问题排查)
10. [快速上手清单](#10-快速上手清单)

---

## 1. 核心概念

| 概念 | 说明 |
|------|------|
| **MCP** | Model Context Protocol，AI 工具与外部能力（工具/数据）通信的标准协议。 |
| **传输方式** | 本程序支持两种：`stdio`（AI 工具本地拉起进程，推荐）与 `HTTP`（远程/多客户端共享）。 |
| **主机 (host)** | 一台可通过 SSH 登录的远程机器。一个 `mcp-ssh` 实例可同时管理多台。 |
| **沙箱 (sandbox)** | 每台主机上的一个绝对目录。**所有文件路径都被限制在此目录内**，越界会被拒绝。 |
| **工作目录 (workdir)** | `run_command` 执行命令时的起始目录，相对沙箱根目录。 |

一句话理解：**AI 只能在你指定的远程目录里"动手"，碰不到目录外的任何东西。**

---

## 2. 安装与编译

### 2.1 环境要求

- Go 1.24 及以上（开发环境为 1.26）
- 一台可 SSH 登录的远程 Linux/macOS 主机（Windows 远程主机的 Shell 命令兼容性有限，见[常见问题](#9-常见问题排查)）
- 远程主机已启用 SFTP 子系统（OpenSSH 默认开启）

### 2.2 编译当前平台

```bash
cd mcp-ssh
go build -o mcp-ssh .
```

Windows 下产物为 `mcp-ssh.exe`。

### 2.3 一键打包多平台

**Windows（PowerShell）：**

```powershell
$env:VERSION="0.1.0"
.\scripts\build.ps1
# 只打 Linux：.\scripts\build.ps1 -Filter linux
```

**macOS / Linux（bash）：**

```bash
VERSION=0.1.0 ./scripts/build.sh
# 只打 Linux：./scripts/build.sh linux
```

产物统一输出到 `dist/`，命名规则为 `mcp-ssh_<版本>_<系统>_<架构>[.exe]`，并附带
`SHA256SUMS` 校验文件。所有构建都是静态编译（`CGO_ENABLED=0`），可直接拷贝运行。

支持的目标平台：`windows/linux/darwin` × `amd64/arm64`。

---

## 3. 配置文件详解

`mcp-ssh` 以一个 JSON 配置文件管理多台主机。示例见仓库根目录 `hosts.example.json`。

### 3.1 完整示例

```json
{
  "version": 1,
  "hosts": [
    {
      "name": "dev",
      "address": "10.0.0.10:22",
      "auth": {
        "user": "deploy",
        "private_key_path": "keys/id_ed25519",
        "key_passphrase": "${SSH_KEY_PASSPHRASE}"
      },
      "sandbox_root": "/home/deploy/sandboxes/app",
      "workdir": ".",
      "env": { "GOFLAGS": "-mod=mod", "CGO_ENABLED": "0" },
      "command_timeout": "120s",
      "idle_timeout": "5m",
      "read_limit_bytes": 1048576
    },
    {
      "name": "prod-readonly",
      "address": "10.0.0.20",
      "auth": {
        "user": "ops",
        "password": "${PROD_SSH_PASSWORD}",
        "known_hosts_file": "keys/known_hosts"
      },
      "sandbox_root": "/srv/app",
      "allow_shell": false,
      "allow_destructive": false
    }
  ]
}
```

### 3.2 字段说明

**主机级字段**

| 字段 | 必填 | 说明 |
|------|------|------|
| `name` | 是 | 主机标识，工具调用时 `host` 参数用它。不可重复。 |
| `address` | 是 | `host:port`；省略端口默认 `22`。 |
| `sandbox_root` | 是 | **绝对路径**，所有工具路径都被限制在此目录内。不存在会自动创建。 |
| `workdir` | 否 | `run_command` 的起始目录，相对 `sandbox_root`。默认 `.`。 |
| `env` | 否 | 注入到每次 `run_command` 的环境变量。 |
| `allow_shell` | 否 | 是否开放 `run_command`。默认 `true`。 |
| `allow_destructive` | 否 | 是否开放 `delete_path`。默认 `true`。 |
| `command_timeout` | 否 | 单次命令超时，如 `"120s"`。默认 120s。 |
| `idle_timeout` | 否 | 连接空闲多久后关闭，如 `"5m"`。默认 5 分钟。 |
| `read_limit_bytes` | 否 | `read_file` 单次最大返回字节数。默认 1 MiB（1048576）。 |

**认证字段 `auth`**

| 字段 | 说明 |
|------|------|
| `user` | 必填，SSH 用户名。 |
| `password` | 密码登录（与私钥可二选一或同时提供，密码优先）。 |
| `private_key_path` | 私钥文件路径。**相对路径按配置文件所在目录解析**。 |
| `private_key_pem` | 直接内联私钥内容（适合容器场景）。 |
| `key_passphrase` | 私钥口令（私钥加密时必填）。 |
| `known_hosts_file` | 主机指纹文件。**相对路径按配置文件目录解析**；默认 `~/.ssh/known_hosts`。 |
| `insecure_skip_host_key` | `true` 时跳过主机指纹校验。**仅限一次性/隔离的实验沙箱**，生产禁用。 |

### 3.3 环境变量展开

配置文件中任何 `"${VAR}"` 都会被替换为同名环境变量值，便于把密码等敏感信息放到配置外：

```bash
export SSH_KEY_PASSPHRASE='your-passphrase'
export PROD_SSH_PASSWORD='your-password'
./mcp-ssh -config hosts.json
```

### 3.4 校验规则（加载时即报错）

- `name` 为空或重复
- `address` 缺失
- `sandbox_root` 非绝对路径
- 三种认证方式（密码 / 私钥路径 / 内联私钥）全空
- `command_timeout` / `idle_timeout` 非法或 ≤ 0
- 配置文件无任何主机

---

## 4. 三种启动方式

### 4.1 方式一：配置文件 + stdio（最常用）

```bash
./mcp-ssh -config hosts.json
```

通过标准输入输出与 AI 工具通信，适合本地接入 Claude Code / Cursor。

### 4.2 方式二：命令行单主机（无配置文件）

```bash
./mcp-ssh \
  -host-address 10.0.0.10:22 \
  -host-user deploy \
  -host-key ~/.ssh/id_ed25519 \
  -host-sandbox /home/deploy/sandboxes/app
```

也可用 `-host-password`、`-host-workdir`、`-host-name`、`-host-insecure-hostkey` 等。

### 4.3 方式三：配置文件 + 命令行覆盖

命令行主机与配置文件同名时会覆盖对应主机；不同名则追加。

```bash
./mcp-ssh -config hosts.json \
  -host-name lab -host-address 192.168.56.10:2222 \
  -host-user root -host-password root -host-sandbox /root/lab
```

### 4.4 全部命令行参数

| 参数 | 说明 |
|------|------|
| `-config` | 配置文件路径 |
| `-http` | 以 HTTP 模式监听地址，如 `:8090`（默认 stdio） |
| `-token` | HTTP 模式的 Bearer 令牌 |
| `-cors-origin` | HTTP 模式允许的跨域来源，默认 `*` |
| `-insecure-http` | 允许无令牌绑定非回环地址（不推荐） |
| `-export-dir` | `export_diff` 导出 patch 的本地目录（默认 exe 旁 `diff-exports/`） |
| `-v` | 详细日志 |
| `-host-name` | 命令行主机名，默认 `default` |
| `-host-address` | 主机地址 |
| `-host-user` / `-host-password` | SSH 用户 / 密码 |
| `-host-key` / `-host-key-pem` / `-host-key-passphrase` | 私钥文件 / 内联私钥 / 口令 |
| `-host-sandbox` / `-host-workdir` | 沙箱根目录 / 工作目录 |
| `-host-insecure-hostkey` | 跳过主机指纹校验 |

---

## 5. 接入你的 AI 编程工具

### 5.1 Claude Code

命令行注册：

```bash
claude mcp add mcp-ssh -- /绝对路径/mcp-ssh -config /绝对路径/hosts.json
```

或写入项目根的 `.mcp.json`：

```json
{
  "mcpServers": {
    "mcp-ssh": {
      "command": "/绝对路径/mcp-ssh",
      "args": ["-config", "/绝对路径/hosts.json"]
    }
  }
}
```

> 提示：路径务必使用**绝对路径**，否则工具进程的工作目录不确定会导致找不到配置/二进制。

### 5.2 Cursor / Cline / 其他 MCP 客户端

在对应 MCP 配置中增加一个 stdio 服务器，`command` 指向二进制，`args` 传 `-config` 与配置路径。
原理与上面 Claude Code 完全相同。

### 5.3 验证接入是否成功

接入后，对 AI 说一句：

> 用 mcp-ssh 列出所有主机

它应调用 `list_hosts` 并返回你在配置里定义的主机和沙箱路径。

---

## 6. 工具使用手册

共 10 个工具。**除 `list_hosts` 外，所有工具都有 `host` 参数**——当只配置了一台主机时可省略。

### 6.1 `list_hosts`（只读）

列出所有主机、沙箱根、工作目录，以及是否开放 shell/删除能力。**不知道有哪些主机时先调它。**

### 6.2 `read_file`（只读）

读取文本文件。

| 参数 | 说明 |
|------|------|
| `path` | 文件路径（相对沙箱根，或沙箱内的绝对路径） |
| `offset` | 起始字节偏移，默认 0 |
| `limit` | 最大返回字节，受主机 `read_limit_bytes` 上限约束 |

返回 `content` 及 `eof` / `truncated`，可配合 offset 分块读取大文件。

**带宽优化**：`compressed` 参数控制传输方式，默认 `auto` —— 文件 ≥64KB 时先采样判断可压缩性，
文本/代码走 `gzip|base64` 经 SSH 通道传输，二进制（不可压缩）仍走 SFTP。在低出网带宽的服务器上，
文本读取可快数倍。可选 `"gzip"` 强制压缩、`"none"` 强制直连。返回里的 `transport` 字段告诉你用了哪种。

### 6.3 `write_file`（原子写）

创建或整体替换文件。写入先落到临时文件 `<path>.mcp-ssh.tmp`，再 rename 覆盖，**中途崩溃不会损坏原文件**。

| 参数 | 说明 |
|------|------|
| `path` | 目标路径 |
| `content` | 完整文件内容 |
| `create_dirs` | `true` 时自动创建缺失的父目录 |

### 6.4 `list_dir`（只读）

列出目录条目（类型/大小/修改时间/符号链接目标）。`path` 省略时列沙箱根。

### 6.5 `stat_path`（只读）

查看某路径的类型、大小、权限、修改时间、符号链接指向。**对符号链接本身做 stat，不跟随到目标。**

### 6.6 `make_dir`

创建目录及其所有缺失父级。

### 6.7 `move_path`

移动/重命名文件或目录（同一主机内）。

| 参数 | 说明 |
|------|------|
| `source` / `dest` | 源路径 / 目标路径 |
| `overwrite` | 默认 `false`；目标已存在且未开启则报错。开启后优先用原子重命名覆盖。 |

### 6.8 `search_code`（只读）

远程执行 `grep` 递归搜索文件内容。

| 参数 | 说明 |
|------|------|
| `pattern` | 必填，正则（默认）或字面量 |
| `path` | 搜索起点，默认沙箱根 |
| `glob` | 文件过滤，如 `*.go` |
| `fixed_strings` | `true` 时按字面量匹配（非正则） |
| `ignore_case` | 忽略大小写 |
| `max_results` | 最多返回条数，默认 200 |

返回的 `file` 路径是**相对沙箱根**的短路径。grep 无匹配不算错误。

### 6.9 `git_status` / `git_diff`（只读）

查看沙箱 git 仓库的改动，适合每次修改后核对。

**`git_status`**：返回 `is_repo`、当前分支、改动文件列表（`status` + `path`）、最近 10 条提交。
**`git_diff`**：返回工作区相对 HEAD 的完整 diff；可用 `path` 限定单个文件，`staged: true` 看已暂存改动。

**`export_diff`**：把同样的 diff 写到**本地** `.patch` 文件，返回 `local_path` 供你在本地编辑器打开。文件始终在远程，这里只导出 patch，不会把远程目录挂成本地盘。导出目录默认是可执行文件旁的 `diff-exports/`，可用 `-export-dir` 覆盖。

若沙箱目录尚未初始化 git，三者都会返回 `is_repo: false` 和初始化提示，不会报错。

启用步骤（一次性）：

```bash
cd /www/wwwroot/你的项目
git init && git config user.email you@local && git config user.name you
printf 'runtime/\n*.log\n' > .gitignore
git add -A && git commit -m initial
```

之后 AI 每次改完代码，让它调用 `git_status` 看改了哪些文件、`git_diff` 看具体内容，必要时用
`run_command` 执行 `git checkout -- 文件` 回滚。

### 6.10 `run_command`（受 `allow_shell` 控制）

在沙箱工作目录内执行 shell 命令（`sh -lc`）。

| 参数 | 说明 |
|------|------|
| `command` | 必填，要执行的命令 |
| `timeout_seconds` | 本次超时（不超过主机 `command_timeout`） |
| `env` | 本次附加环境变量 |

返回 `exit_code`、`stdout`、`stderr`、`duration`。
- 输出每路上限 256KB，超出会标记 `truncated`。
- 超时会被 SIGKILL 杀掉，标记 `timed_out`。
- **退出码非 0 会作为"工具错误"返回**，但完整的 stdout/stderr 仍保留，便于排查。

### 6.11 `delete_path`（受 `allow_destructive` 控制）

删除文件或目录。

| 参数 | 说明 |
|------|------|
| `path` | 要删除的路径 |
| `recursive` | 删除非空目录必须为 `true` |

**删除的是路径本身**：若目标是符号链接，删的是链接本身，不会误删它指向的文件。
沙箱根目录本身**禁止删除**。

---

## 7. 沙箱安全模型

路径处理分三层，越界一律拒绝：

1. **词法预检（连接前）**：相对路径拼到 `sandbox_root`，绝对路径必须已在其内。明显越界（如 `../../etc/passwd`）在拨号前就被拒绝，不浪费网络。
2. **符号链接解析（客户端）**：逐级 `Lstat` + `ReadLink` 解析路径上的每一跳符号链接（不依赖服务端 realpath 的实现差异），最终落点必须在沙箱内。
3. **根目录保护**：`delete_path` 拒删沙箱根。

此外：
- `stat_path` / `move_path` / `delete_path` **不跟随末尾符号链接**，作用于链接本身。
- `read_file` / `list_dir` 会解析链接，解析结果必须仍在沙箱内。

---

## 8. HTTP 远程模式

适合远程共享或多客户端接入。

```bash
./mcp-ssh -config hosts.json -http :8090 -token "$MCP_TOKEN"
```

- 端点：`http://<主机>:8090/mcp`
- 请求头：`Authorization: Bearer <token>`
- 健康检查：`GET /healthz`（无需鉴权，可用于存活探测）

**安全约束**：
- 未设 `-token` 时，只允许绑定**回环地址**（`127.0.0.1`、`localhost`、`::1`）。
- 绑定 `:8090` / `0.0.0.0` 等会暴露到所有网卡的地址时，**必须**提供 `-token`；否则进程拒绝启动（确需无鉴权则显式加 `-insecure-http`，不推荐）。
- 静态编译，可直接部署为 systemd 服务或容器。

客户端侧（以 Claude Code 为例，需支持 HTTP MCP 传输的客户端）配置端点与 Bearer 令牌即可。

---

## 9. 常见问题排查

**Q：报 `host is required when multiple hosts are configured`**
调工具时没给 `host`，而配置了多台主机。补上 `host`，或只配置一台。

**Q：报 `unknown host "xxx"`**
`host` 值与配置文件里的 `name` 不一致。先调 `list_hosts` 确认。

**Q：报 `path "..." escapes the sandbox root`**
路径超出了 `sandbox_root`。改用相对沙箱根的路径，或改用沙箱内的绝对路径。

**Q：报 `load known_hosts ...`（首次连接）**
两种做法：
- 正常做法：先把主机公钥写入 `known_hosts`（`ssh-keyscan 主机 >> ~/.ssh/known_hosts` 后核对指纹）。
- 一次性实验沙箱：配置 `"insecure_skip_host_key": true`。

**Q：私钥解析失败 / `parse private key`**
确认私钥未加密用 `private_key_path` 即可；加密私钥需同时给 `key_passphrase`。相对路径按**配置文件目录**解析。

**Q：`run_command` 在 Windows 远程主机上行为异常**
`run_command` 使用 `sh -lc`，面向 POSIX 系统。Windows 远程主机的 shell 兼容性有限，建议只对 Linux/macOS 使用 shell 工具，Windows 主机以文件类工具为主。

**Q：写文件后程序崩溃会不会坏文件？**
不会。`write_file` 先写临时文件再原子重命名，原文件在成功前保持不变。

**Q：连接断了要手动重连吗？**
不需要。连接池有 30s 心跳保活；发现坏连接会自动丢弃，下次调用透明重连（文件操作前有一次重试）。

**Q：`stdio` 模式下日志会不会污染协议？**
不会。所有日志都写到 **stderr**，stdout 只用于 MCP 协议帧。

---

## 10. 快速上手清单

```text
1. 编译：            go build -o mcp-ssh .
2. 复制配置：         cp hosts.example.json hosts.json  然后改成你的主机
3. 设环境变量：       export SSH_KEY_PASSPHRASE=...
4. 手动验证：         ./mcp-ssh -config hosts.json   （stdio 模式，Ctrl+C 退出）
5. 注册到 Claude Code：claude mcp add mcp-ssh -- $PWD/mcp-ssh -config $PWD/hosts.json
6. 对 AI 说：         "用 mcp-ssh 列出所有主机"
7. 开始干活：         "在 dev 的沙箱里读一下 main.go 并重构 xxx 函数"
```

---

## 附：测试与开发

```bash
go test ./...
```

测试包含：路径/配置/连接池单元测试、MCP 握手测试，以及一个**内置 SSH/SFTP 服务器的端到端测试**
（覆盖读写/列目录/搜索/移动/删除、并发写、沙箱逃逸拒绝、符号链接处理），全程无需真实网络。

> 符号链接的"指向沙箱外绝对目标应被拒绝"这条用例依赖 POSIX 语义，在 Linux/macOS 上完整执行；
> Windows 上因内置测试服务器跳转到本地盘符，仅执行相对符号链接部分。
