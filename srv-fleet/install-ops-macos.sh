#!/usr/bin/env bash
# Installs or updates the standalone Personal Ops stack on winstons-mac-mini:
#   - 1Password Connect API + Sync (127.0.0.1:@OP_CONNECT_PORT@ ONLY — never tailscale serve)
#   - Kody (127.0.0.1:@KODY_PORT@, tailnet UI https://@AGENTS_FQDN@:@KODY_SERVE_PORT@)
#   - Executor (127.0.0.1:@EXECUTOR_PORT@, tailnet UI https://@AGENTS_FQDN@:@EXECUTOR_SERVE_PORT@)
#   - For zero macOS GUI-login dependency after power loss, see provision-ops-vm.sh.
#
# Connect's identity lives in OP_CREDENTIALS_FILE (default
# ~/.local/share/srv-ops/1password-connect/1password-credentials.json, from
# `op connect server create`); its clients' access token sits beside it in
# `token`. Re-running keeps the agents-mcp_kody-data and agents-mcp_executor-data
# volumes, and with them every Kody and Executor account.
#
#   srv-fleet/install-ops-macos.sh [--skip-tailscale-serve]
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SITE_TAILNET_DNS AGENTS_TS_NAME KODY_SERVE_PORT EXECUTOR_SERVE_PORT \
	KODY_PORT EXECUTOR_PORT KODY_IMAGE EXECUTOR_IMAGE OP_CONNECT_VERSION OP_CONNECT_PORT

SKIP_TS_SERVE=0
while (($#)); do
	case "$1" in
	--skip-tailscale-serve) SKIP_TS_SERVE=1; shift ;;
	*) echo "usage: $0 [--skip-tailscale-serve]" >&2; exit 64 ;;
	esac
done

agents_dir="${AGENTS_DIR:-$HOME/.local/share/srv-ops/agents}"
mcp_dir="$agents_dir/mcp"
export AGENTS_FQDN="$AGENTS_TS_NAME.$SITE_TAILNET_DNS"
export OP_CREDENTIALS_FILE="${OP_CREDENTIALS_FILE:-$HOME/.local/share/srv-ops/1password-connect/1password-credentials.json}"

command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 1; }
[[ -f $OP_CREDENTIALS_FILE ]] || {
	echo "missing $OP_CREDENTIALS_FILE (0600 1Password Connect credentials file)" >&2
	echo "create with: op connect server create 'Personal-Fleet' --vault Personal-Agents-Auto --vault Personal-Agents-Approve" >&2
	exit 1
}

# Enforce private permissions on 1password-credentials.json.
chmod 600 "$OP_CREDENTIALS_FILE"

mkdir -p "$mcp_dir"
site_env_render "$HERE/ops-compose.yaml.example" >"$mcp_dir/compose.yaml.new"
mv "$mcp_dir/compose.yaml.new" "$mcp_dir/compose.yaml"

echo "==> Starting standalone 1Password Connect + Kody + Executor ($mcp_dir/compose.yaml)"
docker compose -f "$mcp_dir/compose.yaml" up -d --pull missing --wait --wait-timeout 300

# Verify strictly loopback health for all three services. Connect answers a few
# seconds after its container starts.
healthy() { # NAME PORT
	for _ in $(seq 60); do
		curl -fsS -o /dev/null "http://127.0.0.1:$2/health" 2>/dev/null && return 0
		sleep 1
	done
	echo "$1 unhealthy on 127.0.0.1:$2" >&2
	exit 1
}
healthy "1Password Connect" "$OP_CONNECT_PORT"
healthy Kody "$KODY_PORT"
healthy Executor "$EXECUTOR_PORT"

# Connect stays on loopback: take down any tailnet listener that proxies to it.
for port in $(tailscale serve status --json 2>/dev/null | jq -r --arg target "http://127.0.0.1:$OP_CONNECT_PORT" \
	'.Web // {} | to_entries[] | select([.value.Handlers[]?.Proxy] | index($target)) | .key | split(":")[-1]'); do
	echo "==> Removing tailnet listener :$port for 1Password Connect"
	tailscale serve "--https=$port" off >/dev/null
done

if (( ! SKIP_TS_SERVE )); then
	# Publish ONLY Kody and Executor UIs on Tailscale Serve; NEVER publish 1Password Connect.
	tailscale serve --bg "--https=$KODY_SERVE_PORT" "http://127.0.0.1:$KODY_PORT" >/dev/null
	tailscale serve --bg "--https=$EXECUTOR_SERVE_PORT" "http://127.0.0.1:$EXECUTOR_PORT" >/dev/null
fi

cat <<EOF
Standalone Personal Ops stack online:
  1Password Connect : http://127.0.0.1:$OP_CONNECT_PORT  (loopback ONLY)
  Kody              : http://127.0.0.1:$KODY_PORT  (tailnet: https://$AGENTS_FQDN:$KODY_SERVE_PORT/mcp)
  Executor          : http://127.0.0.1:$EXECUTOR_PORT  (tailnet: https://$AGENTS_FQDN:$EXECUTOR_SERVE_PORT/mcp)
EOF
