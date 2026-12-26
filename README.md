# srv-ops

Host setup for running [srv](https://github.com/HeavyHorst/srv) (Firecracker
microVMs over Tailscale) on omarchy Linux hosts as:

- a pool of **[Amp](https://ampcode.com) self-hosted orbs** (general-purpose
  and mobile-development),
- **ephemeral GitHub Actions runners** (one microVM per job, via GARM), with a
  shared Bazel remote cache,
- **[Capy](https://capy.ai) org dock sandboxes** (one microVM per thread).

The workloads share srv but use separate images or VM name prefixes, so none
can disturb the others.

| Directory | What |
|---|---|
| `srv-orbs/` | Amp orbs using srv's upstream `srv-orb-dispatch` and native orb image, plus a thin image layer that puts every orb on your tailnet (Amp workload identity → Tailscale OIDC) and adds common tooling. See `srv-orbs/README.md`. |
| `srv-orbs/mobile/` | `amp-orb-mobile` and its provider: a `-mobile` guest kernel (binder, ashmem, dma-buf heaps, extra netfilter, PSI) and an image with Android (SDK, redroid, expo-device-hub, agent-device) and iOS (Swift 6.4, xtool, Darwin SDK from your Xcode .xip, pymobiledevice3, `expo-ios`) tooling. Expo/React Native iOS apps build in the orb on Linux. See `srv-orbs/mobile/README.md`. |
| `srv-mobile-host/` | A USB-attached iPhone shared by mobile orbs: `pmd3-tunneld` and `iphone-broker` (exclusive leases over the tailnet, development signing, install, launch, screenshots, HID input, logs, port forwards). See `srv-mobile-host/README.md`. |
| `srv-gha/` | Ephemeral GitHub Actions runners: GARM config and launchd install for winstons-mac-mini, the `garm-provider-srv` adapter, the `gha-runner` image builder, and the bazel-remote unit. See `srv-gha/README.md`. |
| `srv-openbot/` | A microVM for every [OpenBot](https://github.com/openbot-hub/openbot) thread: the `srv-openbot` daemon (LaunchAgent on the Mac that runs OpenBot) and the bridge that runs omp agents in their VM. See `srv-openbot/README.md`. |
| `srv-capy/` | A [Capy](https://capy.ai) org dock: the connector's LaunchDaemon on winstons-mac-mini, the `srv-capy-dispatch` program that runs each sandbox in a microVM, and its image. See `srv-capy/README.md`. |
| `pkg/srv/` | Go client for srv's SSH control plane and guests, shared by `garm-provider-srv`, `srv-openbot` and `srv-capy`. |
| `srv-fleet/` | Personal Agent Fleet (`t3-personal` zero-secret/zero-Tailscale Firecracker image, `srv-vsock-bridge` on `omarchy-1..3`, the Personal Ops stack (Executor) on winstons-mac-mini, and shared-fleet capacity checks). See `srv-fleet/README.md`. |
| `host/` | srv's `images.json`, an `srv.env` template, local srv patches, host sysctl settings, the public relay (`host/relay`) and the CLIProxyAPI model proxy on winstons-mac-mini, including clearing rate-limit cooldowns after a usage reset. See `host/cliproxyapi/README.md`. |

## Configure

All site-specific values (tailnet IP and names, admin logins, Amp workspace,
Tailscale OIDC client, Apple bundle-id prefix, ports) live in one file:

```sh
cp site.env.example site.env    # gitignored
$EDITOR site.env
```

Image builders and installers source `site.env` and stop with a clear message
if a value they need is missing. Secrets never go in `site.env` or the repo.

## Host settings srv depends on

- **`SRV_JAILER_BASE_DIR=/srv/jail`** (same filesystem as `/var/lib/srv`).
  Orb VM names are long, and the default jailer path pushes Firecracker's API
  socket past the 108-byte Unix socket limit; launches then time out and stay
  quarantined until the host reboots.
- **`SRV_GUEST_AUTH_TAGS=tag:gha`.** Orbs don't use srv-minted keys, so this
  default tag applies only to CI and hand-made VMs.
- **Firewall** (ufw example): match srv's VM tap devices by interface, not the
  VM network by address:
  ```sh
  sudo ufw allow in on tap+ from 0.0.0.0/0 to any port 3128 proto tcp   # Amp CONNECT gateway (orb bootstrap)
  sudo ufw route allow in on tap+ from 0.0.0.0/0                        # VM egress, matches srv's FORWARD accept
  ```
  Never write a host rule or route containing the first addresses of the VM
  network (e.g. `172.28.0.0/16`). Before deleting an orb, srv checks that its
  `/30` appears nowhere in `ip`, `iptables`/`nft` output. A rule naming
  `172.28.0.0` makes every orb on `172.28.0.0/30` fail that check; it then
  stays `deleting` until released by hand (see "Stuck orb deletions").
- **`SRV_OUTBOUND_IFACE` pinned to the uplink** (`enp4s0` on omarchy-1 and
  omarchy-2, `enp3s0` on omarchy-3: the port each one's cable is in). Unset, srv takes the
  interface from the default route each time it adds or removes a VM's
  MASQUERADE rule. On 2026-11-29 omarchy-1 booted with `enp25s0` as the
  default route for about a minute before that port lost link; srv added
  `-o enp25s0` rules for the VMs it restored meanwhile and later removed only
  `-o enp3s0` ones. Deleting such an orb fails with `network residual for
  <cidr>` and leaves it fenced (see "Stuck orb deletions"). On 2026-12-02 the
  nine `-o enp25s0` rules were deleted and the variable was set on both
  backends (it takes effect at srv's next restart). If the uplink changes,
  update it, restart srv, and delete the rules naming the old interface:
  `sudo iptables -t nat -S POSTROUTING | grep -- '-o <old>'`.
- **Dirty-page caps:** `host/sysctl/99-srv-dirty.conf` → `/etc/sysctl.d/`
  (1 GiB background / 4 GiB). Small desktop defaults throttle Firecracker I/O
  when several VMs write at once.
- **No `iommu=pt` on a T2 Mac with more than 128 GiB of RAM that uses its
  Apple SSD.** The SSD controller (ANS2, PCI `106b:2005`) crashes when it must
  DMA above ~128 GiB, and the T2 then powers the Mac off
  ([t2-nvme-fix](https://github.com/nickaroot/t2-nvme-fix), patch 0003). The
  Omarchy installer adds `intel_iommu=on iommu=pt` on T2 Macs; all three hosts
  drop `iommu=pt` in `/etc/limine-entry-tool.d/t2-mac.conf`, so the IOMMU keeps
  the SSD's DMA below 4 GiB. omarchy-1 needs it too although its root is on the
  Samsung RAID: a `blkid` reading its macOS SSD powered it off on 2026-12-11.
  Run `limine-update` after changing the file and check `/proc/cmdline` after
  the reboot; set it again after reinstalling.
- **LUKS on NVMe:** consider disabling dm-crypt workqueues for lower I/O
  latency:
  `sudo cryptsetup refresh --perf-no_read_workqueue --perf-no_write_workqueue --persistent <mapping>`

## srv version

Build srv from upstream `main` at or after `7571b22` (the merge of
[HeavyHorst/srv#8](https://github.com/HeavyHorst/srv/pull/8)). Older revisions
delete `/etc/machine-id` from project templates, so every Orb cloned from a
project snapshot boots as a systemd "first boot", enables
`systemd-networkd-wait-online`, stalls up to two minutes and misses its first
bootstrap. Apply the local patches (below), then install it with
`sudo ./contrib/systemd/install.sh` in `SRV_SRC_DIR`.

## srv patches

`host/srv/patches/` holds srv changes this setup carries that upstream srv
doesn't have. Apply them to the checkout in `SRV_SRC_DIR` before building srv:

```sh
host/srv/apply-patches.sh --check   # already applied / would apply / does not apply
host/srv/apply-patches.sh
cd "$SRV_SRC_DIR" && sudo ./contrib/systemd/install.sh
```

| Patch | Why | Source |
|---|---|---|
| `0001-build-srv-front-on-macos.patch` | Lets `srv-front`, the router in front of several srv hosts, build and run on macOS (Apple silicon and Intel). It drops `srv-front`'s dependency on `vmrunner` (Firecracker SDK, CNI) by moving the migration-disk message types to `internal/migrationdisk`, puts the Linux-only syscalls behind `_linux.go`/`_other.go` files, adds `darwin/arm64` and `darwin/amd64` cross-builds to CI, and adds a launchd LaunchDaemon (`contrib/launchd/srv-front.plist`) with setup steps in `docs/getting-started/multi-host.md`. Linux behaviour is unchanged. Cross-build on Linux with `GOOS=darwin GOARCH=arm64 go build ./cmd/srv-front`. | [benkraus/srv@a3e5a58](https://github.com/benkraus/srv/commit/a3e5a58), rebased onto upstream `ee6fbdc` |
| `0002-spread-concurrent-creates-across-hosts.patch` | A backend creates one VM at a time (`cmdNew` holds `App.mu` through boot, ~9.6 s per CI runner) and reserves memory only once a create starts, so `srv-front`, placing by memory left, sent a burst of concurrent creates to one host to queue there. `choose` now prefers the eligible host with the fewest creates it has in flight, then memory and disk; with none in flight placement is unchanged. On the deployed `b2886de` apply it with `git apply --3way` and keep that revision's `no eligible host` error text in the one conflicting line. | Written 2026-11-20 on upstream `ea6b329` + 0001 |
| `0003-build-srv-orb-dispatch-on-macos.patch` | Lets `srv-orb-dispatch` build for macOS, so the orb providers run on winstons-mac-mini. Its only Linux-only call, `prctl(PR_SET_DUMPABLE)` (keeps the provider token out of core dumps), moves to `coredump_linux.go`; `coredump_other.go` sets `RLIMIT_CORE` to 0 instead. Linux behaviour is unchanged. Applies to `e985ff0` and `b2886de`. | Written 2026-12-11 |
| `0004-arch-base-overlay-owned-by-root.patch` | srv's arch-base build copied `images/arch-base/overlay/` into the rootfs with `rsync -a`, which kept the owner of the srv checkout (UID 1000 here) on the guest's `/etc`, `/root` and every overlay file. UID 1000 is the orb image's unprivileged `user`, who could then replace anything in `/etc`. Images built before 2026-12-11 have it; `host/srv/rebuild-images.sh` refuses to build without the patch. Only the build script changes. | Written 2026-12-11 on `b2886de` |
| `0005-place-by-memory-and-cpu-headroom.patch` | `srv-front` placed by memory left in absolute terms, so omarchy-3, with 768 GB, took every VM until it had as little left as the others, long after its vCPUs were overcommitted. After the creates in flight, `choose` now compares the smaller of each host's free shares of memory and vCPUs, then memory and disk as before. Only `srv-front` changes. On the deployed `b2886de` apply it after 0002 with `git apply -C1 --recount`. | Written 2026-12-26 on upstream `ea6b329` + 0001 + 0002 |

Delete a patch once upstream has merged it; `apply-patches.sh` then reports
it as already applied, or stops because it no longer applies.

## Multi-host frontend (srv-front)

`srv-front` runs on `winstons-mac-mini` as the LaunchDaemon `system/srv-front`
(role account `_srvfront`). It joins the tailnet as its own `tag:srv` node,
`srv-front` (`SRV_FRONT_HOST`), and is the control-plane endpoint of both orb
dispatchers and the GARM provider; `ssh srv-1 …` still goes straight to this
host's backend. If the frontend is down, running VMs are unaffected, but orb
spawn/pause/delete and runner creation fail until it is back. Setup follows
"Run on macOS" in srv's `docs/getting-started/multi-host.md`. winstons-mac-mini
also runs GARM (LaunchDaemon `system/garm`, role account `_garm`; see
`srv-gha/README.md`, "GARM on the Mac"), bazel-remote (LaunchDaemon
`system/bazel-remote`, cache on the external OWC drive; "Bazel cache on the
Mac" there) and both Amp orb providers
(LaunchDaemons `system/srv-orbs` and `system/srv-orbs-mobile`, role account
`_srvorbs`; see `srv-orbs/README.md`, "Provider on the Mac"), so no backend
going down takes the dispatchers with it.

Backends (`hosts` entries in `srv-front.json`):

| Host | srv node | Runs |
|---|---|---|
| `omarchy-1` | `srv-1` (`SRV_HOST`) | srv, the image builder and iphone-broker (the shared iPhone is plugged in here). The orb dispatchers and bazel-remote ran here until 2026-12-11; their units are disabled. |
| `omarchy-2` | `srv-2` | srv only; same `/etc/srv/srv.env` except `SRV_HOSTNAME=srv-2`, and a copy of omarchy-1's `/var/lib/srv/images` and `/etc/srv/images.json`. Guests reach omarchy-1's services over the tailnet. |
| `omarchy-3` | `srv-3` | srv only, set up like omarchy-2: the same binaries, units, sysctls and ufw rules, `/etc/srv/srv.env` with `SRV_HOSTNAME=srv-3` and `SRV_OUTBOUND_IFACE=enp3s0`, and a copy of the images. 768 GB RAM (srv budget 754.9 GiB). Joined 2026-12-11 with a one-time `tag:srv` key minted from the OAuth client in `srv.env`; `TS_AUTHKEY` is empty again, as on omarchy-2. |

To rebuild every image from scratch and give all backends identical copies,
run `sudo host/srv/rebuild-images.sh omarchy-2.tail5311f9.ts.net
omarchy-3.tail5311f9.ts.net` on omarchy-1 (its header explains the staging
tree, the atomic swap and the rollback). After rebuilding a single image on
omarchy-1, copy it with `host/srv/sync-image.sh <name> <host>...`, which also
adds it to those hosts' `/etc/srv/images.json`; restart srv there if it did.
Use the tailnet names: from omarchy-1, the short name `omarchy-2` reaches that
host's LAN sshd, which has no key for it. Either way, for `amp-orb` and
`amp-orb-mobile` also copy the new `manifest.txt` to the Mac
(`srv-orbs/README.md`, "Provider on the Mac"): the keep-alive wrapper hashes it
on every dispatch to retire project snapshots of older builds.
Placement only picks hosts that have the requested image. All backends must
run the same srv revision.

| Piece | Where |
|---|---|
| Binary | `/usr/local/bin/srv-front` (darwin/arm64) |
| Config | `/usr/local/etc/srv-front.json`: `hostname` `srv-front`, `allowed_users` (same as the backend's `SRV_ALLOWED_USERS`), and one `hosts` entry per backend with its pinned SSH host key (`sudo journalctl -u srv \| grep 'ssh host key'`) |
| State | `/usr/local/var/srv-front` (tailnet identity and SSH host key; 0700 `_srvfront`) |
| Log | `/usr/local/var/log/srv-front.log` |
| Backend trust | `SRV_TRUSTED_FRONTENDS=<frontend stable node ID>` in `/etc/srv/srv.env` on each backend, then restart `srv` |
| Clients | `srv-orbs` and `garm` pin the frontend's SSH host key in their known_hosts (the dispatcher uses `StrictHostKeyChecking=yes`) |

Build the frontend from **the same srv revision as the backends**: the router
forwards commands, and a newer frontend sends ones an older backend doesn't
know. On an upstream revision the patch above applies; on older ones it may
not, and only its `internal/host/host.go` change (`unix.Uname`) is needed for
`srv-front` to build for darwin. After upgrading srv:

```sh
GOOS=darwin GOARCH=arm64 go build -o srv-front ./cmd/srv-front   # in SRV_SRC_DIR, patched
scp srv-front winston@winstons-mac-mini:
# on the Mac:
sudo install -m 0755 ~/srv-front /usr/local/bin/srv-front
sudo launchctl kickstart -k system/srv-front
```

Add a backend (its `hosts` entry and its trust line) only **once it is online
and on the same srv revision**: while a configured host is unreachable, the
frontend cannot list all hosts, so new orb spawns ("incomplete backend
inventory") and GARM's runner listing fail. Orbs and runners already placed on
a reachable host keep working, because their state records name that host.
Orbs restored from a project snapshot always land on the snapshot's host.

The orb dispatchers were moved from `srv` to `srv-front` on 2026-11-14: every
dispatch record and snapshot mapping got `endpoint: srv-front` and
`host: omarchy-1`. The one-off migration tool, its source and the pre-migration
state are in `/var/lib/srv-orbs/backup-cutover-20261114152929/` on omarchy-1.
On 2026-12-11 the dispatchers moved from omarchy-1 to winstons-mac-mini. Their
state came along unchanged (records name `srv-front`, not a host or path), and
srv authorizes orb operations by login, not by node, so the Mac manages orbs
omarchy-1 created. omarchy-1's units are disabled and its `/var/lib/srv-orbs`
is as it was at the cutover.

## Stuck orb deletions

If an orb's `delete-proof` fails after srv admitted it, srv fences the
instance: it stays `deleting`, srv never retries it, and every `list` (GARM,
srv-front, the orb dispatchers) plus the 30 s background reconciler logs
`instance has unresolved authoritative cleanup; operator reconciliation required`
for it. srv runs the deletion under the caller's SSH session, so a dropped
srv-front connection cancels it halfway. srv has no command that releases a
fence. The audit log in srv's database has the reason:

```sh
sudo sqlite3 -readonly 'file:/var/lib/srv/state/app.db?mode=ro' \
  "SELECT created_at, args_json, error_text FROM commands
   WHERE command = 'delete-proof' AND error_text <> '' ORDER BY created_at DESC LIMIT 5"
```

To release one by hand, on the orb's backend:

1. Fix the cause first. For `network residual for <cidr>`, delete the rule or
   route that names it. Check that no other non-deleted instance has the
   orb's `network_cidr` or `tap_device`: the deletion below removes NAT rules
   by CIDR.
2. Back up the database online:
   `sudo sqlite3 /var/lib/srv/state/app.db ".backup /var/lib/srv/state/app.db.bak-<date>"`.
3. In one transaction, delete the fence and close its request (`phase` is
   `executing`, or `interrupted` after an srv restart):
   ```sql
   BEGIN IMMEDIATE;
   DELETE FROM cleanup_fences WHERE instance_id = '<instance id>' AND request_id = '<request id>';
   UPDATE lifecycle_requests SET phase = 'failed', exit_code = 1
     WHERE id = '<request id>' AND command = 'delete-proof' AND phase IN ('executing', 'interrupted');
   COMMIT;
   ```
4. Right away, finish with srv's ordinary deletion. It stops the VM if it
   is running, removes the network and the disk, and records the tombstone.
   Run it as `_srvorbs` on winstons-mac-mini:
   `sudo -u _srvorbs -H ssh srv-front delete <host>/<name>`. Otherwise srv's background
   reconciler runs the same deletion within 30 s.

The dispatcher record stays `deleting`. A repeated Amp delete for that thread
fails, because srv refuses to replay a `failed` request. That is harmless
once the thread is gone.

On 2026-12-02 this released `orb-d56fb2ee…` on omarchy-1
(`network residual for 172.28.0.52/30`, the stale `-o enp25s0` rule above)
and `orb-da509839…` on omarchy-2 (`context canceled` after 83 s on
2026-11-20, when srv-front's connection dropped mid-delete). The
pre-change databases are `app.db.bak-20261202-unfence` next to `app.db`.

## Backups

Back these up together: `/var/lib/srv/state`, `/srv/jail/.start-receipts` and
`/etc/srv` on every backend, `/var/lib/iphone-broker` (lease state,
broker-installed apps, signing key and certificate) on omarchy-1, and
`/usr/local/var/srv-orbs/dispatch*`, `/usr/local/var/garm` and
`/usr/local/etc/garm` on winstons-mac-mini, plus the Personal Ops stack's data
there (`srv-fleet/README.md`, "Backups & Secrets").

## Secrets

Where they live (never in this repo):

- `/etc/srv/srv.env`: Tailscale OAuth client and auth key.
- `/usr/local/etc/srv-orbs/*.env` on winstons-mac-mini: Amp orb provider
  tokens (omarchy-1's old `/etc/srv-orbs*.env` copies are unused).
- `/usr/local/etc/garm/config.toml` on winstons-mac-mini: GARM's JWT secret and
  DB passphrase.
- `/usr/local/etc/bazel-remote/htpasswd` on winstons-mac-mini: the cache's
  `ci` write login (bcrypt).
- GARM admin login, bazel-remote credentials and GitHub App private keys:
  root- or admin-only files you choose (see `srv-gha/README.md`).
- `/etc/srv-mobile/asc.env` and the `.p8` it names: App Store Connect API key,
  passed to `iphone-broker` as systemd credentials.
  `/var/lib/iphone-broker/signing/key.pem` is the broker's development
  signing key.
- winstons-mac-mini: Executor's keys in its Docker volume.

## License

MIT (see `LICENSE`); a few vendored or derived files keep their own licenses,
listed in `NOTICE.md`.
