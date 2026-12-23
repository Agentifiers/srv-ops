# srv-gha: ephemeral GitHub Actions runners on srv

Each GitHub Actions job runs in its own srv Firecracker microVM. GARM gets a
`workflow_job` webhook, asks `garm-provider-srv` for a VM, and the runner
registers with GitHub using JIT config. When the job finishes, the VM is
deleted. The VMs are completely separate from the Amp orb setup in
`../srv-orbs`. They use a different image, a different Tailscale tag
(`$SITE_TAG_GHA`, default `tag:gha`, srv's default guest tag), and a separate set of VM names (`gha-*`).

```
GitHub ──webhook──> relay (host/relay) /webhooks ──tailnet──> garm on winstons-mac-mini (GARM_IP:GARM_API)
                                               │ GARM_COMMAND=CreateInstance
                                               v
                               garm-provider-srv ──ssh SRV_FRONT_HOST new gha-… --image GHA_RUNNER_IMAGE (srv-front places it)
                                               │ Tailscale SSH root@gha-…: runner install script
                                               v
                       runner VM (SITE_TAG_GHA) ──> metadata/callback GARM_IP:GARM_API, bazel-remote BAZEL_REMOTE_IP:GRPC (Mac)
```

Uppercase names refer to `site.env` settings (`GARM_WEBHOOK_BASE_URL`,
`GARM_TAILNET_IP`, `BAZEL_REMOTE_TAILNET_IP`, `GARM_API_PORT`, `BAZEL_REMOTE_GRPC_PORT`, ...).
GARM and bazel-remote run on winstons-mac-mini; the image builder and garm-cli
stay on the srv host omarchy-1.

## Components

| Piece | Where |
|---|---|
| Site settings | `../site.env` (from `../site.env.example`): `GARM_TAILNET_IP`, `GARM_API_PORT`, `BAZEL_REMOTE_TAILNET_IP`, `BAZEL_REMOTE_GRPC_PORT`, `BAZEL_REMOTE_HTTP_PORT`, `BAZEL_REMOTE_DIR`, `SITE_TAILNET_DNS` |
| Renderer | `install.sh render [DIR]` writes `bazel-remote.plist`, the GARM config, provider config and `garm.plist` with `@VAR@` placeholders filled from `site.env`. Both are installed on the Mac: GARM with `install-garm-macos.sh` ("GARM on the Mac"), bazel-remote with `install-bazel-remote-macos.sh` ("Bazel cache on the Mac") |
| Runner image builder | `build-image.sh` → `$SRV_IMAGES_DIR/$GHA_RUNNER_IMAGE/` (registered in `/etc/srv/images.json`). Guests get `SRV_GUEST_AUTH_TAGS=$SITE_TAG_GHA` |
| Provider | `garm-provider-srv/` → `/usr/local/lib/garm/garm-provider-srv` on the Mac (darwin/arm64), config `garm/provider-srv.toml` (`srv_host = $SRV_FRONT_HOST`, `default_image = $GHA_RUNNER_IMAGE`) rendered to `/usr/local/etc/garm/provider-srv.toml`. `_garm`'s `known_hosts` pins the frontend's host key. |
| GARM v0.2.1 | LaunchDaemon `system/garm` on winstons-mac-mini (role account `_garm`), `garm/config.toml.example` → rendered to `/usr/local/etc/garm/config.toml` (fill in the JWT secret and DB passphrase), DB `/usr/local/var/garm/garm.db`. `garm-cli` runs on omarchy-1 (`/usr/local/bin/garm-cli`) |
| Webhook ingress | `../host/relay`: a public HTTPS relay that forwards only `/webhooks/*` over Tailscale to GARM on the Mac (`$GARM_TAILNET_IP:$GARM_API_PORT`; the API and UI are not exposed publicly). GitHub gives up on a delivery after 10 s, and GARM creates runners only from `queued` deliveries; Tailscale Funnel took 7–8 s per delivery and lost jobs, so it is no longer used. |
| Bazel cache | bazel-remote v2.6.4, LaunchDaemon `system/bazel-remote` on winstons-mac-mini (role account `_bazelremote`), cache `$BAZEL_REMOTE_DIR` on the external OWC Envoy Ultra, max `$BAZEL_REMOTE_MAX_SIZE_GIB` GiB, gRPC `$BAZEL_REMOTE_TAILNET_IP:$BAZEL_REMOTE_GRPC_PORT`, HTTP `:$BAZEL_REMOTE_HTTP_PORT` (see "Bazel cache on the Mac") |
| Secrets | Keep the GARM admin credentials, bazel-remote's `ci` password, and the GitHub App private keys (`*.pem`) outside the repo in a 0600 directory of the admin user, e.g. `~/.config/srv-gha/` |

Release checksums (sha256):
- `garm-cli-linux-amd64.tgz`: `983fa54557f3f5ce3aa1eeb2387499f5f823d14512a0559ba888667bc3b3e88e` (garm-cli on omarchy-1)
- `garm-linux-amd64.tgz`: `11176acb8a725f914b9b947891b4837d374fb616195562cc0ad45a7be8b6c746` (not installed anywhere; the release's linux build of the commit the Mac's `garm` is built from)
- `bazel-remote-2.6.4-darwin-arm64`: `ebde44a9dd6fd645b1ee36b6bf5fe141c3e5aa193ae59f031b50cc390cd1a0a2` (the release publishes no checksums; recorded at install time, 2026-12-11)
- `bazel-remote-2.6.4-linux-amd64`: `6a6b64666c2238ec6b49b7b29f5e41e4149de09417a0028897c9bffe40376876` (the earlier omarchy-1 install; same release)

## Bazel cache on the Mac

bazel-remote moved from omarchy-1 to winstons-mac-mini on 2026-12-11, so CI's
cache doesn't depend on one srv backend, and it lives on the Mac's fast
external drive.

```sh
curl -fLO https://github.com/buchgr/bazel-remote/releases/download/v2.6.4/bazel-remote-2.6.4-darwin-arm64
shasum -a 256 bazel-remote-2.6.4-darwin-arm64     # compare with the checksum above
mv bazel-remote-2.6.4-darwin-arm64 DIR/bazel-remote
./install.sh render DIR                            # DIR/bazel-remote.plist
. ~/.config/srv-gha/bazel-remote.env               # BAZEL_REMOTE_USER (ci) and BAZEL_REMOTE_PASSWORD
htpasswd -nbB "$BAZEL_REMOTE_USER" "$BAZEL_REMOTE_PASSWORD" > DIR/htpasswd
sudo ./install-bazel-remote-macos.sh DIR
```

| Piece | Where |
|---|---|
| Binary | `/usr/local/bin/bazel-remote` (darwin/arm64) |
| Cache | `$BAZEL_REMOTE_DIR` (`/Volumes/OWC Envoy Ultra/bazel-remote.noindex`; `.noindex` keeps Spotlight out). launchd runs bazel-remote only while that path exists, so it stops if the drive is unmounted and comes back with it. |
| Listeners | `127.0.0.1:$BAZEL_REMOTE_GRPC_PORT` and `:$BAZEL_REMOTE_HTTP_PORT`; `tailscale serve --tcp` publishes both on the Mac's tailnet IP |
| Auth | `/usr/local/etc/bazel-remote/htpasswd` (`ci`); reads are open, writes need `ci` |
| Log | `/usr/local/var/log/bazel-remote.log` |
| macOS privacy | macOS blocks writes to an external volume (TCC "Removable Volumes") from a daemon unless the binary has **Full Disk Access**: System Settings → Privacy & Security → Full Disk Access → `bazel-remote` on. The grant is tied to the binary, so replacing it (an upgrade) needs the switch turned on again; until then the log shows `mkdir …: operation not permitted`. |

omarchy-1's systemd `bazel-remote` is disabled and its empty cache subvolume
left in place.

## GARM on the Mac

| Piece | Where |
|---|---|
| Binary | `/usr/local/bin/garm` (darwin/arm64, built from tag v0.2.1) |
| Provider | `/usr/local/lib/garm/garm-provider-srv` |
| Config | `/usr/local/etc/garm/config.toml`, `/usr/local/etc/garm/provider-srv.toml` (0640 `root:_garm`) |
| State | `/usr/local/var/garm` (0700 `_garm`, also its home): `garm.db`, `blob-garm.db`, `provider-srv/`, `.ssh/known_hosts` (pins srv-front's host key; guest keys are not stored) |
| Log | `/usr/local/var/log/garm.log` |
| launchd | LaunchDaemon `system/garm` (label `garm`, plist `launchd/garm.plist`) |
| Role account | `_garm`, UID/GID 451 (`_srvfront` is 450) |
| Listen | `127.0.0.1:$GARM_API_PORT` only; `tailscale --socket=/var/run/tailscaled.socket serve --bg --tcp 9997 tcp://127.0.0.1:9997` exposes it on the tailnet (Homebrew `tailscaled`, hence `--socket`), like CLIProxyAPI on 8318 |

Upstream v0.2.1 ships no darwin server build, so build `garm` on the Mac
(Homebrew Go and Xcode; cgo is needed for sqlite). Tag v0.2.1 is commit
154638445c, the same as the linux release asset:

```sh
git clone --branch v0.2.1 --depth 1 https://github.com/cloudbase/garm.git && cd garm
GOTOOLCHAIN=auto CGO_ENABLED=1 go build -trimpath -tags osusergo,netgo,sqlite_omit_load_extension \
  -ldflags "-s -w -X github.com/cloudbase/garm/util/appdefaults.Version=v0.2.1" -o garm ./cmd/garm
```

Cross-build the provider on Linux, in `garm-provider-srv/`:

```sh
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath
```

Stage a directory on the Mac with `garm`, `garm-provider-srv`, `garm.plist`,
`config.toml` (the rendered `config.toml.example`, secrets filled in),
`provider-srv.toml` (all three from `./install.sh render`), `known_hosts`
(srv-front's pinned host key line), `install-garm-macos.sh` and, to migrate an
existing controller, `import/` with `garm.db`, `blob-garm.db` (and
`provider-srv/`) from a stopped GARM. Then:

```sh
sudo ./install-garm-macos.sh          # refuses to start without a DB (existing or import/)
sudo ./install-garm-macos.sh --init   # only for a brand-new controller
```

The script creates `_garm`, installs binaries, config and plist, runs
`tailscale serve`, (re)starts `system/garm` and checks that GARM answers.

To upgrade, rebuild the binaries (or change the config), re-stage them and
re-run `sudo ./install-garm-macos.sh`; it replaces binaries and config and
restarts GARM, keeping the DB, provider state and `known_hosts`.

## GitHub

Create one GitHub App per org. Apps are owned by the org, private, and have no
app webhook; GARM installs its own org webhooks.

1. Org settings → Developer settings → GitHub Apps → New. Name it e.g.
   `garm-<host>-<org>`, uncheck **Webhook → Active**, and grant Organization
   **Self-hosted runners: R/W**, **Webhooks: R/W**; Repository **Metadata: R**.
   Restrict installation to this org.
2. Generate a private key and note the **App ID**; install the app on the org
   and note the **Installation ID** (the number at the end of the installation
   settings URL).
3. Point GARM's URLs at the Mac and register the credentials and org. garm-cli
   runs on omarchy-1; its profile `omarchy` (`~/.local/share/garm-cli/config.toml`)
   points at `http://$GARM_TAILNET_IP:$GARM_API_PORT`. Another machine needs
   `garm-cli profile add --name <name> --url "http://$GARM_TAILNET_IP:$GARM_API_PORT"
   --username <admin> --password <password>` (the GARM admin login); a brand-new
   controller is created with `garm-cli init` and the same `--url`:

```sh
. ../site.env
garm-cli controller update \
  --webhook-url "$GARM_WEBHOOK_BASE_URL" \
  --metadata-url "http://$GARM_TAILNET_IP:$GARM_API_PORT/api/v1/metadata" \
  --callback-url "http://$GARM_TAILNET_IP:$GARM_API_PORT/api/v1/callbacks" \
  --agent-url "http://$GARM_TAILNET_IP:$GARM_API_PORT/agent"
garm-cli github credentials add --name <org>-app --auth-type app \
  --app-id <app-id> --app-installation-id <installation-id> \
  --private-key-path ~/.config/srv-gha/keys/<org>.pem --endpoint github.com \
  --description "<org> GitHub App"
garm-cli org add --name <org> --credentials <org>-app --install-webhook --random-webhook-secret
```

GitHub reaches GARM only through the relay (`../host/relay`), which serves
`/webhooks/*` and nothing else. A job whose `queued` delivery failed stays queued
until that delivery is redelivered (org or repo **Settings → Webhooks → Recent
Deliveries → Redeliver**); GARM does not poll GitHub for queued jobs.

GARM registers org runners in the org's `Default` runner group (id 1), which
by default refuses jobs from public repositories. If a repo is public, or is made public later,
turn on **Settings → Actions → Runner groups → Default → Allow public
repositories** (API: `PATCH /orgs/<org>/actions/runner-groups/1` with
`{"allows_public_repositories": true}`, which the org's App can do). If you don't, its jobs stay
queued while runners boot, sit idle, and are scaled down; GARM gives up on the
jobs after about 10 minutes, so redeliver their `queued` deliveries once the
setting is on. Before allowing this, make sure no public repo's workflow runs
fork pull requests on `[self-hosted, srv]`.

### Repositories owned by a user account

GARM can only register organizations as orgs, so a repo owned by a personal
account is registered as a repo, with its own App owned by that account:

1. Account settings → Developer settings → GitHub Apps → New, with
   **Webhook → Active** unchecked and Repository **Administration: R/W**
   (repo-level self-hosted runners), **Webhooks: R/W** and **Metadata: R**.
   Install it on the account with **Only select repositories** set to the
   repo, and note the App ID and Installation ID as above.
2. Register it:

```sh
garm-cli github credentials add --name <user>-app --auth-type app \
  --app-id <app-id> --app-installation-id <installation-id> \
  --private-key-path ~/.config/srv-gha/keys/<user>.pem --endpoint github.com \
  --description "<user> GitHub App"
garm-cli repo add --owner <user> --name <repo> --credentials <user>-app \
  --install-webhook --random-webhook-secret
garm-cli pool add --repo <repo-id> --provider-name srv --image "$GHA_RUNNER_IMAGE" \
  --flavor 6c-24g-30g --os-type linux --os-arch amd64 --runner-prefix gha \
  --tags self-hosted,linux,x64,bazel,srv --max-runners 2 --min-idle-runners 0 --enabled
```

More repos under the same account need only another `repo add` and pool, after
adding them to the App installation.

## Pools

Each org or repo gets one pool, for example:

- Flavor `6c-24g-30g` (24 GiB RAM since 2026-11-18), image `$GHA_RUNNER_IMAGE`.
- Max runners 1000 (all four pools since 2026-11-18).
- Warm idle runners: the Graftyard org pool keeps 8 (`--min-idle-runners 8`
  since 2026-12-02, 192 GiB held while idle). It runs `Graftyard/graftyard`'s
  CI (moved from `Agentifiers/graftyard` on 2026-12-02); org runners only take
  jobs from their own org's repos, so the pool must belong to the repo's
  current org. The other pools keep none, so each of their jobs waits for a VM
  boot.
- Labels `self-hosted, linux, x64, bazel, srv`.

GARM caps each pool separately and has no "unlimited" value (0 blocks every
runner), so 1000 means effectively uncapped. What bounds CI is srv's RAM
budget, enforced at admission on each backend (omarchy-1 and omarchy-2, about
503 GiB each, and omarchy-3, about 755 GiB, behind srv-front, so roughly 20
concurrent 24 GiB runners per 503 GiB host and 30 on omarchy-3, minus what
orbs reserve). Two risks remain: CI can fill every host's
budgets so orb spawns fail, and once busy runners outnumber a host's 28
physical cores, CPU-bound steps slow down markedly (~2× was measured). Each
warm idle runner saves a job the boot but keeps its 24 GiB reserved while no
jobs run.

The image mounts `/` with `barrier=0`: runner disks are discarded after each
job, and with barriers every guest fsync cost ~17 ms of host flushing.

```sh
garm-cli pool list
garm-cli pool update <id> --max-runners 1000 --min-idle-runners 0 --flavor 6c-24g-30g
garm-cli runner list
```

Workflows target `runs-on: [self-hosted, srv]`.

### Job start latency

A job that no idle runner takes waits for GARM, then for a VM:

- **GARM backoff.** GARM ignores a queued job for the controller's
  `minimum_job_age_backoff` so an idle runner can take it first, then checks
  every 5 s. The default 30 s only delays jobs when no idle runner is free;
  it is 5 s since 2026-11-20 (`garm-cli controller update
  --minimum-job-age-backoff 5`). Don't set 0 while a pool keeps idle runners:
  GARM then often creates a second runner for a job an idle runner already
  took, and that VM boots ahead of ones jobs need.
- **One create at a time per backend.** srv holds its control-plane lock for
  the whole `srv new`, boot included, so each backend brings up one runner
  about every 9.6 s. Memory is reserved only once a create starts, so an
  unpatched srv-front sends a burst of concurrent creates to the host with the
  most memory left, and the whole burst queues there.
  `../host/srv/patches/0002-spread-concurrent-creates-across-hosts.patch`
  places each create on the host with the fewest creates in flight.
- **Guest bootstrap.** The provider waits for srv's `ready`, then for
  Tailscale SSH, then starts the runner install script.

## Browsers

The image has Google Chrome stable as `google-chrome` (version in the image
manifest), Arch's `chromium` with `chromedriver`, and `xvfb-run` for headed
tests. `../common/install-google-chrome.sh` installs Chrome from Google's
Debian repository, checking the .deb against the repository's SHA256.
Puppeteer and Playwright download their own browsers unless pointed at
`/usr/bin/google-chrome` or `/usr/bin/chromium`. Drop `--with-deps` from
`playwright install`: it installs libraries with `apt-get`, which Arch lacks,
and the image already has them.

## Docker and arm64 images

Docker runs with the `docker-buildx` plugin, which `docker/setup-buildx-action`
requires. The guest kernel has `binfmt_misc`, so `docker/setup-qemu-action`
registers QEMU and Buildx builds `linux/arm64` images on the x64 runners. The
Deployments platform's arm64 release images build here in about 2 minutes
under emulation; GitHub's arm64 runner took about 4½.

## Tool cache

`build-image.sh` pre-seeds the runner's tool cache
(`/home/runner/actions-runner/_work/_tool/<tool>/<version>/x64`):

- **Node:** each exact version in `GHA_NODE_VERSIONS`, from nodejs.org's
  official tarballs checked against its `SHASUMS256.txt`. `actions/setup-node`
  then finds the requested version locally and skips the download. Each runner
  VM starts from a clean image, so without this every job downloads Node from
  GitHub's CDN, and a stalled download can hang the step until the job times
  out: `@actions/http-client` half-closes a timed-out socket and the process
  waits on it. Keep the list in step with the repos' `.node-version` files and
  rebuild the image after a bump; an unlisted version still works, it just
  downloads again.
- **Python:** each exact version in `GHA_PYTHON_VERSIONS`, from
  [python-build-standalone](https://github.com/astral-sh/python-build-standalone)
  (release `PYTHON_STANDALONE_RELEASE` in `build-image.sh`) checked against the
  release's `SHA256SUMS`. `actions/setup-python` only downloads builds for
  Ubuntu, macOS and Windows, so on these runners a `python-version` the cache
  doesn't hold fails the step. Add the version a workflow requests (any
  `3.12.x` satisfies `python-version: "3.12"`) and rebuild the image.

## Bazel remote cache

`/etc/bazel.bazelrc` in the image sets the cache to read-only. Jobs that should
populate it pass the credentials explicitly. Store `base64("ci:<password>")`
from `bazel-remote.env` as an Actions secret, scoped to trusted branches or
environments only:

```yaml
- run: bazel build //... --remote_upload_local_results --remote_header="Authorization=Basic ${{ secrets.BAZEL_REMOTE_AUTH }}"
```

Never give PR builds from forks the write secret.

## Tailscale policy

srv's OAuth client must be able to create auth keys tagged `$SITE_TAG_GHA`, and
`/etc/srv/srv.env` sets `SRV_GUEST_AUTH_TAGS=$SITE_TAG_GHA`. Orbs never use
srv-created keys; they join as `$ORB_TAILSCALE_TAGS` themselves (see `../srv-orbs`).
That makes `$SITE_TAG_GHA` the default for every non-orb VM, including VMs you create
by hand. Example policy fragment with the default tags (`SITE_TAG_SRV=tag:srv`,
`SITE_TAG_GHA=tag:gha`, `ORB_TAILSCALE_TAGS=tag:amp-orb`) and default ports:

```jsonc
"tagOwners": {
  "tag:gha": ["tag:srv", "autogroup:admin"]
},
"ssh": [
  {"action": "accept", "src": ["you@example.com"], "dst": ["tag:gha", "tag:amp-orb"], "users": ["root"]}
],
"grants": [
  // CI VMs only need GARM on the Mac (GARM_TAILNET_IP, here 100.64.0.20) and
  // bazel-remote on the Mac (BAZEL_REMOTE_TAILNET_IP, here also 100.64.0.20).
  {"src": ["tag:gha"], "dst": ["100.64.0.20"], "ip": ["tcp:9997"]},
  {"src": ["tag:gha"], "dst": ["100.64.0.20"], "ip": ["tcp:9092"]}
]
```

The tailnet has had such explicit grants in place of the default allow-all grant
(`src * → dst *`) since 2026-12-22. `$SITE_TAG_GHA` VMs, which include
srv-openbot's sandboxes, reach only `$GARM_TAILNET_IP` on `$GARM_API_PORT` and
`$BAZEL_REMOTE_TAILNET_IP` on `$BAZEL_REMOTE_GRPC_PORT` on the tailnet (both are
the Mac), and the internet. They reach no other tailnet node, each other
included. A new service on the tailnet that CI needs must get its own grant.

## Rebuilding the image

```sh
sudo ./build-image.sh   # reads ../site.env; reflink layer on arch-base; bump the runner version/sha256 at the top
```

Rebuild after rebuilding `arch-base`, whenever GitHub starts requiring a
newer runner, or after changing `GHA_NODE_VERSIONS` or `GHA_PYTHON_VERSIONS`.
Running VMs keep their rootfs, but with ephemeral runners every new job gets
the new image, except jobs taken by idle runners booted before the rebuild
(the Graftyard pool keeps 8). Recycle idle runners after a rebuild with
`garm-cli runner rm <name>`; GARM boots replacements from the new image.

## srv

Run upstream srv (`SRV_SRC_DIR` in `site.env`; https://github.com/HeavyHorst/srv)
at or after the revision named in the top-level README ("srv version"), plus
the patches in `../host/srv/patches/` ("srv patches" there).
When upgrading srv:

1. Disable the pools and remove the idle runners.
2. Back up `/var/lib/srv/state`, `/etc/srv` and `/srv/jail/.start-receipts`.
3. Update `SRV_SRC_DIR` to the new upstream revision, run
   `../host/srv/apply-patches.sh`, then `sudo ./contrib/systemd/install.sh` in
   `SRV_SRC_DIR`, and restart `srv-net-helper`, `srv-vm-runner` and `srv`.
4. Rebuild and install `srv-orb-dispatch` (see `../srv-orbs`), then re-enable
   the pools.
