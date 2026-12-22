# srv-openbot: a microVM for every OpenBot thread

`srv-openbot` is a daemon on the Mac that runs OpenBot. It gives OpenBot
threads their own srv Firecracker microVM, so an agent's file and shell tools
work in a disposable Linux machine and not on the Mac. OpenBot knows nothing
about VMs: it passes each Pi process the identity of its thread and sends this
daemon its thread list. Which agents get a VM is decided here, in
`config.toml`. The default is none.

```
OpenBot ── thread list ──────────────> srv-openbot ──ssh SRV_FRONT_HOST new/start/stop/delete ob-…
   │                                      ^     │
   └─ pi --extension pi-extension ─ensure─┘     └─ssh root@ob-…: workspace setup
              │        + leases
              └─ssh root@ob-…: every file and shell tool ──> VM ob-<16 hex> (/workspace)
```

If a thread belongs in a VM and the VM or the daemon is not available, its
tools fail. They never fall back to the Mac.

## Components

| Piece | Where |
|---|---|
| Daemon and CLI | `cmd/srv-openbot` → `~/.local/bin/srv-openbot` |
| Pi extension | `pi-extension/`: runs Pi's tools in the VM |
| srv client | `../pkg/srv`, shared with `../srv-gha/garm-provider-srv` |
| Config | `config.toml.example` → `~/.config/srv-openbot/config.toml` |
| State | `~/.local/state/srv-openbot` (0700): `ob-*.json`, one record per sandbox; `lock`, held while the daemon runs |
| Socket | `~/.local/state/srv-openbot/api.sock` (0600): HTTP with JSON bodies |
| Log | `~/Library/Logs/srv-openbot.log` |
| launchd | LaunchAgent `gui/<uid>/srv-openbot`, plist `launchd/srv-openbot.plist` |

It is a LaunchAgent of the user who runs OpenBot, not a role account like GARM,
because that user must reach the socket. It runs while that user is logged in.

## Install

The user needs non-interactive SSH to `srv_host` with its host key in
`~/.ssh/known_hosts` (run `ssh srv-front list` once), an srv login that may
create VMs, and Tailscale SSH to `root@ob-*`.

```sh
go build -trimpath -o srv-openbot ./cmd/srv-openbot
./install-macos.sh
```

The build needs `../pkg/srv` from the same checkout. The first run writes the
config from `../site.env` (`SRV_FRONT_HOST`, `SRV_OPENBOT_IMAGE`). To upgrade,
build and run it again: config and records are kept, and VMs keep running.

Then set these in OpenBot's environment and restart it:

```sh
OPENBOT_SANDBOX_SOCKET=$HOME/.local/state/srv-openbot/api.sock
OPENBOT_SANDBOX_EXTENSION=/path/to/srv-ops/srv-openbot/pi-extension/index.ts
```

## Config

`config.toml.example` lists every key with its default. Unknown keys are
rejected. Restart the daemon after a change.

| `mode` | Main thread | Other threads |
|---|---|---|
| `local` (default) | the Mac | the Mac |
| `agent` | the agent's VM | the agent's VM |
| `thread` | its own VM | their own VMs |
| `hybrid` | the agent's VM | their own VMs |

A new mode applies to the next `ensure`. VMs it no longer uses keep their
disk; they stop when idle and go when their thread does, or with
`srv-openbot delete`. New sizes apply to new VMs only.

A new VM is prepared once, in this order:

1. `/workspace` is created.
2. With `repo`, the repository is cloned there, `base_ref` is checked out and
   the branch `openbot/<id>` is created. `<id>` is the first 8 characters of
   the thread's UUID, or of the agent's for a shared VM. The clone runs in the
   VM without credentials and never prompts, so a private repository needs a
   URL or an image that carries them.
3. `setup_script`, a file on the Mac, is copied to the VM and run by `bash` as
   root in `/workspace`. If it fails, the thread's tools report the end of its
   output and the next attempt runs it again in the same VM, so write it to
   tolerate a second run.

### Branched threads

A thread branched off another one starts with a copy of that thread's
`/workspace`, uncommitted changes and `.git` included. The daemon waits up to 2
minutes for the source thread to be idle, starts its VM if it is stopped (and
stops it again afterwards), copies the files, runs `setup_script`, and creates
`openbot/<id>` if `/workspace` is a git repository.

**Only `/workspace` is copied.** Packages, services and files elsewhere in the
source VM come back only if `setup_script` installs them.

