# srv-capy: a Capy org dock on srv

Runs [Capy](https://capy.ai) cloud threads on the omarchy hosts, each sandbox in
its own srv microVM. Capy sees one dock; srv-front chooses the host of every new
sandbox by free memory and vCPUs, so CI runners, orbs and OpenBot VMs count too.

```
Capy <──outbound── capy dock serve (LaunchDaemon srv-capy on winstons-mac-mini, user _srvcapy)
                     └─ srv-capy-dispatch ──ssh SRV_FRONT_HOST new/start/stop/delete capy-…──> srv-front ──> srv backend
                                          └─ssh root@capy-…: sandbox start (credentials on stdin)
VM capy-<16 hex>: container "capy" (Capy's sandbox image) with Capy's agent ──outbound──> Capy
```

It implements Capy's [script contract](https://docs.capy.ai/docks/custom). The
Mac is only the control plane: sandboxes connect to Capy themselves.

| Piece | Where |
|---|---|
| Dispatcher | `main.go`, `internal/dispatch` → `/usr/local/lib/srv-capy/srv-capy-dispatch` |
| srv client | `../pkg/srv` |
| Image | `build-image.sh`, `guest/` → `$SRV_IMAGES_DIR/$CAPY_IMAGE` |
| Connector | `/usr/local/var/srv-capy/.capy` (Capy CLI and dock token), LaunchDaemon `system/srv-capy` |
| Records | `/usr/local/var/srv-capy/sandboxes/capy-*.json`, one per sandbox |
| Log | `/usr/local/var/log/srv-capy.log` |

## Install

1. **Image**, on omarchy-1 (settings: `CAPY_*` in `site.env`):

   ```sh
   sudo srv-capy/build-image.sh
   # add $CAPY_IMAGE to /etc/srv/images.json (host/srv/images.json.example), then
   host/srv/sync-image.sh capy-dock omarchy-2.tail5311f9.ts.net omarchy-3.tail5311f9.ts.net
   ```

   Restart srv on every host whose catalog changed. Running VMs keep running.
2. **Dock**, in Capy: Settings → Organization → Docks → **Add a dock**. Copy the
   token.
3. **Connector**, on winstons-mac-mini. It asks for the token:

   ```sh
   cd srv-capy && go build -trimpath -o srv-capy-dispatch . && sudo ./install-macos.sh
   ```

4. In the dock's **Policy and sandboxes**, set **Max sandboxes** (24 to start
   with) and leave **Docker inside sandboxes** on **Off**. srv refuses a sandbox
   when no host has the memory, but Capy's fallback to its cloud covers only a
   full or unavailable dock, not a failed start.

## Behaviour

| Event | VM |
|---|---|
| New thread | created on the host srv-front chooses, sized like the thread's machine plus 512 MiB for the VM itself |
| Thread idle | Capy's agent exits and the VM powers itself off, also while the Mac is down; memory is free again within a minute, the disk is kept |
| Next message | started again on the same host, with new credentials |
| Sandbox deleted by Capy | deleted with its disk |

- **The host is chosen once.** The disk is local, so a wake needs memory on that
  host. To move a sleeping sandbox: `ssh srv-front migrate <host>/<vm> --to
  <other host>`; the dispatcher finds it there.
- **If the Mac or srv-front is down,** running sandboxes go on; none can start or
  wake.
- **If an omarchy host is down,** its sandboxes fail to wake and nothing is
  created in their place. No new sandbox can start either: the dispatcher first
  makes sure that no host already has it.
- **No project snapshots.** srv's are tied to one host.

## Security

Agents have passwordless `sudo` in their container. The VM around it is a
`tag:gha` tailnet node, so that the dispatcher can reach it over Tailscale SSH.
`guest/sandbox` keeps the container off that: it can reach the internet, but not
the tailnet, private networks (your LAN included), other VMs or the VM itself.

## Operate

```sh
tail -f /usr/local/var/log/srv-capy.log
ssh srv-front list | grep capy-
grep -l <sandbox id> /usr/local/var/srv-capy/sandboxes/*.json     # sandbox → VM (sudo)
ssh root@capy-… journalctl -u capy-agent                          # agent, while it runs
ssh root@capy-… docker exec -it capy bash                         # inside the sandbox
sudo launchctl kickstart -k system/srv-capy                       # restart the connector
```

**Update Capy.** The connector does not update itself, because the image must hold
the same release. Set `CAPY_VERSION`, rebuild and sync the image, restart srv
where the sync says so, and run `install-macos.sh` again. If the versions differ,
sandboxes still start, but each new one downloads the image first (about 1.7 GB).
Sleeping sandboxes keep the release they were created with.

**Rotate the token.** `sudo ./install-macos.sh --token`. Capy ends every sandbox
of the dock when a token is rotated.
