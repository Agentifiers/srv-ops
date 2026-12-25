# srv-openbot: a microVM for every OpenBot thread

`srv-openbot` is a daemon on the Mac that runs OpenBot. It gives OpenBot
threads their own srv Firecracker microVM, so an agent works in a disposable
Linux machine and not on the Mac. It works for agents on omp, which run in the
VM entirely.
OpenBot knows nothing about VMs: it passes each omp process the identity of
its thread and sends this daemon its thread list. Which agents get a VM is
decided here, in `config.toml`. The default is none.

```
OpenBot ── thread list ──────────────> srv-openbot ──ssh SRV_FRONT_HOST new/start/stop/delete ob-…
   │                                      ^     │
   │                                      │     └─ssh root@ob-…: workspace and omp setup
   └─ srv-openbot acp -- omp acp ──ensure─┘
              │        + leases
              └─ssh root@ob-…: omp acp, whole ─────────────> VM ob-<16 hex> (/workspace)
                 reverse forwards: model API, MCP servers, services
```

If a thread belongs in a VM and the VM or the daemon is not available, its omp
fails. It never falls back to the Mac.

## Components

| Piece | Where |
|---|---|
| Daemon and CLI | `cmd/srv-openbot` → `~/.local/bin/srv-openbot` |
| omp bridge | `srv-openbot acp`: connects OpenBot to omp in the VM |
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

It also needs the Mac's `~/.omp/agent/models.yml` with the provider
`model_provider`, CLIProxyAPI at `model_upstream` and its key in
`model_key_file`.

Then set these in OpenBot's environment and restart it:

```sh
OPENBOT_SANDBOX_SOCKET=$HOME/.local/state/srv-openbot/api.sock
OPENBOT_SANDBOX_ACP=$HOME/.local/bin/srv-openbot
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
   root in `/workspace`. If it fails, the thread reports the end of its
   output and the next attempt runs it again in the same VM, so write it to
   tolerate a second run.

Every VM, spares included, also gets the omp release `omp_version` in
`/usr/local/bin/omp`. It is downloaded from GitHub (about 390 MB, 5 seconds) and
used only if its checksum is `omp_sha256`. After a change of both keys, a VM
gets the new release on its next use. If the download fails, so does the first
use; the next one tries again.

### Branched threads

A thread branched off another one starts with a copy of that thread's
`/workspace`, uncommitted changes and `.git` included. The daemon waits up to 2
minutes for the source thread to be idle, starts its VM if it is stopped (and
stops it again afterwards), copies the files, runs `setup_script`, and creates
`openbot/<id>` if `/workspace` is a git repository.

**Only `/workspace` is copied.** Packages, services and files elsewhere in the
source VM come back only if `setup_script` installs them. omp's sessions are
outside `/workspace` too, so omp does not have the source thread's session.

If the copy fails, the thread fails with the reason, and the next
attempt starts over with an empty `/workspace` and a new copy. A branch never
silently starts empty: for the same reason a thread with no VM yet waits up to
15 seconds for OpenBot's thread list to include it, then fails.

## omp agents

For an agent on omp, OpenBot runs `srv-openbot acp -- /path/to/omp acp` in
place of `/path/to/omp acp`, one process per session. If the thread runs on the
Mac, that process becomes the command. Otherwise it starts omp in the VM, with
the same arguments and in `/workspace`, and passes the ACP messages through.
omp, its tools and its sessions (`~/.omp` in the VM) are then all in the VM.

The VM gets what it needs from the Mac over that one SSH connection, on loopback
ports that end with it:

- **Models.** omp's calls go through the bridge to `model_upstream`. The bridge
  adds the key, which never enters the VM. It passes only the calls omp needs
  (`POST /v1/messages`, `/v1/messages/count_tokens`, `/v1/responses`,
  `/v1/responses/compact`, `/v1/chat/completions` and `GET /v1/models`), because
  CLIProxyAPI serves its management API on the same port. omp's `models.yml` is
  written for each session from the Mac's, with the provider `model_provider`
  only, so the model ids are the same. No other omp setting of the Mac is
  copied.
- **MCP servers.** The http and sse servers OpenBot passes, which must be on a
  loopback address of the Mac. Their real URL and headers, tokens included, stay
  with the bridge. **They run on the Mac**, so what such a tool does, it does
  there. An http server is reachable at its one address, an sse server at every
  path of its port. A session with a command-line (stdio) server or a remote URL
  is refused. A remote server that OpenBot signed in to in the browser is fine:
  OpenBot serves it on loopback itself.
- **Its 1Password vault.** Everything in the one vault the config gives the agent
  (see [Vaults](#vaults-one-1password-vault-per-agent)).
- **Files.** They appear in the VM at the same paths as on the Mac:
  - The directories in `OPENBOT_SANDBOX_LOCAL_READ_ROOTS`, this agent's files and
    skills, are copied whole before a session opens and before each prompt. Only
    what changed is sent.
  - The directories in `OPENBOT_SANDBOX_SHARED_READ_ROOTS` hold the files of all
    agents. A file or directory directly in one of them is copied only when a
    message to omp names its path, as plain text or as a `file://` URI. Nothing
    else in them reaches the VM, not even a name.
  - A path in either that an MCP tool names in its result, such as a new
    screenshot, is copied before omp gets the result. If that fails, omp gets the
    result without the file, and the reason is on the bridge's stderr.

  Symlinks that lead out of what is copied are left out. A file deleted on the
  Mac stays in the VM. A name is all it takes to get a shared file, and an MCP
  tool that repeats its input can supply one, so those names must be hard to
  guess, as OpenBot's transfer ids are.

