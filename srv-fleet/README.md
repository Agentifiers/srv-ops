# srv-fleet

Personal homelab infrastructure for [`agent-fleet`](../../agent-fleet) running
zero-secret, zero-Tailscale Firecracker microVMs on `omarchy-1..3` driven by
stock `t3` + `fleetd` on `winstons-mac-mini`.

Work laptops (Job 1 and Job 2) never use `srv-ops`: each runs an independent
`laptop-tart` copy of `agent-fleet` with local `openai/tart`, local Kody +
Executor + 1Password Connect, and stock T3 Connect (zero Tailscale).

## Components

| File | Purpose |
|---|---|
| `ops-compose.yaml.example`, `install-ops-macos.sh` | Personal 1Password Connect + Kody + Executor (`name: agents-mcp`, owning `agents-mcp_kody-data` and `agents-mcp_executor-data`). 1Password Connect stays strictly on `127.0.0.1:18480`; Kody and Executor are on the tailnet at `:8456` and `:4443`. |
| `executor-apps/`, `deploy-executor-apps.sh` | Executor apps, one directory each, created or updated by `deploy-executor-apps.sh` (needs the `executor` CLI signed in with `executor login --host https://<agents host>:4443`, approving All apps). An app's `skill-sources` pins GitHub skill folders by commit; the script packages them into the app on every deploy, so reads need no fetch. `shared-skills` serves [pstack](https://github.com/cursor/plugins/tree/main/pstack) to every agent connected to Executor (MCP `skills` tool, or `skill://shared-skills/<name>/SKILL.md`). |
| `provision-ops-vm.sh` | Optional unattended-boot Linux `srv` VM (`ops-personal`) so power loss on `winstons-mac-mini` (no auto-login) never stalls Kody/Executor/1P Connect. |
| `build-image.sh`, `guest/` | Builds `t3-personal` layered on `amp-orb`: installs `fleet-guest` (AF_VSOCK `:4050`, CID 2 only), `wayvnc`, headed Chrome (`labwc` + CDP `:9222`, direct home-IP NAT), `fstrim.timer`, and disables Tailscale + `srv-orb-guest.service`. |
| `host/install-vsock-bridge.sh`, `host/srv-vsock-bridge.service.example` | Installs `srv-vsock-bridge` on `omarchy-1..3`, bound strictly to each host's Tailscale IP `:4051` with shared secret `/etc/srv/vsock-bridge.token`. |
| `pool-policy.json.example`, `host/check-host-health.sh` | Shared capacity governance beside `srv-orbs` / `srv-gha` / `iphone-broker` plus Btrfs free-space and stuck `cleanup_fences` checks. |
| `../host/relay/edge-mcp.compose.yaml.example` | Dedicated, isolated public Edge MCP relay for Grok Bot (Personal-only, zero routing to CLIProxyAPI, GARM, Kody, Executor, or 1Password Connect). |

## Canary Rollout & Rollback

1. **Bring up the standalone Personal Ops stack (preserves Kody/Executor volumes):**
   ```sh
   srv-fleet/install-ops-macos.sh
   ```
2. **Build `t3-personal` on `omarchy-1` (canary backend first):**
   ```sh
   sudo srv-fleet/build-image.sh
   host/render.sh images.json | sudo tee /etc/srv/images.json
   sudo systemctl restart srv
   sudo srv-fleet/host/install-vsock-bridge.sh
   ```
   Verify 1 canary Lead VM boots, bootstraps over vsock `:4050`, and leaves `srv-orbs` / `srv-gha` undisturbed.
3. **Fan out to `omarchy-2` and `omarchy-3`:**
   ```sh
   host/srv/sync-image.sh t3-personal omarchy-2.tail5311f9.ts.net omarchy-3.tail5311f9.ts.net
   ```
   Copy `/etc/srv/vsock-bridge.token` (`0640 root:srv`) and run `sudo srv-fleet/host/install-vsock-bridge.sh` on `omarchy-2` and `omarchy-3`, then copy `$SRV_IMAGES_DIR/t3-personal/manifest.txt` to `winstons-mac-mini`.
4. **Rollback:** `t3-personal` and `srv-vsock-bridge` are additive; stop `srv-vsock-bridge.service` and remove `t3-personal` from `/etc/srv/images.json` (or swap `$SRV_IMAGES_DIR.prev` after a full rebuild).

## Backups & Secrets

Add to the coordinated backup set in the top-level `README.md`:
- `winstons-mac-mini`: `/usr/local/var/agent-fleet/` (`fleet-state.json`, encrypted `cookies.vault.enc`), `/usr/local/etc/agent-fleet/secrets/`, `1password-credentials.json` (offline recovery), and `agents-mcp_op-connect-data` / `agents-mcp_kody-data` / `agents-mcp_executor-data`.
- `omarchy-1..3`: `/etc/srv/vsock-bridge.token` and Btrfs snapshots of Persistent Lead VM disks (`btrfs send/receive` to a sibling backend).
