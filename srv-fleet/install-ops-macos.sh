#!/usr/bin/env bash
# Installs or updates the standalone Personal Ops stack on winstons-mac-mini:
#   - 1Password Connect API + Sync (127.0.0.1:@OP_CONNECT_PORT@ ONLY — never tailscale serve)
#   - Kody (127.0.0.1:@KODY_PORT@, tailnet UI https://@AGENTS_FQDN@:@KODY_SERVE_PORT@)
#   - Executor (127.0.0.1:@EXECUTOR_PORT@, tailnet UI https://@AGENTS_FQDN@:@EXECUTOR_SERVE_PORT@)
#   - For zero macOS GUI-login dependency after power loss, see provision-ops-vm.sh.
#
# Preserves existing agents-mcp_kody-data and agents-mcp_executor-data volumes.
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
export OP_CREDENTIALS_FILE="${OP_CREDENTIALS_FILE:-$HOME/.config/agent-fleet/1password-credentials.json}"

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

# Verify strictly loopback health for all three services.
curl -fsS -o /dev/null "http://127.0.0.1:$OP_CONNECT_PORT/health" || { echo "1Password Connect unhealthy on 127.0.0.1:$OP_CONNECT_PORT" >&2; exit 1; }
curl -fsS -o /dev/null "http://127.0.0.1:$KODY_PORT/health" || { echo "Kody unhealthy on 127.0.0.1:$KODY_PORT" >&2; exit 1; }
curl -fsS -o /dev/null "http://127.0.0.1:$EXECUTOR_PORT/health" || { echo "Executor unhealthy on 127.0.0.1:$EXECUTOR_PORT" >&2; exit 1; }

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
