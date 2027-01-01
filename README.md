<picture>
	<source media="(prefers-color-scheme: dark)" srcset=".github/banner.svg">
	<source media="(prefers-color-scheme: light)" srcset=".github/banner-light.svg">
	<img alt="contain: an isolated Linux workspace, illustrated by an agent held inside the square o." src=".github/banner-light.svg">
</picture>

Run tools and agents in an isolated Linux workspace powered by [OpenVMM](https://github.com/microsoft/openvmm), on Windows or Linux.

Contain boots an Alpine VM, shares your current directory and runs a shell or command inside it. Keep a persistent development environment or discard guest disk changes after each run.

- **Familiar workflow:** interactive terminals, resizing, startup commands and guest exit status propagation.
- **Controlled access:** read-only mounts, one-way snapshots, deny-by-default networking and localhost port publishing.
- **Host-managed credentials:** use selected providers from OpenCode or host environment variables without copying secrets into the VM.
- **Concurrent sessions:** invocations targeting the same persistent image share one VM and writable system disk, with independent mounts, processes, terminals and networks. The last session triggers bounded VM shutdown.

**Contents:** [Install](#installation-and-quick-start) | [CLI](#cli-usage-and-examples) | [Configuration](#configuration) | [File sharing](#workspaces-mounts-and-snapshots) | [Networking](#networking-and-port-publishing) | [Credentials](#credential-integration) | [Images](#image-management) | [Sessions and logs](#session-lifecycle-and-logging) | [Security](#security-boundaries-and-limitations) | [Graphical](#graphical-sessions) | [Build](#building-from-source)

## Installation and quick start

1. Enable host virtualization. Contain includes OpenVMM, compiled from pinned source.
2. Download Contain from [GitHub Releases](https://github.com/coalaura/contain/releases) and put it on your `PATH`.
3. Create an image, then start a session from your project directory:

```sh
contain create --tools
contain --shell
```

Image creation requires an amd64 host and internet access. `--tools` adds common development tools. To also install coding agents, use `contain create --tools --agents opencode,codex,claude,pi`. The default image is `alpine`, with guest login `root` / `alpine`.

Your project appears at `/workspace/{basename}`, writable by default. Exit with `exit` or Ctrl+D. Normal sessions initially deny network access; add destinations under [networking](#networking-and-port-publishing) as needed.

## CLI usage and examples

```sh
contain                              # configured command or a shell
contain --run "pytest"               # return the guest command's exit status
contain --temp --readonly            # discard guest changes; read-only workspace
contain --mount ./datasets:data:ro   # read-only mount at /projects/data
contain --publish 8080:80             # expose a guest service on localhost
contain --plain                      # shell at / without session mounts or commands
contain --dry                        # preview without booting
contain --gui                        # shell with a private X11 desktop
contain status                       # running VMs, sessions and their IDs
contain gui 5d7493                   # open or reconnect to that session's desktop
contain stop 5d7493                  # stop one session by unique ID prefix
contain stop --image dev             # stop all sessions and the dev VM
contain logs                         # list saved log IDs and types
```

`run` is the default subcommand: `contain --shell` and `contain run --shell` are equivalent. Use `contain --help`, `contain <command> --help` or `contain --version` for help and version information.

| Session option                                           | Effect                                                                                                           |
| -------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------- |
| `--image NAME`, `-i`                                     | Select a managed image; default `alpine`.                                                                        |
| `--gui`                                                  | Skip the configured command and set `DISPLAY=:0`. An explicit `--run` still takes precedence.                       |
| `--shell`, `-s`                                          | Ignore the configured startup command and start a shell.                                                         |
| `--run COMMAND`, `-r`                                    | Run a single-line Bash command; incompatible with `--shell`.                                                     |
| `--plain`, `-p`                                          | Shell at `/`, skipping the session's workspace, mounts and commands. Overrides `--shell`, `--run` and `--mount`. |
| `--mount HOST[:NAME][:ro\|rw]`, `-m`                     | Repeatable mount at `/projects/<name>`; defaults to the directory basename and read/write.                       |
| `--filesystem TYPE`, `--fs TYPE`                         | Override `machine.filesystem` for this invocation: `virtiofs` (default) or `fuse`. Must match a running VM.      |
| `--readonly`                                             | Make only the workspace read-only.                                                                               |
| `--no-shared`                                            | Skip the global read/write `/shared` mount for this session.                                                      |
| `--publish [HOST_IP:]HOST:GUEST[/tcp\|udp]`, `--forward` | Add a published port; defaults to localhost and TCP.                                                             |
| `--temporary`, `--temp`, `-t`                            | Discard guest disk changes using a memory-backed overlay.                                                        |
| `--dry-run`, `--dry`, `-d`                               | Validate and preview sharing, ports, disk mode, cleanup paths and command.                                       |

`--plain` retains session networking, persistent snapshots and startup cleanup. With `--temporary`, it also skips snapshots; temporary mode always skips startup cleanup. **Writable host mounts persist even with `--temporary`.** Temporary mode owns an independent VM and exclusively locks its backing image, so it cannot overlap persistent sessions using that image.

For OpenCode (v2), use `opencode --standalone` for faster startup and to avoid conflicts with background servers.

Dry-run inspects the stored disk read-only, before boot-time changes. In its `OVERRIDES FILES` column, `yes` means files or symlinks would be hidden, `n/a (parent mount)` means a writable override covers a host export and `unknown` includes an inspection error. Trees containing only empty directories count as empty. Ports are validated without binding them.

## Configuration

Contain creates `~/.config/contain.yml` on first session use. Unknown keys cause an error. Omitted settings retain their defaults. This example shows the main settings; CPU count is chosen automatically unless specified:

```yaml
machine:
  memory: 4 # GiB
  filesystem: virtiofs # virtiofs or fuse
  disk_warning_percent: 85 # 0 disables
  login:
    username: root
    password: alpine
  command: "" # empty starts a shell; e.g. "opencode --standalone"
  clean: [/tmp] # [] disables startup cleanup
  tmp:
    backing: guest # guest, memory or host
  cache:
    enabled: true
    interval: 1h
    types:
      go: { enabled: true, max_size: 20%, target_size: 15% }
      zig: { enabled: true, max_size: 5%, target_size: 3% }
      rust: { enabled: true, max_size: 10%, target_size: 7% }
  network:
    mode: isolated
    default: deny
    allow: []
    deny: []
    credentials: none
    allow_loopback: false
    allow_lan: false
    ports: []
  dns:
    primary: 1.1.1.1:53
    secondary: "[2606:4700:4700::1111]:53"

logs:
  max_size_mib: 10

shared:
  enabled: true
  # directory: ~/.local/contain/shared

mounts: []
snapshots: []
```

| Setting                        | Range and behavior                                                                                                                                                                       |
| ------------------------------ | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `machine.processors`           | Defaults to up to four CPUs, reserving two of Go's available CPUs where possible, with a minimum of one. Explicit values must be between one and Go's available CPU count.               |
| `machine.memory`               | 1-32 GiB; default 4.                                                                                                                                                                     |
| `machine.filesystem`           | Transport for live host mounts: `virtiofs` (default) or `fuse` (FUSE over VSOCK).                                                                                                        |
| `machine.command`              | Single-line Bash command in the workspace; empty starts a shell. Command/shell exit ends only that session.                                                                              |
| `machine.disk_warning_percent` | 1-100 or 0 to disable; default 85. Warns at or above the threshold without changing exit status. Starting or joining a session checks the live guest root filesystem. VM shutdown checks the stored image, including the unchanged base image for temporary sessions. |
| `machine.tmp`                  | Private temporary storage per session; defaults to guest-disk backing. See below. |
| `logs.max_size_mib`            | 1-1024 MiB per log file; default 10. See [logs](#logs).                                                                                                                                  |

The VM selects its filesystem transport at startup. For example, run `contain --fs fuse` or `contain --temporary --fs fuse` with an existing image. To switch a persistent VM, end its sessions and start it again with the new setting. Joining sessions must select the same transport.

The setting applies to the workspace, additional mounts, writable overrides, `/shared` and host-backed `/tmp`. Host edits are visible in the guest, and guest writes to writable mounts update the host. Contain adds its guest agent to a temporary copy of the initramfs and streams configuration and snapshots over VSOCK.

### Temporary storage

`machine.tmp` selects the backing for each session's private `/tmp`:

- `backing: guest` (default) uses a private directory on the guest filesystem, with no separate size limit.
- `backing: memory` uses tmpfs and requires `size`, for example `size: 2G` or `size: 512MiB`. Sizes are positive whole numbers of bytes, optionally suffixed with `K`, `M`, `G`, `KiB`, `MiB` or `GiB` (binary units). This is a per-session capacity limit, not a reservation; actual usage competes for guest memory.
- `backing: host` uses a private host directory shared through `machine.filesystem`. Optional `directory` selects its parent, for example `directory: D:/contain-tmp` or `directory: ~/contain-tmp`; it defaults to the image directory. Contain creates and removes only its own subdirectories inside that parent. Host filesystem semantics and performance apply. On Windows, `/tmp` may report mode `0777` even after setting the sticky bit.

`size` is accepted only with `memory`; `directory` only with `host`. Disk-backed modes share the available space on their backing filesystem. Contain creates a randomized `tmpc-` directory for each disk-backed session, removes it after confirmed teardown and cleans stale directories at the next VM startup. `/run` and `/dev/shm` retain their separate 256 MiB tmpfs limits.

These settings also apply to `--temporary`: `guest` then uses the VM's memory-backed disk overlay, whose changes are discarded on exit. Choose `host` for actual disk-backed temporary storage in that mode. Joining an existing image VM requires matching temporary storage settings.

### Startup cleanup

`machine.clean` clears the contents of selected guest directories before the initial VM boot, retaining their ownership and permissions. Joining sessions do not repeat cleanup. It defaults to `[/tmp]`; an explicit list replaces that default and `[]` disables it. To clear a managed cache entirely each boot, disable its `machine.cache` policy before adding its path here.

Paths must be canonical absolute directories, cannot overlap each other, host mounts, `/proc`, `/sys`, `/dev` or `/run` and cannot be `/` or contain symlinked components. Missing directories are skipped; symlinks inside them are removed without following them. Cleanup requires a clean filesystem and stops startup on failure. After interrupted deletion, run `contain repair`.

`--temporary` skips startup cleanup to preserve the base image. Dry-run only previews it. Startup cleanup frees guest space; use `contain clean` to also reclaim host disk allocation.

### Cache maintenance

`machine.cache` is enabled by default. Omitted fields and types retain the defaults shown above. For example, override only Go's budget:

```yaml
machine:
  cache:
    types:
      go:
        max_size: 4GiB
        target_size: 3GiB
```

- **Budgets:** use `MiB`, `GiB` or percentages of the guest root filesystem's total capacity. Capacity is rechecked each pass; `target_size` must be below `max_size`.
- **Eviction:** when usage exceeds the maximum, offline startup cleanup removes the oldest entries until usage reaches the target or falls below it, even for recent entries. In-guest maintenance, including the startup fallback, retains entries used within the last 25 hours.
- **Schedule:** once before the first workload, then every `interval` (minimum `1m`). Joining sessions share the service and must use matching policies.
- **Disable:** set `machine.cache.enabled: false`, or `machine.cache.types.<type>.enabled: false` for one type. Unknown types and fields are rejected.

| Type | Managed cache | Coordination |
| ---- | ------------- | ------------ |
| `go` | Build entries in `/root/.cache/go-build` | Uses Go's last-use mtimes. |
| `zig` | Global outputs in `/root/.cache/zig` | Boot only; eviction also invalidates global manifests. |
| `rust` | Registry archives, extracted sources and Git checkouts in `/root/.cargo` | Skips cleanup while Cargo holds build/download locks. |

Budgets count managed entries' allocated space. Go modules, Cargo indices and Git databases, installed toolchains, project-local caches and custom cache locations are retained. Cargo and Zig use conservative filesystem timestamps to estimate recency.

- Traversal does not follow symlinks or cross mount points. Mounts, snapshots and `machine.clean` paths cannot overlap enabled caches.
- Temporary VMs discard maintenance changes on exit. Dry-run only previews the policy.
- Results and errors go to `/run/initdc-cache.log` in the guest (1 MiB plus one rotated file). Cleanup failures are logged without stopping workloads.

## Workspaces, mounts and snapshots

The current directory is mounted at `/workspace/{basename}` (`/workspace/root` for a filesystem root). Contain creates `/workspace` and `/projects` independently as needed. On a clean image, `--plain` creates neither directory, and mounting only the current directory creates just `/workspace`.

Persistent sessions use a private 256 MiB tmpfs for each root that has mounts, snapshots or existing guest files to hide. Files written directly to a tmpfs disappear when the session ends. Live host mounts keep their own storage and permissions. An empty directory can be visible while another session uses it, but its private mounts and scratch files stay isolated.

Explicit snapshot destinations beneath either directory remain visible as shared guest-disk mounts, including in persistent `--plain` sessions. Choose a file or subdirectory as the destination; a snapshot cannot replace either root. Use a destination outside both directories if an application needs to rename or replace the snapshot mountpoint.

By default, all Contain instances for the same host user mount `~/.local/contain/shared` read/write at `/shared`. Sessions across projects and images can read, change and delete each other's files there. Changes survive `--temporary` sessions and image deletion. Contain creates the directory on first use and never clears it. `--dry-run` previews the mount without creating it.

Set `shared.directory` to an absolute host path or a path starting with `~/` to change the location. Set `shared.enabled: false` to disable the mount globally, or use `--no-shared` for one session. `--plain` skips it, while `--readonly` leaves it writable.

```yaml
mounts:
  - host: ~/datasets
    guest: /projects/data
    readonly: true
    writable: [output] # optional: existing subdirectory stays read/write
  - host: ~/.config/opencode/plugins
    guest: ~/.config/opencode/plugins
    readonly: true

snapshots:
  - host: ~/.config/opencode/AGENTS.md
    guest: ~/.config/opencode/AGENTS.md
  - host: ~/.config/opencode/skills
    guest: ~/.config/opencode/skills
```

- **Mounts:** `host` and `guest` are required; `readonly` defaults to `false`. Guest destinations must be beneath `/projects`, `~/.config` or `~/.local`. `writable` requires a read-only parent and existing relative subdirectories without symlinks. Session-only equivalents include `--mount ./data`, `--mount ./data:ro` and `--mount ./data:docs:ro`.
- **Snapshots:** files or directories are copied once during initial VM startup and shared by all sessions. Directory snapshots fully replace the destination, including removing stale files. Hidden entries, empty directories, executable bits and symlinks are preserved; symlinks are not followed. Individual file snapshots are `0600` copies. Copies persist on normal disks and disappear with temporary disks.
- **Paths:** host `~` expands to the host home, including Windows forms such as `~\.config\opencode`; guest `~` means `/root`. Snapshot destinations may be absolute paths or `~/...`. They cannot overlap `/tmp/.session-tmp`, even with `machine.clean: []`. Guest paths must be canonical, without traversal, trailing slashes or control characters.

Overlapping mounts/snapshots within a session are rejected except for explicit writable overrides; separate sessions can use the same guest mount destinations independently. Snapshot copying rejects symlinked guest parents and destinations on or containing mounts. Both transports reject symlinked mountpoint components and mount shares with `nosuid,nodev` in persistent and temporary VMs. Dry-run shows resolved paths and potential hidden files. Outside private filesystems, missing mountpoint directories remain on the shared guest disk after teardown, and changes to sibling files are visible to other sessions.

Use full `guest` paths when migrating old `name`/`target` mount entries. Do not mount or snapshot credential stores or managed images; see [security boundaries](#security-boundaries-and-limitations).

## Networking and port publishing

Each persistent session has a Linux network namespace with its own loopback interface (`lo`), ports, routes and connection state. Unless networking is closed, `net0` is the TUN interface for IPv4 and IPv6. Two sessions can both listen on `127.0.0.1:8080`; each reaches only its own service there. Each has a separate host gateway and DNS cache, so DNS-based grants stay in the session that requested them. The VM's network policy applies to all sessions. Gateways are ready before commands start and fail closed on disconnect. A failed network relay ends only its session. Plain and temporary sessions also use the gateway policy.

| `machine.network.mode` | Behavior                                                                                        |
| ---------------------- | ----------------------------------------------------------------------------------------------- |
| `isolated` (default)   | Apply domain/IP rules; `default: deny` blocks unmatched destinations.                           |
| `open`                 | Ignore domain/IP rules; host/LAN opt-ins still apply. Credential integration remains available. |
| `closed`               | Block outbound traffic, gateway DNS, publishing and credential integration. Guest loopback remains available. |

For example, merge these settings into `machine.network` to permit selected APIs:

```yaml
mode: isolated
default: deny
allow: [api.openai.com, api.anthropic.com]
deny: [blocked.example.com, 10.0.0.0/8]
```

Rules accept IPs, canonical IPv4/IPv6 CIDRs and exact ASCII domain names (punycode for internationalized names). Domains are case-insensitive, ignore a final dot and do not match subdomains or wildcards. Deny overrides allow within each rule type; an IP allow does not authorize DNS queries.

`allow_loopback: true` opts into loopback **and all host interface addresses**, subject to network rules. `allow_lan: true` separately opts into private, link-local, shared-address and directly connected networks, including VPN/public subnets. It does not grant host access. Both default to `false`, even in open mode. Traffic uses host routing and source addresses.

### DNS

`machine.dns.primary` and `secondary` accept `IP:port`, `domain:port` or HTTPS DoH URLs such as `https://dns.google/dns-query`. Bracket IPv6 addresses. Set `secondary: ""` to disable fallback; fallback handles upstream failures, not valid negative answers. Host-side resolver connections need no DNS-server IP allow rules.

In isolated mode, allowed DNS answers temporarily authorize their destination IPs, including answers through CNAME chains. Explicitly denied names in the chain, IP denies and host/LAN restrictions still apply. Grants expire with the shortest response TTL or earlier cache eviction; cache hits do not extend them and zero-TTL/negative answers grant nothing. Expiry can interrupt connections; use explicit IP/CIDR rules when stable access is required.

**Domain rules are DNS-assisted IP filtering, not full domain enforcement.** A granted IP permits other services sharing that IP. Domain denies block gateway DNS queries, not every route to that domain; external DNS/DoH follows ordinary IP rules and creates no gateway grants. See [security boundaries](#security-boundaries-and-limitations).

### Publish a guest service

```sh
contain --publish 8080:80
contain --publish 5353:53/udp
contain --publish "[::1]:8443:443"
```

Published ports belong to the requesting session. For example, run `contain --publish 8080:80` in one terminal and `contain --publish 8081:80` in another to reach two different services on guest port 80. The host bindings must be available and are released when the session ends. A conflict fails only the new session.

`machine.network.ports: ["8080:80"]` requests that binding on every invocation. Use `--publish` alone for bindings that should differ between sessions; CLI mappings add to the configured list. Syntax is `[HOST_IP:]HOST:GUEST[/tcp|udp]`, defaulting to `127.0.0.1` and TCP. Binding `0.0.0.0` or `[::]` exposes all host interfaces of that family.

Guest services must listen on `0.0.0.0` or `10.128.0.2`, not guest loopback. Clients appear as `10.128.0.3`; original client addresses are not preserved. Replies bypass outbound rules without granting guest-initiated host/LAN access. Publishing requires isolated/open mode. Ports must be 1-65535; overlapping mappings and unavailable bindings fail startup. Ranges and automatic port allocation are unsupported.

### Compatibility

`net0` uses MTU 1500 and a random IPv6 unique local prefix per VM. The guest IPv6 address and `10.128.0.1` (DNS), `10.128.0.2` (guest) and `10.128.0.3` (published clients) are reserved even when LAN access is enabled.

TCP, UDP and ICMP echo are supported. Fragmentation, IP options/IPv6 extension headers, multicast, ICMP errors and path-MTU discovery are not. Linux echo requires unprivileged ping sockets (`ping_group_range`); Contain does not elevate privileges. UDP 443 (QUIC/HTTP/3) is blocked in isolated mode; open mode forwards it without credential injection. Published connections and outbound traffic share bounded capacity; excess traffic is rejected or dropped rather than queued indefinitely.

## Credential integration

Credentials are disabled by default (`machine.network.credentials: none` or empty). In `isolated` or `open` mode, set `credentials: opencode` to use all host OpenCode providers, or select each provider and its source. For example, to use Codex CLI, Claude Code, Pi or OpenCode with host API keys:

```yaml
machine:
  network:
    allow: [api.openai.com, api.anthropic.com, openrouter.ai]
    credentials:
      openai: env
      anthropic: env
      openrouter: env
```

Set `OPENAI_API_KEY`, `ANTHROPIC_API_KEY` and `OPENROUTER_API_KEY` on the host for this example. Remove unused providers or mix sources, for example `openai: opencode` to use the active OpenAI account in host OpenCode. The credential type determines which guest clients Contain configures, regardless of source.

The map loads only the named providers. Each entry uses exactly one source; a missing or invalid selection fails startup. `closed` mode loads no credentials. Keep the provider's domain allowed in deny-by-default sessions. Any guest process can use an approved endpoint. The host proxy supplies the real credentials, even when the guest has its own login.

**Migrating from Anthropic OAuth:** Contain no longer accepts or refreshes Anthropic subscription credentials. Use an Anthropic API key in host OpenCode, or set `ANTHROPIC_API_KEY` on the host and select `anthropic: env`. If you keep the subscription login in OpenCode, replace `credentials: opencode` with a map that omits Anthropic or selects `env` for it.

The next successful host OpenAI OAuth authorization removes the retired `anthropic` entry from Contain's private `~/.local/contain/network/auth/tokens.json`. This cleanup leaves host OpenCode logins alone. If you no longer use OpenAI OAuth, stop all Contain sessions before removing the `anthropic` entry manually. Preserve `openaiLogins` and any legacy `openai` entry: they may hold the only current refresh tokens.

### Sources and custom providers

`env` reads API keys from the host process. The supported names are `openai` (`OPENAI_API_KEY`), `anthropic` (`ANTHROPIC_API_KEY`), `openrouter` (`OPENROUTER_API_KEY`), `groq` (`GROQ_API_KEY`), `mistral` (`MISTRAL_API_KEY`) and `deepseek` (`DEEPSEEK_API_KEY`). An env-only map skips the OpenCode store.

For `opencode`, host `OPENCODE_AUTH_CONTENT` takes precedence. Otherwise Contain reads the active account for each selected provider from OpenCode V2's SQLite database at `$XDG_DATA_HOME/opencode/opencode.db` (default `~/.local/share/opencode/opencode.db`). Set `OPENCODE_DB` for a different database; relative paths resolve inside the OpenCode data directory. Check the path with `opencode debug paths db`.

Contain falls back to `auth.json` in that directory only if the default database or its V2 credential table is absent. Signing out of V2 leaves any old `auth.json` entries inactive. Selected entries with unsupported authentication methods or missing custom base URLs fail startup.

OpenAI OAuth requires a Responses-compatible model. OpenCode V2's "Sign in with ChatGPT" uses `api.openai.com`; legacy Codex sign-ins use `chatgpt.com`.

For another API-key provider, set `providers.<id>.settings.baseURL` in host OpenCode configuration, using the same ID as its auth entry. Contain also accepts the V1 `provider.<id>.options.baseURL` spelling.

```json
{
	"providers": {
		"custom": { "settings": { "baseURL": "https://api.example.com/v1" } }
	}
}
```

Only host configuration can set credential destinations. Move any project-local base URLs to `$XDG_CONFIG_HOME/opencode` (default `~/.config/opencode`), where `opencode.jsonc` overrides `opencode.json`. An absolute host `OPENCODE_CONFIG` path is read last. Keep these files outside the workspace and all writable shares, including writable overrides. Unrelated subdirectories can still be shared. Comments and trailing commas are accepted. Built-in destinations are fixed. Custom base URLs require HTTPS, a domain name, port 443 and no credentials, query or fragment. Custom providers use Bearer auth for **all operations beneath the configured base path**; choose that scope carefully.

### Guest credentials

Contain checks the guest login shell's `PATH` once at boot. Install clients yourself, then close all sessions and restart the image to pick up changes. Joining a running image reuses its setup. Contain skips missing clients silently. If setup fails, startup shows a warning, continues with the other clients and retries on the next boot.

| Guest client | Automatically configured credentials |
| --- | --- |
| OpenCode V1 and V2 (`opencode`) | Built-in and custom API keys, plus supported OpenAI OAuth logins |
| Codex CLI (`codex`) | OpenAI API key |
| Claude Code (`claude`) | Anthropic API key |
| Pi (`pi`) | OpenAI, Anthropic, OpenRouter, Groq, Mistral and DeepSeek API keys |

**Codex CLI:** Use the default file credential store. Contain creates a placeholder login atomically in `$CODEX_HOME/auth.json` (default `~/.codex/auth.json`), leaving existing files and symlinks untouched. A custom `CODEX_HOME` must support Linux `O_TMPFILE` and hard links, as the guest's ext4 disk does. This supports interactive sessions and `codex exec` without editing `config.toml`. The placeholder can remain on disk after disabling integration and has no value outside the proxy. Contain sets `CODEX_CA_CERTIFICATE` to the public image CA unless already configured. WebSocket upgrades are blocked; Codex must support HTTP fallback for the Responses API.

**Claude Code and Pi:** Contain sets the corresponding API key variables listed above to placeholders, leaving existing guest variables and credential files alone. Claude Code may ask you to approve `ANTHROPIC_API_KEY` on first use. Pi can use a saved login in preference to an environment variable. Choose a compatible provider and model, for example `pi --provider openai --model gpt-5.4`. Only OpenCode receives automatic setup for custom providers and OAuth.

Use `contain --plain` to repair a guest installation. Shared images still attempt setup for later joins. `--temporary` discards guest changes on exit; `--plain --temporary` skips client setup. The configured network and interception policies still apply.

#### OpenCode

When `opencode` is on the guest login shell's `PATH`, Contain uses V2's `auth import` to create synthetic accounts labeled `Host managed`. A fresh image needs one import for all providers. Contain preserves existing guest accounts and active selections. If another account is active for the same provider, use `opencode auth switch` to select `Host managed`. The proxy still uses the host's active account for approved requests.

At boot, Contain checks a small marker in the guest OpenCode data directory. Changing host accounts or sign-in methods, replacing the guest database or losing the marker triggers reconciliation. Token refreshes and joining a running image do not. To recover after manually deleting a placeholder inside OpenCode, remove `~/.local/share/opencode/.host-managed-auth` in the guest (or `$XDG_DATA_HOME/opencode/.host-managed-auth`) and restart the image. A temporary image discards its changes on exit.

V1 continues to receive placeholders through `OPENCODE_AUTH_CONTENT`. `OPENCODE_CONFIG_CONTENT` supplies custom provider base URLs and forces HTTP for OpenAI because the proxy cannot forward WebSocket upgrades. Guest configuration files remain in effect.

<details>
<summary>Permitted credential-bearing API requests</summary>

Built-in providers reject other operations with HTTP 403, including file access, stored-response retrieval, batch jobs and account management. Custom-provider paths outside the configured base path, ambiguous provider matches and encoded path aliases are rejected.

| Provider                              | POST paths                                                             | GET paths               |
| ------------------------------------- | ---------------------------------------------------------------------- | ----------------------- |
| OpenAI API key                        | `/v1/chat/completions`, `/v1/responses`, `/v1/responses/compact`       | `/v1/models`            |
| OpenRouter                            | `/api/v1/chat/completions`, `/api/v1/responses`, `/api/v1/messages`    | `/api/v1/models`, `/api/v1/models/user` |
| Anthropic API key                     | `/v1/messages`, `/v1/messages/count_tokens`                            | `/v1/models`            |
| Groq                                  | `/openai/v1/chat/completions`                                          | `/openai/v1/models`     |
| Mistral                               | `/v1/chat/completions`, `/v1/fim/completions`                          | `/v1/models`            |
| DeepSeek                              | `/chat/completions`, `/v1/chat/completions`                            | `/models`, `/v1/models` |
| ChatGPT token sharing (`api.openai.com`) | `/v1/responses`                                                     | `/v1/models`            |
| Legacy Codex OAuth (`chatgpt.com`)    | `/backend-api/codex/responses`, `/backend-api/codex/responses/compact` | None                    |

</details>

### HTTPS and OAuth behavior

Credential integration intercepts HTTPS for loaded providers, validates upstream TLS and request identity and supports HTTP/1.1, HTTP/2 and streaming. It never follows redirects with injected auth. Other HTTPS remains end-to-end encrypted; disabling credentials leaves HTTPS unchanged. Certificate pinning, incompatible trust stores, encrypted SNI and non-HTTP TLS cannot be used for injection.

Only the public per-image CA certificate (`Platform Trust Root CA`) is installed in the guest trust store and exposed through `NODE_EXTRA_CA_CERTS`. Its signing key stays on the host at the image's `network/ca/` directory. Guest tools with separate trust stores may need configuration.

OpenAI OAuth refresh happens on the host under the same destination policy. Allow the inference domain plus `auth.openai.com`. Failed refreshes fail the request; proxied requests are not replayed. Rotated tokens are saved in private `~/.local/contain/network/auth` before updating SQLite or `auth.json`. SQLite updates require the same account to remain active with its original credential value.

For `OPENCODE_AUTH_CONTENT`, keep supplying the original refresh token. Contain saves rotations across restarts without changing the parent environment. A different refresh token selects a separate login and cannot join a running VM even if the account is the same.

Images share a private rotation journal with up to 32 entries. After confirming writeback, Contain can reuse a superseded entry when host OpenCode refreshes the same account. Environment logins, pending writebacks and older entries without proof of writeback stay protected. If a refresh could exceed the entry count or the 1 MiB file limit, Contain refuses it before sending the refresh token. Stop all Contain sessions before removing entries for logins you no longer use.

Host OpenCode does not share Contain's refresh lock: avoid concurrent refreshes and restart Contain after changing accounts. Persistent `lock` files are not indicators of an active session.

## Image management

Images live in `~/.local/contain/images/<name>/`. Select one with `--image NAME` (`-i`), also available on create, resize, repair and clean. Names use ASCII letters/digits, hyphens and underscores, starting with a letter/digit. The old `machine.source` setting is ignored; move existing images into this managed layout.

Images require an initramfs whose `/init` prepares the guest agent. If Contain reports that the initramfs lacks initdc support, create a new image with `contain create`. Contain supplies the current agent at each boot without installing it on the guest disk.

```sh
contain create                       # default alpine image, 16 GiB
contain create --image chat --agents codex,pi
contain --image chat --run "codex --version"
contain create --image dev --size 16G --tools
contain --image dev --shell
contain list
contain resize --image dev --size 24G
contain repair --image dev
contain clean --image dev
contain remove dev                   # requires typing dev to confirm
```

| Command              | Behavior                                                                                                                                                                                                                                            |
| -------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `create`             | Download and install current stable Alpine; refuses an existing image directory. `--kernel lts` is general-purpose (default), `virt` VM-optimized and `stable` a newer kernel from Alpine edge for testing. The base system stays on stable Alpine. |
| `list`               | Show logical size, host allocation, versions and status. `ready` means required files exist, not that boot has been verified.                                                                                                                       |
| `resize --size SIZE` | Grow or shrink the offline filesystem and disk. Shrinking fails if data cannot fit. A failed operation may leave growth in place; retrying the same size still resizes the filesystem.                                                              |
| `repair`             | Apply filesystem repairs considered safe by `e2fsck`; review the log before using potentially destructive `--yes` repairs. Back up `disk.raw` first.                                                                                                |
| `clean`              | Clear known guest caches and reclaim unused host allocation without a VM, downloads or configuration.                                                                                                                                               |
| `remove NAME`        | Permanently delete the entire image directory, including disk, boot files and CA, after exact-name confirmation.                                                                                                                                    |

Creation always includes Bash, CA certificates and `iproute2`. `--tools` adds Python, Rust/Cargo, LLD (also available as `rust-lld`), C/C++ build tools, Git, shell utilities, ripgrep, `procps-ng`, `util-linux`, `pciutils`, `strace` and [Tap](https://github.com/coalaura/tap), which installs Go, PACE, Zig, Bun, builder, vet and ffwebp. Updating Contain does not install these tools in existing images. Disk sizes accept bytes or binary `K`, `M`, `G`, `T` suffixes, with a 512 MiB minimum and 4096-byte alignment; resize size is the new total, not an increment.

`--agents` accepts a comma-separated list with or without `--tools`: `opencode` (OpenCode via Tap's musl variant), `codex` (Codex CLI), `claude` (Claude Code from Anthropic's stable APK repository) and `pi` (Pi via Node.js and npm). Omit it to install no agents. Installation leaves the startup command unchanged and never copies host credentials into the image. Configure [credential integration](#credential-integration) separately for sessions.

**Create, resize and repair require an amd64 host, a CGO build of Contain and host/guest internet access. They use unrestricted provisioning/recovery networking, outside normal-session rules.** Resize/repair use an independent recovery environment and need neither session configuration nor working image boot files. List/remove also need no VM or configuration.

SMBIOS reports manufacturer `OEM`, product `W420`, family `Workstation` and version `1.0`. Contain leaves the serial number and SKU unspecified. Contain saves the system UUID in `system.uuid` beside `disk.raw` during installation or on the first normal boot without that file. Persistent, temporary, repair and resize boots reuse a valid UUID. Repair and resize use a transient UUID if the file is missing, invalid or unreadable, without modifying `system.uuid`. When copying an image, include `system.uuid` to keep the same identity or omit it to generate a new one on the copy's first boot.

### Cleanup and locking

`contain clean` clears `/tmp`, `/var/tmp`, `/var/cache/apk` and common caches under `/root` and immediate `/home` directories: `.cache/{go-build,pip,uv,yarn,opencode}`, `.npm/{_cacache,_logs,_npx}`, `.bun/install/cache` and `go/pkg/mod`. Installed tools, application databases and host workspaces are outside its targets. Cache paths containing symlinks are skipped; links inside caches are unlinked without following them. Caches may download or rebuild next session.

Cleanup requires cleanly unmounted, supported 4 KiB-block ext4, as created by Contain. It preserves disk capacity and directory permissions while reclaiming free allocation. After failed/interrupted deletion, run repair before reuse. Repair does not restore application databases or free space occupied by valid files; use cleanup or `contain --plain` for a full disk.

The image supervisor holds an exclusive image lock for the entire VM lifetime. Persistent sessions join that supervisor; maintenance and temporary VMs require exclusive access. Stop all sessions before maintenance. Files under `images/.locks/` are persistent OS lock handles: **never delete them to clear a busy image**. Older binaries and manually launched VMs do not participate in locking.

### Manual images

On Linux, run `./setup-deps.sh` then `./build-alpine.sh` from `alpine/`; optionally run `./prepare-vm.sh` to preinstall tools. Move the resulting `alpine/build/` directory into `~/.local/contain/images/<name>/`. Required files are `disk.raw`, `vmlinuz-virt` and `initramfs-virt`; these names are used for every kernel choice.

Persistent and temporary sessions require OpenVMM's ttrpc VM creation RPC. The guest needs Bash, an IPv6-capable `ip` and kernel support for TUN and virtio-vsock. Select `fuse` for guests with FUSE support and `/dev/fuse`, or `virtiofs` for guests with VirtIO-FS support.

Persistent sessions additionally require mount/PID/IPC/UTS/network namespaces, private devpts and recursive `mount_setattr` support. With `virtiofs`, they also require OpenVMM's PCIe device add/remove RPCs and guest PCIe hotplug for live mounts. The guest must expose `tag` and `device` entries under `/sys/fs/virtiofs/*/` and a writable `remove` file on the parent PCI device.

## Session lifecycle and logging

The first invocation starts an ephemeral, detached image supervisor and boots OpenVMM. Subsequent invocations automatically join through owner-restricted IPC. No frontend owns the VM. Workspace, mounts, command, terminal state and published ports are session-local; CPU, memory, kernel/disk, filesystem transport, network and DNS policies, credentials, snapshots and startup cleanup must match the running VM or joining fails.

Ctrl+C goes to the guest application in an interactive terminal. **Ctrl+Alt+X ends only that session**, as do command exit, terminal closure, frontend termination and unrecoverable terminal I/O failure. Redirected stdin EOF alone does not end the session; persistently blocked terminal output is treated as unavailable. The guest helper at `/run/initdc` runs as PID 1 in each persistent session's PID namespace. It reaps children and kills background processes before filesystems are unmounted. Alpine's own init remains unchanged.

Persistent VMs support up to 24 sessions and 24 live shares in total. Each workspace, additional mount, writable override, `/shared` and host-backed `/tmp` counts separately. VirtIO-FS waits for guest PCI removal before removing the host device and reusing its port. FUSE uses a separate authenticated VSOCK stream per share and closes the session's streams on teardown. An unexpected relay exit ends the affected session with an error identifying the mount. Unconfirmed device or worker cleanup reserves the affected slots until shutdown. Temporary FUSE VMs also support up to 24 live shares.

Persistent sessions allocate a PTY only when both stdin and stdout are terminals. Otherwise commands use ordinary pipes, receive actual stdin EOF, and retain separate stdout and stderr streams without terminal newline conversion. This supports pipelines, redirected files and binary data. Temporary mode retains its existing console-based execution.

Session transport uses bounded per-session queues and independent forwarding. Blocked input, slow output consumers or queue exhaustion terminate only the affected session; close and resize traffic bypass queued data. Unrecoverable corruption or disconnection of the shared VM transport initiates bounded VM-wide shutdown. This is operational isolation, not a CPU, memory, disk-I/O or shared-network resource quota.

When the last starting, active or closing session finishes, the supervisor refuses new joins and requests graceful VM shutdown, allowing **30 seconds before forced termination**. The last connected frontend waits for cleanup and receives shutdown failures. Windows Job Objects and Linux process lifetime protections remain in effect. The supervisor exits with the VM; no permanent service or session-attachment command is needed. Temporary mode retains its independent per-session supervisor.

Normal command/shell exit propagates its guest status, including Bash's `128 + signal` convention. Startup, transport, shutdown, missing-status and host cancellation failures return nonzero. A successful shortcut shutdown can return success without an interrupted-command status. Normal cleanup releases listeners, image locks and temporary exports; see [shutdown limitations](#shutdown-limitations) for failure cases.

### Inspecting and stopping sessions

`contain status [--image NAME]` shows the VM and session IDs, both uptimes, the image, mode, state, filesystem transport, host workspace and published ports. A plain session has no workspace. Temporary VMs have a single session with the same ID as the VM. Inspection uses the current user's supervisor sockets and never boots or joins a VM. Use the same host temporary directory as the running supervisor.

`contain stop SESSION` accepts a full session ID or a unique prefix. Use `contain stop --image NAME SESSION` to narrow the match. Other sessions keep running. `contain stop --image NAME` refuses new joins, closes all sessions and shuts down the VM. Stopping the last session also waits for VM shutdown. There is no implicit default target.

### Logs

`contain logs` lists saved IDs and log types, including completed runs. Use a full ID or a unique prefix from this list or `contain status`. VM diagnostics share a VM ID; each persistent terminal has its own session ID. Temporary terminal output is part of the VM console log.

```sh
contain logs 5d7493                             # terminal output by session ID
contain logs --tail 50 a3b8f1                   # VM console by VM ID
contain logs --type network -n 0 -f a3b8f1      # new network events only
contain logs --type health a3b8f1               # health events
contain logs --session 5d7493 --denied a3b8f1   # policy denials for one session in this VM
contain logs --failed -n 20 -f a3b8f1           # last 20 failures, then follow new ones
contain logs --denied --failed a3b8f1           # both outcomes across the VM
```

`--type vm|terminal|network|health` filters the list or selects a log. The default prints all retained output, previous file first. `--tail N` (`-n`) selects the last N matching lines across both files. `--follow` (`-f`) continues through rotation until interrupted with Ctrl+C. Terminal and console logs can contain sensitive output from guest programs.

Network filters imply `--type network` and require a VM ID. Use `contain status` to find the VM and session IDs. `--session` matches every session with that prefix; use the full ID to isolate one. `--denied` selects `DENY` events. `--failed` includes errors, drops, cancellations, unexpected disconnects, failed port connections and upstream HTTP 4xx/5xx replies. Combine both flags to see either outcome. For missing events, check the unfiltered VM network log for `LOG SUPPRESSED` counts.

- **DNS or IP denied:** Check `reason` against `machine.network.deny` first, including CNAMEs. With `default: deny`, allow the exact queried domain. If DNS succeeded but TCP was denied, check the IP rules and whether the [DNS grant](#dns) expired. Host addresses require `allow_loopback`; private and directly connected networks require `allow_lan`.
- **Credential endpoint denied:** Check the method and [approved endpoints](#credential-integration) for the selected provider. A credential refresh can also need its own DNS and IP access. An `HTTPS REPLY` with `status=403` means the upstream refused the request; `HTTPS DENY` means the gateway blocked it.
- **Connection or TLS failed:** Check `DNS` results and resolver connectivity first, then `TCP` for connection failures or timeouts. For a guest TLS handshake failure, check guest CA trust. For upstream certificate verification failures, check the destination hostname and certificate chain. HTTP status is visible only for intercepted traffic.

Files in `~/.local/contain/logs/`:

| File                             | Contents                                                                                                                                |
| -------------------------------- | --------------------------------------------------------------------------------------------------------------------------------------- |
| `contain-<vm>.log`               | VM, boot and guest console output, including shutdown after terminal loss.                                                              |
| `contain-network-<vm>.log`       | Gateway decisions, DNS, connection/HTTPS outcomes and failures. Excludes request headers, paths/queries, credentials and payloads.      |
| `contain-health-<vm>.log`        | JSON lifecycle events and guest memory, CPU, pressure, OOM and top-process diagnostics. Process arguments and environment are excluded. |
| `contain-terminal-<session>.log` | One persistent session's terminal output.                                                                                               |

On images using the serial console (`ttyS0`), session boots send kernel warnings and more severe messages to the VM log. Use `dmesg` inside the guest to see the full kernel ring buffer.

For session boots, Contain listens on a private socket before creating the VM. OpenVMM connects the boot console during creation. Contain accepts the connection before resuming the VM. The health log records `console_connected` with the device and setup duration (including VM creation), then `vm_started`. The `console_first_byte` and `console_login_prompt` events measure elapsed milliseconds from the resume request. A `console_login_timeout` after 90 seconds reports the number of bytes read. Zero means the console remained silent. A positive count means output arrived without a recognized login prompt. These events contain no console text.

Health is sampled every 10 seconds independently of guest networking. `health_stale` means no valid sample for 30 seconds; `health_recovered` marks resumed samples. Missing samples alone cannot identify whether the guest, VM, helper or host stalled. Correlate all three logs; memory pressure with rising OOM counts suggests exhaustion, while CPU/I/O pressure helps distinguish contention and storage stalls. Existing images receive diagnostics without rebuilding.

Each log retains a current `.log` and previous `.1.log`, rotating at `logs.max_size_mib`. Create/resize/repair logs use `contain-<command>-<session>.log` with a fixed 10 MiB limit. Completed-session logs remain on disk: rotation limits are **per session, not a global retention policy**.

## Security boundaries and limitations

- **Host files:** the workspace is writable by default. `--readonly` protects only that mount, not the guest disk or other mounts. Temporary disks do not undo writes to host shares; `--plain` omits session-local host mounts.
- **Session isolation:** persistent sessions have separate mount, PID, IPC, UTS and network namespaces, with private `/tmp`, `/run`, `/proc`, PTYs and any `/workspace` or `/projects` mounts. `XDG_RUNTIME_DIR` points to `/run/user/0` (mode `0700`) in the private `/run`.
- **Shared image:** sessions share the kernel, CPU, memory and writable system disk. Installed tools and persistent changes are immediately visible across sessions. Home directories, `~/.local/state`, `/var/tmp` and filesystem sockets in shared directories remain shared unless covered by an explicit mount. Device and capability restrictions cannot protect sessions from changes to shared system files. Use one image only for sessions in the same trust domain.
- **Secrets:** mounts and snapshots cannot expose known OpenCode, Codex, Claude Code or Pi credential stores, Anthropic profile credential directories, token-rotation files, CA keys or managed images, including their containing directories. Checks apply even when credentials are disabled and include `CODEX_HOME`, `CLAUDE_CONFIG_DIR`, `PI_CODING_AGENT_DIR` and `ANTHROPIC_CONFIG_DIR` overrides. Audit other shared files and remove credentials from old disks. Guest console output is logged and may contain secrets printed by tools.
- **Network authority:** allowed destinations, proxies, tunnels, host services and LAN access are capabilities available to guest code. Rules do not inspect content or prevent access to other services on an allowed IP. Publishing on wildcard addresses exposes services beyond localhost.
- **Credential authority:** keys and tokens stay on the host, but every guest process can use permitted operations and consume account quota. Custom-provider base paths grant broader access than built-in endpoint lists. Same-user host processes, OpenVMM and approved credential providers remain trusted.
- **Maintenance:** image creation and recovery bypass normal-session network policy. Filesystem repair cannot guarantee application-level consistency.

### Shutdown limitations

| Platform | Protection and limits                                                                                                                                                                                                                             |
| -------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Windows  | OpenVMM runs inside the console-independent supervisor, so its VM threads end with that process. The supervisor joins a kill-on-close Job. Launchers whose inherited Jobs prohibit breakaway are rejected; use a launcher that permits breakaway. |
| Linux    | OpenVMM runs inside the supervisor in a separate session, so its VM threads end with that process. Killing the whole login/user cgroup can also kill the supervisor.                                                                              |

A killed supervisor, host crash, power loss or unresponsive guest can prevent graceful shutdown and require `contain repair`. The OS releases process-owned sockets and locks but cannot run filesystem cleanup: temporary initramfs copies and Linux socket directories may remain. Remove known leftovers only after confirming the session and VM have stopped; do not remove image lock files. A killed frontend can leave a surviving terminal in raw mode. These safeguards apply to normal sessions, not provisioning/recovery commands.

## Graphical sessions

Use `contain --gui` to start an interactive shell with a private software-rendered X11 desktop. It skips `machine.command` like `--shell`. Use `--gui --run COMMAND` to start a specific command with the display available. The Windows viewer uses Direct3D 11 and a DXGI flip-model swap chain. It tries WARP if hardware device creation fails. Linux requires an X11 or XWayland display with XKB on the supervisor's desktop. The first request unpacks about 48 MiB of bundled Alpine software under the session's private `/run`. Existing images need no changes or package downloads. The desktop starts with no open windows.

Click **Terminal**, right-click the background or press Ctrl+Alt+T to launch xterm. Drag a title bar to move a window, drag its borders or corners to resize it, or double-click the title bar to toggle maximization. Click a taskbar entry to restore a minimized window. JWM manages windows inside the guest. The desktop starts at 1280×800 and follows the viewer’s usable area after a brief resize delay, up to 4096 pixels per axis. Both viewers draw at native resolution when the sizes match and fit the last frame to the window while resizing. If the server refuses a size or does not respond within five seconds, the viewer keeps scaling the desktop. Choosing a different size starts a new resize request.

The viewer draws the guest cursor locally when supported. Host keyboard layout changes apply to new key presses. Switching focus releases held keys and mouse buttons. Host system shortcuts such as Alt+Tab remain available. Use Alt+F3 to switch windows inside the guest, Alt+F10 to maximize, or Ctrl+Alt+T to open a terminal.

Run `contain gui [--image NAME] SESSION` with a unique ID prefix from `contain status` to open a desktop on a running persistent session. The session must use a supervisor from a build with GUI support. In an already running shell, use `export DISPLAY=:0` to launch graphical applications. Only one viewer can connect at a time. Closing its window preserves the desktop until the original command or shell exits. Temporary sessions support `--gui` at startup only.

The host and guest exchange framebuffer updates and keyboard and pointer events on a dedicated VSOCK stream. The viewer accepts CopyRect for window moves and raw pixels for repainted areas. TigerVNC can send up to 120 updates per second. Actual rates depend on the workload and display. TigerVNC listens on a session-local Unix socket. There is no TCP listener, host clipboard integration, GPU passthrough or native Wayland forwarding. Programs on the same display can observe one another's input. The desktop inherits the session's privileges, mounts and network policy.

## Experimental Vulkan and OpenGL

On Windows amd64, start a fresh VM with `contain --gpu --gui` for an X11 desktop or `contain --gpu --shell` for headless Vulkan. All sessions on that VM must use the same GPU setting. Stop an existing VM before switching modes. The guest kernel needs `virtio_gpu` and the Alpine runtime needs musl. Contain supplies Mesa Gfxstream, Zink and the test programs under `/run/gpu`. No guest packages need to be installed.

```sh
ls -l /dev/dri/renderD128
/run/gpu/bin/vulkaninfo --summary
/run/gpu/bin/gpu-fill
```

Check the adapter name and the 2 MiB readback. In the desktop terminal, also run the following tests.

```sh
/run/gpu/bin/glxinfo -B
/run/gpu/bin/vkcube --wsi xcb --c 300
/run/gpu/bin/glxgears -info
```

Look for Zink and the Gfxstream adapter in the OpenGL renderer string. A software renderer such as softpipe means the application did not use the GPU. The Vulkan cube should rotate for 300 frames. Close the gears window to finish.

Vulkan applications render through Gfxstream. Zink translates OpenGL to Vulkan. Mesa copies rendered frames to Xvnc through X11, and the viewer presents the resulting desktop. The desktop itself uses software rendering. The renderer selects one host Vulkan device and requires Win32 shared sections and Vulkan host memory import. It exposes a 256 MiB host-visible window. Direct device assignment and CUDA are unsupported.

Only enable this for trusted images and workloads. Gfxstream decodes guest commands inside the VM host process and calls the Windows graphics driver. All GPU sessions share this renderer. A renderer failure can terminate the VM.

## Building from source

Use Go 1.27.4 or newer, Rust 1.97.0, Bun and [builder](https://github.com/coalaura/builder). Native builds currently target Linux and Windows amd64. On a Linux build host, install a C/C++ toolchain, binutils (including objcopy), Clang/libclang, pkg-config and protoc; Windows cross-builds also require MinGW-w64 GCC and binutils. Linux native builds require Zig on PATH, matching builder's version (currently 0.17.1), so OpenVMM's C dependencies and the final Go link use the same GNU sysroot. Package the desktop with Docker (Linux containers), generate `guest/guest-agent` and compile the pinned OpenVMM library before linking Contain. Run the package step again when changing the desktop build scripts.

```sh
git submodule update --init native/openvmm
sh desktop/build.sh
go generate .
bun native/build.js linux
builder build go linux --cgo --dyn --gnu --compat --no-gen --output contain
```

For Windows amd64, cross-build from Linux with the POSIX-thread MinGW-w64 toolchain, CMake, Ninja, Bash, curl and Docker. After the desktop and guest generation steps, run:

```sh
rustup target add x86_64-pc-windows-gnu
sh native/gpu/guest.sh
bun native/build.js windows
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 CC=x86_64-w64-mingw32-gcc-posix go build -ldflags="-linkmode external -extldflags=-static" -o contain.exe .
```

The Windows build links Gfxstream statically. The guest GPU package is only transferred to VMs started with `--gpu`. CGO selects the embedded engine without an additional build tag. Non-CGO builds support commands that do not start a VM.

The `native/openvmm` submodule pins the upstream commit. To update it, select a newer passing commit from [OpenVMM CI](https://github.com/microsoft/openvmm/actions/workflows/openvmm-ci.yaml?query=is%3Asuccess+branch%3Amain), check it out in the submodule and stage the updated gitlink. `native/build.js` builds a disposable checkout under `.build/`, checks and applies `native/patches/*.patch` in filename order, and adds the bridge sources. It leaves the submodule pristine and reports the first incompatible patch. `bun native/build.js linux --prepare` checks source preparation without compiling Rust.