If the copy fails, the thread's tools fail with the reason, and the next
attempt starts over with an empty `/workspace` and a new copy. A branch never
silently starts empty: for the same reason a thread with no VM yet waits up to
15 seconds for OpenBot's thread list to include it, then fails.

## Lifecycle

| Event | VM |
|---|---|
| First tool use in a thread | created, or taken from the warm pool, and prepared |
| Pi works (it holds a lease) | never stopped or deleted by the daemon |
| No lease and no use for `idle_timeout` | stopped; the disk is kept |
| Next use | started again (about 12 s) |
| Thread archived | stopped once its lease ends; the disk is kept |
| Thread gone from OpenBot | deleted after `retention`, unless it comes back first |
| Preparation failed, unused for `idle_timeout` | deleted |
| `srv-openbot stop ID` / `delete ID` | stopped / deleted now, even while leased |

A VM shared by an agent's threads counts as archived or gone only when all
threads that use it are. Leases expire by themselves if Pi crashes, and
survive a restart of the daemon.

At `max_running` running VMs, spares give way first; after that, new VMs and
starts fail until one stops.

## Operate

```sh
srv-openbot status           # sandboxes, their threads and state
srv-openbot stop ob-…        # keeps the disk; the next tool use starts it again
srv-openbot delete ob-…      # deletes VM and disk
launchctl kickstart -k gui/$(id -u)/srv-openbot   # restart, e.g. after a config change
tail -f ~/Library/Logs/srv-openbot.log
```

**Terminal.** `ssh root@<vm>` from any tailnet device your policy allows
(Tailscale SSH, no keys). The VM must be running; its files are in
`/workspace`. A terminal is no lease, so the VM can stop under it once Pi has
been idle for `idle_timeout`.

**Previews.** A server in the VM that listens on `0.0.0.0` is at
`http://<vm>:<port>` on the tailnet.

**Browser.** Agents drive the VM's headless Chromium with `agent-browser`. To
watch it live, or take over, tunnel its dashboard and open
<http://localhost:4848>:

```sh
ssh root@<vm> agent-browser dashboard start
ssh -N -L 4848:127.0.0.1:4848 root@<vm>
```

## Recovery

- **The daemon died or the Mac restarted.** Nothing to do. On start it compares
  its records with `srv list`, finishes interrupted creates, stops and deletes,
  and corrects states that changed meanwhile.
- **A backend is unreachable.** Records and VMs stay as they are. VMs on the
  other hosts keep working, because records name their host. New VMs fail until
  every host answers: until then srv-front cannot say where a new VM landed.
  A VM created meanwhile stays registered and is deleted once it can be.
- **"The VM no longer exists in srv".** Someone deleted it, and its workspace
  with it. Run `srv-openbot delete ID` to let the thread start over with an
  empty workspace.
- **"The source sandbox no longer exists"** for a branched thread: the same.
- **The state directory is lost.** The daemon never touches a VM it has no
  record of, so the `ob-*` VMs in `ssh srv-front list` are yours to delete.
  Back up `~/.local/state/srv-openbot` to avoid that.
- **`another srv-openbot is using …`** in the log: a second daemon is running,
  usually a `srv-openbot serve` started by hand.

Do not `migrate` an `ob-*` VM to another host: its record names the host it was
created on.

## Limitation: only Pi's own tools run in the VM

A `mode` has an effect only on agents whose OpenBot provider runs on Pi (Pi,
Inception, DeepSeek, OpenRouter). **An agent on Claude Code, Codex or another
provider still runs its tools on the Mac**, whatever its `mode` says, also after
a switch to a backup model. MCP servers and OpenBot's own tools run on the Mac
for every agent; an OpenBot tool that takes a file path reads the Mac's file.

## Limitation: sandboxes are not isolated from each other

A VM isolates an agent from the Mac's files and processes, not from the
network. srv gives every guest the same host-wide Tailscale tag
(`SRV_GUEST_AUTH_TAGS` in `/etc/srv/srv.env`, `tag:gha` today), which these VMs
share with the CI runners. srv cannot tag VMs one by one; at most it picks the
tag by the login that created them (`SRV_GUEST_USER_AUTH_TAGS`). Under the
tailnet's default allow-all grant, a sandbox can reach every other sandbox, the
CI runners and the rest of the tailnet, the Mac's tailnet ports included. Changing that needs
a tailnet policy change (`../srv-gha/README.md`, "Tailscale policy"): grants
that no longer allow `tag:gha` to reach `tag:gha` or your own devices. Keep the
rules that let you reach `tag:gha`, by SSH as `root` and on preview ports.