None of OpenBot's environment variables reach the VM, nor do agent variables set
in OpenBot. omp there cannot ask for the Mac's files or terminals over ACP.

The bridge holds a lease only while a request, such as a prompt, is running. Work
that omp goes on with after its answer does not keep the VM up past
`idle_timeout`. When an idle VM stops, the bridge exits; OpenBot then starts a
new one, which starts the VM and resumes the session from its disk.

When a bridge ends, even by SIGKILL, omp in the VM ends within seconds. If the
Mac sleeps or loses its network, it ends after 45 seconds. Servers an agent
started stay up. Several bridges can use one VM at once.

## Lifecycle

| Event | VM |
|---|---|
| First omp session of a thread | created, or taken from the warm pool, and prepared |
| omp works (its bridge holds a lease) | never stopped or deleted by the daemon |
| No lease and no use for `idle_timeout` | stopped; the disk is kept |
| Next use | started again (about 12 s) |
| Thread archived | stopped once its lease ends; the disk is kept |
| Thread deleted in OpenBot | deleted after `retention`, unless it comes back first |
| Agent deleted in OpenBot | all its VMs deleted within two minutes, with everything in them |
| Preparation failed, unused for `idle_timeout` | deleted |
| `srv-openbot stop ID` / `delete ID` | stopped / deleted now, even while leased |

A VM shared by an agent's threads counts as archived or gone only when all
threads that use it are. Leases expire by themselves if their holder crashes, and
survive a restart of the daemon. If OpenBot reports no threads at all, as after a
lost profile or the deletion of the last agent, every VM is kept for `retention`.

srv-front chooses the host of a new VM: the one with the most free memory, then
the most free disk. A host with more memory than the others can get every VM.

At `max_running` running VMs, spares give way first; after that, new VMs and
starts fail until one stops.

## Operate

```sh
srv-openbot status           # sandboxes, their threads and state
srv-openbot stop ob-…        # keeps the disk; the next message starts it again
srv-openbot delete ob-…      # deletes VM and disk
srv-openbot vaults           # each agent's 1Password vault, and whether it can be read
launchctl kickstart -k gui/$(id -u)/srv-openbot   # restart, e.g. after a config change
tail -f ~/Library/Logs/srv-openbot.log
```

**Terminal.** `ssh root@<vm>` from any tailnet device your policy allows
(Tailscale SSH, no keys). The VM must be running; its files are in
`/workspace`. A terminal is no lease, so the VM can stop under it once the agent
has been idle for `idle_timeout`. omp started there has no models: they exist
only for the omp a bridge runs.

**Previews.** A server in the VM that listens on `0.0.0.0` is at
`http://<vm>:<port>` on the tailnet.

**Browser.** Agents drive the VM's headless Chromium with `agent-browser`. To
watch it live, or take over, tunnel its dashboard and open
<http://localhost:4848>:

```sh
ssh root@<vm> agent-browser dashboard start
ssh -N -L 4848:127.0.0.1:4848 root@<vm>
```

## Vaults: one 1Password vault per agent

An agent can read everything in the vault that the config gives it, and nothing in
any other. What you put in the vault is what the agent has.

```
omp in the VM ─ $VAULT_URL/items/… ─> bridge on the Mac ─ with the token ─> 1Password Connect
```

