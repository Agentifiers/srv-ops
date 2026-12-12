# srv-omb

Self-hosted AI agents. [OpenMausBot](https://www.openmausbot.com) runs on
winstons-mac-mini, its bots think through CLIProxyAPI (Kimi K3.1 Pro by
default), and their desktops run on srv microVMs that `srv-front` placed on the
omarchy backends. Two MCP servers run beside it: [Kody](https://kody.codes)
(kody-celld) for memory, secrets, packages and jobs, and
[Executor](https://executor.sh) for integrations. Both are plain MCP servers, so
the bots' memory and credentials move with you if OpenMausBot is ever swapped
for another agent.

```mermaid
flowchart LR
  subgraph mini[winstons-mac-mini]
    omb[OpenMausBot :8799<br/>Claude Code engines]
    proxy[CLIProxyAPI :8318]
    kody[Kody :8090]
    exec[Executor :4400]
  end
  ts[tailscale serve :8455 :8456 :4443] --> omb & kody & exec
  omb -- Anthropic Messages --> proxy
  proxy --> morph[Morph: Kimi K3.1 Pro] & subs[Claude / Codex accounts]
  omb -- MCP --> kody & exec
  omb -- "docker -H ssh://" --> d1[omb-desktops-1] & d2[omb-desktops-2]
  d1 -.- o2[omarchy-2]
  d2 -.- o1[omarchy-1]
```

| Piece | What |
|---|---|
| `provision-desktop-hosts.sh`, `guest/` | Creates or repairs the desktop hosts (`OMB_DESKTOP_HOSTS`): srv VMs from srv's default arch image, with Docker running and `guest/omb-egress.nft`, an SSH alias each in `~/.ssh/srv-omb.conf` and their host keys recorded. |
| `install.sh`, `launchd/`, `mcp.compose.yaml.example` | Installs or updates OpenMausBot (npm `openmausbot@OMB_VERSION` in `~/.local/share/srv-ops/omb/<version>`, LaunchAgent `com.openmausbot.serve`, data in `~/.openmausbot`), its engines, MCP servers and desktop hosts, Kody and Executor (Docker, `~/.local/share/srv-ops/agents/mcp`), and `tailscale serve`. |

Settings are in `site.env` ("Agents" block); the Mac has its own `site.env`
(a copy of omarchy-1's plus `AGENTS_TS_NAME=winstons-mac-mini`).

## Install

On winstons-mac-mini, as `winston` (Node.js 24 or newer and Claude Code's
`claude` installed, and a CLIProxyAPI client key in
`~/.config/cliproxyapi/omb-key`):

```sh
srv-omb/provision-desktop-hosts.sh   # ~30 s for two new VMs
srv-omb/install.sh
```

| Service | Tailnet URL | Loopback |
|---|---|---|
| OpenMausBot | `https://winstons-mac-mini.<tailnet>:8455` | `:8799` (webhooks `:8800`) |
| Kody | `https://winstons-mac-mini.<tailnet>:8456/mcp` | `:8090` |
| Executor | `https://winstons-mac-mini.<tailnet>:4443/mcp` | `:4400` |

Both scripts are safe to re-run. `install.sh` keeps OpenMausBot's bots, chats
and sign-ins; it rewrites only the settings below. It fails unless all three
services answer on their tailnet URLs.

The LaunchAgent runs while `winston` is logged in, like the other agents on
this Mac; after a reboot OpenMausBot starts at login.

## First start

1. **Pair:** run the `pair` command `install.sh` prints (a code that works once,
   for 10 minutes), then open the link in a browser or paste it into the
   OpenMausBot app (**＋ → Connect to another computer**). The server serves its
   own web UI.
2. **Kody:** open the Kody URL and choose **Set up Kody** with the admin token from
   `docker compose -f ~/.local/share/srv-ops/agents/mcp/compose.yaml exec kody cat /data/kody.env`.
3. **Executor:** open the Executor URL and create the administrator. There is no
   setup secret, so do this right away.
4. **Connect them:** both are already OpenMausBot MCP servers (`kody`,
   `executor`) for every bot. In **Plugins → MCP servers**, sign in to each
   once; a server stays out of bots' turns until someone has.
5. **Memory in Kody:** for memory that moves with you, tell the bots (or a bot
   default) to keep memories, secrets and scheduled jobs in Kody. Kody sends a
   stored secret only to hosts an admin approved
   (`POST /admin/users/<id>/secret-hosts`).

## Models

Bots run Claude Code, pointed at CLIProxyAPI (`../host/cliproxyapi`) with
OpenMausBot's own client key. The proxy translates Anthropic Messages for every
model it serves, so two custom endpoints cover all of them:

| Engine | Models |
|---|---|
| Kimi + Claude (CLIProxyAPI) | `kimi-k3.1-pro` (default for new bots; Morph, unlimited plan), `claude-opus-5-5`, `claude-sonnet-5-5`, `claude-haiku-5-5` |
| GPT (CLIProxyAPI) | `gpt-6.2-sol`, `gpt-6-luna` |

Each bot picks its model in its settings. The Claude and GPT models share their
accounts with Amp and omp, so bots that use them spend the same rate limits
(`../host/cliproxyapi/README.md`, "Rate limits and cooldowns"). To revoke the
key, delete its line from the proxy's config (it reloads live). Change the
models in site.env (`OMB_*_MODEL`) and re-run `install.sh`.

## Desktops

- **Where:** every new bot works in a desktop container of its own on the
  default desktop host, `omb-desktops-1`. A bot's **Where … works** picker moves
  it to another one (the other names in `OMB_DESKTOP_HOSTS`); OpenMausBot does
  not spread bots by itself. The first bot on a host builds the desktop image
  there (about a minute).
- **Shape:** each host is 16 vCPU, 64 GiB, 200 GB (`OMB_DESKTOP_HOST_*`); each
  container defaults to 2 CPUs and 4 GiB (Settings → AI → Other services →
  Self-hosted VPS). A container stops after 8 idle hours and keeps its files;
  OpenMausBot never removes one by itself.
- **Isolation:** the containers drop most capabilities and publish no ports;
  **Take control** goes through an SSH tunnel. `guest/omb-egress.nft` keeps them
  off the LAN, the tailnet, the srv host, MMDS, each other and the VM, and lets
  them reach the internet and DNS. The VMs join the tailnet with srv's guest tag
  (`tag:gha`) and are managed as root over Tailscale SSH.
- **More hosts:** add a name to `OMB_DESKTOP_HOSTS` and run both scripts.
  srv-front places it on whichever backend has room, including omarchy-3 once
  it is behind srv-front. Remove a host only after its bots moved off it.

## Upgrading

Change `OMB_VERSION` in the Mac's `site.env` and re-run `install.sh`; the new
release installs beside the old one. Kody and Executor: change `KODY_IMAGE` /
`EXECUTOR_IMAGE` and re-run `install.sh`.

## Backups and secrets

Back up `~/.openmausbot` with the server stopped
(`launchctl bootout gui/$(id -u)/com.openmausbot.serve`): it holds the bots,
chats, the CLIProxyAPI key in its engine settings and the MCP sign-ins
(`mcp-oauth.json`). Back up the `agents-mcp_kody-data` (holds `kody.env`: admin
token and master key) and `agents-mcp_executor-data` volumes. The bots' desktop
files live in their containers on the desktop hosts:
`ssh srv-front backup create omb-desktops-1` covers a whole desktop host. None of these are in
the repo.
