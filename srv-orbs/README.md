# srv-orbs: Amp self-hosted orbs on srv

This uses upstream srv's native orb support, documented in
`docs/examples/amp-orbs.md` of the srv checkout (`$SRV_SRC_DIR` in `site.env`):

- **Dispatcher:** `srv-orb-dispatch`.
- **Bootstrap:** the provider passes Amp's token to the guest over a host-only
  vsock channel, not guest SSH.
- **Snapshots:** project snapshots are supported.

The main addition is **Tailscale in every orb**. Without it, phones and
other tailnet devices couldn't reach dev servers directly. Each orb joins as a
temporary node tagged `ORB_TAILSCALE_TAGS` (default `tag:amp-orb`) named
`amp-<thread-id>`, using Amp's workload identity
([Amp docs](https://ampcode.com/docs/orbs/customizing#use-tailscale)).
No Tailscale key lives on the host or in the image.

All settings named below are variables in the repo's `site.env` (copy
`site.env.example`); the scripts read it through `common/site-env.sh`.

The image also adds Google Chrome stable as `google-chrome`, which Amp's
Desktop launches (Arch only packages Chromium), and `xvfb-run` for headed
browser tests outside the Desktop. `chromium` and `chromedriver` come from the
base, as does `agent-browser`; the build copies its skill to
`/home/user/.config/agents/skills/` (the base installs it for root only, but
Amp runs as `user`) and fails if `agent-browser doctor` cannot launch Chrome.

Every orb also gets [pstack](agents/pstack/README.md) (MIT, Lauren Tan) as
user skills in `~/.config/agents/skills/pstack`, so no repository needs to
vendor it.

```
Amp ──jobs──> amp orb provider (LaunchDaemon srv-orbs on winstons-mac-mini, user _srvorbs)
                └─ srv-orb-dispatch ──ssh $SRV_FRONT_HOST orb new/start/stop/delete-proof──> srv-front ──> srv backend
                                     └─ vsock bootstrap ──> guest: amp orb bootstrap
guest boot ──> amp-orb-tailscale.service: amp orb id-token → tailscale up (ephemeral, $ORB_TAILSCALE_TAGS, --ssh)
```

## Files

| Repo | Installed to |
|---|---|
| `build-image.sh` | Layer build. It turns `$SRV_IMAGES_DIR/$ORB_IMAGE-base` into `$SRV_IMAGES_DIR/$ORB_IMAGE` (`ORB_IMAGE` defaults to `amp-orb`). |
| `guest/amp-orb-tailscale{,.service}`, `guest/tailscaled-mem-state.conf` | Baked into the image by `build-image.sh`. |
| `guest/amp-orb-tailscale.env.example` | Template for `/etc/amp-orb-tailscale.env` in the image; `build-image.sh` renders it from `site.env` (`AMP_WORKSPACE_ID`, `ORB_TAILSCALE_*`). |
| `guest/agent-desktop`, `guest/agent-desktop-orb.md` | `/usr/local/bin/agent-desktop` (runs the CLI from `/opt/agent-desktop` inside the Desktop session) and the orb section appended to the `agent-desktop` skill. See [Desktop and computer use](#desktop-and-computer-use). |
| `guest/labwc-{environment,autostart}`, `guest/amp-desktop-accessibility.conf` | `/etc/xdg/labwc/{environment,autostart}` and `/etc/systemd/system/run-.service.d/amp-desktop-accessibility.conf`: accessibility for the Desktop session and the apps Amp launches in it. |
| `../common/install-google-chrome.sh` | Run by both image builds; installs Google Chrome stable from Google's Debian repository after checking its SHA256. |
| `agents/` | `/home/user/.config/agents/` (owned by `user`): pstack's generated skills, its Amp adapter `pstack/amp.md`, and `pstack/sync.ts` to regenerate them. |
| `install.sh` | `render [DIR]` writes, `install` installs the providers' host files below (and the mobile provider's, see `mobile/README.md`), rendered from `site.env`. Existing env files keep their `AMP_ORB_PROVIDER_TOKEN` line. Nothing is enabled or restarted. |
| `srv-orbs.env.example` | Template for `/etc/srv-orbs.env` (root, 0600): `SRV_FRONT_HOST`, `ORB_IMAGE`, the per-orb shape `ORB_CPUS` / `ORB_RAM` / `ORB_DISK` and `ORB_KEEPALIVE_HOURS`. Add `AMP_ORB_PROVIDER_TOKEN` by hand. |
| `systemd/srv-orbs.service.d-coredump.conf` | `/etc/systemd/system/srv-orbs.service.d/coredump.conf`. The unit itself is upstream's `contrib/amp/orbs/srv-orbs.service`, which `install.sh` copies from `SRV_SRC_DIR`. |
| `systemd/srv-orbs.service.d-keepalive.conf` | `/etc/systemd/system/srv-orbs.service.d/keepalive.conf`: dispatch through `srv-orb-keepalive` (see [Keep-alive](#keep-alive)). |
| `keepalive/srv-orb-keepalive` | `/usr/local/bin/srv-orb-keepalive`, the dispatch program of both providers. |
| `keepalive/srv-orb-keepalive-reap@.{service,timer}` | `/etc/systemd/system/`; enable one per provider: `srv-orb-keepalive-reap@srv-orbs.timer`, `srv-orb-keepalive-reap@srv-orbs-mobile.timer`. |
| `install-macos.sh` | Installs both providers on winstons-mac-mini: role account `_srvorbs`, the Amp CLI in `/usr/local/var/srv-orbs/.amp`, `srv-orb-dispatch`, `srv-orb-keepalive`, env files in `/usr/local/etc/srv-orbs/`, image manifests, and LaunchDaemons `srv-orbs`, `srv-orbs-mobile` and `srv-orb-keepalive-reap.<provider>` (every 10 min). See [Provider on the Mac](#provider-on-the-mac). |
| `launchd/with-env` | `/usr/local/libexec/srv-orbs/with-env`: loads a provider env file and execs the command, as systemd's `EnvironmentFile=` does. |

The coredump drop-in is needed because upstream's unit won't start when crash dumps are
piped to a collector, such as `systemd-coredump`. The
unit's `LimitCORE=0` still applies.

## Build

Set `SRV_SRC_DIR`, `AMP_WORKSPACE_ID` and `ORB_TAILSCALE_*` in `site.env` (see
[Tailscale](#tailscale)); `SRV_IMAGES_DIR` and `ORB_IMAGE` choose where the
image goes.

```sh
# Upstream orb base. It shares the same vsock kernel config as arch-base.
sudo SRV_AMP_ORB=1 OUTPUT_DIR="$SRV_IMAGES_DIR/$ORB_IMAGE-base" \
  WORK_DIR="$SRV_IMAGES_DIR"/arch-base/work "$SRV_SRC_DIR"/images/arch-base/build.sh
sudo ./build-image.sh
```

`/etc/srv/images.json` (render it with `host/render.sh images.json`) maps
`$ORB_IMAGE` to `$ORB_IMAGE-base/vmlinux` and `$ORB_IMAGE/rootfs-base.img`.
srv refuses to clone a base image that is still attached to a loop device, so
unmount any inspection mounts before orbs spawn.

## Provider on the Mac

Both providers run on winstons-mac-mini, next to srv-front and GARM, so no srv
backend is a single point of failure for Amp. They moved there from omarchy-1
on 2026-12-11; omarchy-1's systemd units are disabled.

```sh
# srv source at the deployed revision, with ../host/srv/patches/0003 applied
GOTOOLCHAIN=auto CGO_ENABLED=0 go build -trimpath -o DIR/srv-orb-dispatch ./cmd/srv-orb-dispatch
brew install bash coreutils flock      # srv-orb-keepalive uses GNU date and sha256sum, and flock
sudo ./install-macos.sh DIR
```

`DIR` holds `srv-orb-dispatch`, the provider env files `srv-orbs.env` and
`srv-orbs-mobile.env` (as on Linux; the installer rewrites `SRV_ORB_STATE_DIR`
and `SRV_ORB_IMAGE_MANIFEST` for the Mac), `known_hosts` with srv-front's line,
`manifests/<image>/manifest.txt` for `amp-orb` and `amp-orb-mobile` (copied from
an srv backend), and optionally `import/dispatch*` from stopped Linux providers.
After an orb image rebuild, copy the new manifests to the Mac; the wrapper
reads them on every dispatch, so the providers need no restart:

```sh
for i in amp-orb amp-orb-mobile; do
  ssh omarchy-1.hub cat /var/lib/srv/images/$i/manifest.txt |
    sudo tee /usr/local/var/srv-orbs/images/$i/manifest.txt >/dev/null
done
```

- **Amp CLI:** `/usr/local/var/srv-orbs/.amp/bin/amp`, owned by `_srvorbs` so
  it can update itself.
- **srv access:** `ssh srv-front` as `_srvorbs`, authenticated by the Mac's
  tailnet identity; `~_srvorbs/.ssh/known_hosts` pins srv-front. srv checks
  orb ownership by login, so the Mac manages orbs any of your devices created.
- **State:** `/usr/local/var/srv-orbs/dispatch` and `dispatch-mobile` (plus
  `-keepalive`). Back it up together with srv's state. Never hand-edit it.
- **Logs:** `/usr/local/var/log/srv-orbs.log` and `srv-orbs-mobile.log` (reaps
  log there too).

## Provider on Linux

The original setup, still what `install.sh` installs:

```sh
go build -o /tmp/srv-orb-dispatch "$SRV_SRC_DIR"/cmd/srv-orb-dispatch
sudo install -m 0755 /tmp/srv-orb-dispatch /usr/local/bin/
sudo ./install.sh install    # units, drop-ins, keep-alive and /etc/srv-orbs.env; then add AMP_ORB_PROVIDER_TOKEN
sudo systemctl enable --now srv-orb-keepalive-reap@srv-orbs.timer srv-orb-keepalive-reap@srv-orbs-mobile.timer
```

- **Amp CLI:** installed for user `srv-orbs` (`/var/lib/srv-orbs/.amp`) and
  symlinked as `/usr/local/bin/amp`, so the CLI can update itself.
- **srv access:** `srv-orbs` reaches srv through the multi-host frontend
  (`SRV_FRONT_HOST`, see the top-level README) as the host's Tailscale
  identity. Its `known_hosts` contains the frontend's host key (and srv's).
- **State:** dispatcher state lives in `/var/lib/srv-orbs/dispatch`. Back it up
  together with srv's state. Never hand-edit it: each record names its
  endpoint and backend host, and the dispatcher refuses a changed endpoint.

## Keep-alive

Amp pauses an orb after a few minutes without thread activity, even while a
background command is still running, and upstream's `srv-orb-dispatch` answers
a pause by stopping the microVM: terminals, dev servers, containers and
anything else in memory are gone, and the next message cold-boots the orb.

Both providers therefore dispatch through `srv-orb-keepalive`:

- **Pause** (without a project snapshot) only records the time in
  `$SRV_ORB_STATE_DIR-keepalive/` and leaves the VM running.
- **Spawn** clears that record and runs `srv-orb-dispatch`, which finds the VM
  running and restarts only Amp's bootstrap with the new token.
- **Delete** and **snapshot pauses** go straight to `srv-orb-dispatch`
  (a snapshot needs a stopped source).
- **Reap:** every 10 minutes `srv-orb-keepalive-reap.<provider>` (launchd on the
  Mac; `srv-orb-keepalive-reap@<provider>.timer` on Linux) really
  pauses (stops) orbs whose last pause is `ORB_KEEPALIVE_HOURS` old
  (`SRV_ORB_KEEPALIVE_HOURS` in the provider env, default 24; `0` disables
  keep-alive). `srv-orb-keepalive status` lists kept-alive orbs. An orb whose
  dispatch record is still an uncertain create (`"phase": "creating"`, see
  Known limits) cannot be stopped, so the reaper drops its marker with a log
  line instead of retrying every 10 minutes.

Kept-alive orbs hold their full RAM (`ORB_RAM`, `MOBILE_ORB_RAM`) until reaped
or deleted; size `ORB_KEEPALIVE_HOURS` to the host.

Every idle stretch of a few minutes makes Amp send another pause, which
restarts the clock. The host cannot see thread activity itself (CPU and
network of an orb waiting on the model look idle), so a thread that works
without any such gap for `ORB_KEEPALIVE_HOURS` after its last pause is still
stopped by the reaper.

Amp's headless agent runs inside `srv-orb-bootstrap.service`. While the VM
keeps running, Amp usually wakes a paused thread through that still-connected
agent without sending a spawn, so its shells and background commands survive
too. A spawn makes the guest agent restart the unit
(`KillMode=control-group`), which ends the agent's shells and anything they
started directly (including a tmux server); other systemd units, `sudo
systemd-run` jobs, Docker containers (redroid), Amp services
(`.amp/services.yaml`), `/tmp` and the orb's tailnet node and IP survive even
that.

## Project snapshots and image updates

When an Amp project has a snapshot, Amp's spawn names it (`ORB_SNAPSHOT_ID`)
and `srv-orb-dispatch` creates the orb from that snapshot's disk
(`--template`), not from the image. Snapshots are captured from orbs that may
themselves come from older snapshots, so without help a rebuilt image would
never reach a project that has one.

`srv-orb-keepalive` therefore records which image build every orb it creates
and every snapshot it captures descends from (a hash of the image's
`manifest.txt`, `SRV_ORB_IMAGE_MANIFEST` in the provider env), under
`$SRV_ORB_STATE_DIR-keepalive/lineage/`. A spawn that would create an orb from
a snapshot of an older or unknown build drops `ORB_SNAPSHOT_ID`: the dispatcher
then takes Amp's base-image fallback for unknown snapshots, Amp runs the
repository's `.agents/setup` on the fresh orb and captures a new snapshot from
it. The first thread per project after an image rebuild therefore starts slower
(full setup); later ones use the new snapshot. Existing orbs are unaffected;
an unreadable manifest leaves snapshots alone.

## Desktop and computer use

Every thread's orb has Amp's Desktop (the thread's **Desktop** tab): srv's orb
base bakes Amp's Wayland stack (`/opt/amp-wayland`: labwc 0.9.8 and waymote),
and Amp installs `/opt/amp-desktop` and `amp-desktop.service` the first time
the tab opens.

Agents operate it with [agent-desktop](https://github.com/vercel-labs/agent-desktop)
from the [Agentifiers fork](https://github.com/Agentifiers/agent-desktop), whose
Linux backend adds a wlroots route (virtual keyboard and pointer, screencopy,
foreign-toplevel). `build-image.sh` installs a pinned release
(`AGENT_DESKTOP_VERSION`, archive and skill checked by SHA-256) and the skill,
with an orb section from `guest/agent-desktop-orb.md`.

- **Session environment:** Amp's agent shell is outside the Desktop session.
  `/usr/local/bin/agent-desktop` loads `~/.cache/amp/desktop/environment` and
  the session's D-Bus address (read from labwc), so `agent-desktop ...` works
  from any shell while the Desktop is running.
- **Visible agent cursor:** the fork draws agent-desktop's cursor overlay on
  wlroots (layer-shell overlay: gliding dart, click ripple, action label,
  macOS/Windows style), which the Desktop stream shows; labwc itself draws no
  cursor into captured frames. The overlay belongs to an agent-desktop
  session, so unless the caller chose one the wrapper keeps one session per
  Desktop run (started with `--cursor`, keyed to labwc's PID in
  `$XDG_RUNTIME_DIR/agent-desktop-cursor-session`) and passes it to every
  command; a Desktop restart ends it and starts a new one.
- **Windows open maximized:** labwc never tells a client where a window is,
  and Amp's labwc 0.9.8 cannot capture single windows, so agent-desktop can
  place its cursor (and aim pointer input) only on a focused, maximized window.
  `/usr/local/lib/srv/amp-desktop-maximize` adds a labwc window rule that
  maximizes every `normal` window (dialogs keep their size) to Amp's
  `~/.config/labwc/rc.xml` and reloads labwc; labwc's autostart and the
  wrapper both run it, because Amp rewrites that file when it sets the
  Desktop up. The Desktop is one streamed screen and Amp already maximizes its
  own Chrome.
- **Reconnecting to a static Desktop:** Amp's stream (waymote) encodes only
  when the screen is damaged and has no way to force a frame for a viewer that
  is still waiting for its first one, so after a stream restart a reconnecting
  Desktop tab stayed blank until something on screen changed.
  `amp-desktop-repaint` (`guest/amp-desktop-repaint.c`, compiled in the image)
  keeps a fully transparent 1x1 overlay surface with an empty input region;
  labwc's autostart starts it and follows `~/.cache/amp/desktop/waymote.log`,
  signalling it 1, 3 and 6 seconds after each `video client N connected`. Each
  signal recommits the invisible pixel, which gives the stream a frame.
- **Accessibility on:** at-spi2-core 2.62 starts the accessibility bus
  disabled and ignores any default. labwc's system `autostart` (Amp writes only
  `~/.config/labwc/rc.xml`) enables it, links the bus socket to
  `$XDG_RUNTIME_DIR/at-spi-bus` and publishes `AT_SPI_BUS` for Xwayland apps.
  labwc's `environment` sets `ACCESSIBILITY_ENABLED=1` and
  `QT_LINUX_ACCESSIBILITY_ALWAYS_ON=1` for apps it starts.
- **Apps Amp launches** (`/opt/amp-desktop/launch-app`, including the
  Desktop's Chrome) run as transient `systemd-run` units with a fixed
  environment and no session bus. The `run-.service.d` prefix drop-in gives
  every transient unit those two variables plus `AT_SPI_BUS_ADDRESS` pointing
  at the linked socket.
- **Web pages** stay with agent-browser over the Desktop Chrome's DevTools
  port (`127.0.0.1:9222`); agent-desktop is for native apps and window control.

## Tailscale

- **Tag:** add the tags in `ORB_TAILSCALE_TAGS` (default `tag:amp-orb`) to
  the tailnet policy, owned by e.g. `autogroup:admin`. To shell into orbs, add an
  SSH rule from your admin login(s) (`SITE_ADMIN_LOGINS`) to that tag as root, for example
  `{"action": "accept", "src": ["you@example.com"], "dst": ["tag:amp-orb"], "users": ["root"]}`.
- **Trust credential:** create an OIDC trust credential (workload identity
  federation) in the Tailscale admin console:
  - Issuer: `https://ampcode.com/api/workload-identity`.
  - Subject: `workspace:<your Amp workspace id>`.
  - Claims: `workspace_id` and `token_use=exchanged`.
  - Scope: `auth_keys` with the tags in `ORB_TAILSCALE_TAGS`.
  - Put the workspace id in `AMP_WORKSPACE_ID` and the credential's client ID
    and audience in `ORB_TAILSCALE_CLIENT_ID` / `ORB_TAILSCALE_AUDIENCE` in
    `site.env`. They are identifiers, not secrets; `build-image.sh` bakes them
    into `/etc/amp-orb-tailscale.env`.
- **Wakes:** tailscaled keeps node state in memory, so each wake joins as a
  fresh temporary node with a new IP but the same name.
- **SSH host keys:** these live in `/var/lib/tailscale`. srv's snapshot
  sanitizer removes that directory.

Reach a dev server from a tailnet device at `http://amp-<thread-id>:<port>`.
Shell in with `ssh root@amp-<thread-id>`.

## Host requirements this depends on

- **ufw allows the Amp CONNECT gateway** (tcp/`$SRV_AMP_CONNECT_GATEWAY_PORT`,
  default 3128, in on `tap+`) and routed VM egress; see the top-level README
  for the rules. Without the gateway rule, `amp orb bootstrap` times out and
  the orb never connects.
- **A short `SRV_JAILER_BASE_DIR`** (default `/srv/jail`, set in srv's
  `srv.env`). Dispatcher VM names are 60 characters, and under srv's default
  `/var/lib/srv/jailer` the Firecracker API socket path (114 bytes) is longer
  than the 108-byte Unix socket limit. Launch then times out and srv
  quarantines it until the host reboots.

## Known limits

- **Uncertain creates stay fenced.** If `orb new` fails, the dispatcher treats
  the outcome as unknown (upstream design). The thread's orb ID stays fenced:
  delete that thread and start a new one. The VM may exist anyway: it runs
  without a bootstrap, holds its full RAM and retries `amp orb id-token`
  every 3 s forever. Such a record in `/usr/local/var/srv-orbs/dispatch` has
  `"phase": "creating"`; if its `name` shows up in
  `srv-front orb list`, delete the VM as `_srvorbs` with
  `sudo -u _srvorbs -H ssh srv-front delete <host>/<name>` and leave the record alone. On
  2026-12-02 this removed `orb-41f074e7…` and `orb-808f14de…` from omarchy-2
  (creates from 2026-11-20 and 2026-11-24), and on 2026-12-11
  `orb-5beffacc…` from omarchy-1 (a create from 2026-11-26 that had
  failed with `could not determine outbound interface`). That day five
  records were in this state; the other four had no VM on any backend.
- **Joining takes a few seconds.** The node comes up after `amp orb bootstrap`
  connects, about 10 s after boot. A command the agent runs immediately on
  wake can still see `Logged out`.
- **connmark warning.** The orb kernel lacks netfilter connmark, so
  `tailscale status` shows a health warning. It only matters for exit-node or
  subnet-route setups.