The Connect token stays on the Mac. The bridge adds the agent's vault to each
request itself, so a VM cannot name another one, and it passes only reads. Connect
is a server on the tailnet; nothing in this repo installs it, and only the Mac
talks to it.

### Set up

1. **1Password.** Create a vault for each agent, and a Connect token that can read
   those vaults and no others.
2. **Token.** Save it on the Mac. This asks for it without showing it:

   ```sh
   (umask 077; read -rs "t?Connect token: "; printf %s "$t" >~/.config/srv-openbot/connect-token)
   ```

3. **Mapping.** In `~/.config/srv-openbot/config.toml`:

   ```toml
   connect_url = "https://opconnect.<tailnet>.ts.net"   # above every [section]

   # Lex
   [agents."agent-…"]
   vault = "Bot - Lex"
   ```

   `srv-openbot status` shows the agents' ids. A vault is given by name, or by id if
   two have the same name.
4. **Check.** `srv-openbot vaults` lists each agent with its vault and says whether
   it can be read. It never shows what is in it.

omp gets `VAULT_URL` and a note in the system prompt that explains it: `GET /items`
lists the items, `/items/ID` is one with its values, and
`/items/ID/files/FILE_ID/content` is a file. A changed item counts from the next
read. A changed mapping applies to an agent's next bridge: stop its VM with
`srv-openbot stop`, or restart OpenBot. If Connect is down, reads fail with the
reason and the rest of the session works.

### What to know

- **The agent sees the values.** They can end up in its VM, in the chat and with the
  model's provider, and a web page or a file that misleads the agent can make it send
  them elsewhere. Put in a vault only what that agent may lose, with as few
  permissions as possible.
- **Agents can ask each other.** One can message another that has the item.
- **An agent cannot write to its vault.**

## Automation: OpenBot's schedules and workflows, and scripts

Agents automate with what OpenBot has; there is no other job runner.

| Need | Use |
|---|---|
| Work at a time, or on an event from outside | a routine; the agent creates it when asked |
| Several steps, agents, conditions or approvals | a workflow |
| The same steps every time | a script in `/workspace` that the routine tells the agent to run |

- **Everything runs only while the Mac and OpenBot do.** A routine starts a stopped
  VM. Each run is a turn of the agent's model.
- **Workflows need a person.** An agent can edit or run one only in a turn that a
  person started.
- **A routine's check script does not work for an agent in a VM.** OpenBot looks for
  it in the agent's folder on the Mac and runs it there. Let the script in the VM
  decide whether there is anything to do.
- **Keep scripts in git.** Deleting the agent deletes its VM, and a thread with its
  own VM has its own `/workspace`.
- **OpenBot's saved API keys do not reach a VM.** Put them in the agent's vault.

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
- **"omp has checksum …"**: the release is not the one `omp_sha256` names. Check
  both keys against the release page before you change them.
- **"the connection to the VM ended"** from the bridge: the VM stopped or the
  network failed. The next message starts a new bridge.
- **"MCP server … is not on a loopback address of the host"**: a remote MCP
  server that OpenBot is not signed in to, or that has an `Authorization` header.
  Turn it off, remove the header, sign in through the browser and turn it on.

Do not `migrate` an `ob-*` VM to another host: its record names the host it was
created on.

## Limitation: only agents on omp use a VM

A `mode` has an effect only on agents that run on omp, a custom agent in OpenBot
whose command is `omp`. **An agent on Claude Code, Codex, Pi or another provider
runs its tools on the Mac**, whatever its `mode` says, also after a switch to a
backup model. MCP servers and OpenBot's own tools run on the Mac for every agent;
an OpenBot tool that takes a file path reads the Mac's file.

## Limitation: the network between sandboxes depends on the tailnet policy

A VM isolates an agent from the Mac's files and processes. What it can reach on
the tailnet is up to the tailnet policy. srv gives every guest the same
host-wide Tailscale tag (`SRV_GUEST_AUTH_TAGS` in `/etc/srv/srv.env`, `tag:gha`
today), which these VMs share with the CI runners. srv cannot tag VMs one by
one; at most it picks the tag by the login that created them
(`SRV_GUEST_USER_AUTH_TAGS`).

The policy now lets `tag:gha` reach neither other guests nor the Mac, except the
Mac's ports 9997 (GARM) and 9092 (Bazel cache), which CI needs. srv-openbot does
not check this: with an allow-all grant, sandboxes could reach each other and
the Mac's tailnet ports again. Keep the rules that let you reach `tag:gha`, by
SSH as `root` and on preview ports. Sandboxes can reach the internet.
