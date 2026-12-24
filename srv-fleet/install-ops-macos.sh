#!/usr/bin/env bash
# Installs or updates the standalone Personal Ops stack on winstons-mac-mini:
#   - Executor (127.0.0.1:@EXECUTOR_PORT@, tailnet UI https://@AGENTS_FQDN@:@EXECUTOR_SERVE_PORT@)
#   - For zero macOS GUI-login dependency after power loss, see provision-ops-vm.sh.
#
# Re-running keeps the agents-mcp_executor-data volume, and with it every
# Executor account. Containers of services no longer in the stack are removed.
#
#   srv-fleet/install-ops-macos.sh [--skip-tailscale-serve]
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SITE_TAILNET_DNS AGENTS_TS_NAME EXECUTOR_SERVE_PORT EXECUTOR_PORT EXECUTOR_IMAGE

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

command -v docker >/dev/null 2>&1 || { echo "docker is required" >&2; exit 1; }

mkdir -p "$mcp_dir"
site_env_render "$HERE/ops-compose.yaml.example" >"$mcp_dir/compose.yaml.new"
mv "$mcp_dir/compose.yaml.new" "$mcp_dir/compose.yaml"

echo "==> Starting standalone Executor ($mcp_dir/compose.yaml)"
docker compose -f "$mcp_dir/compose.yaml" up -d --remove-orphans --pull missing --wait --wait-timeout 300

curl -fsS -o /dev/null --retry 60 --retry-delay 1 --retry-all-errors "http://127.0.0.1:$EXECUTOR_PORT/health" || {
	echo "Executor unhealthy on 127.0.0.1:$EXECUTOR_PORT" >&2
	exit 1
}

if (( ! SKIP_TS_SERVE )); then
	tailscale serve --bg "--https=$EXECUTOR_SERVE_PORT" "http://127.0.0.1:$EXECUTOR_PORT" >/dev/null
fi

cat <<EOF
Standalone Personal Ops stack online:
  Executor : http://127.0.0.1:$EXECUTOR_PORT  (tailnet: https://$AGENTS_FQDN:$EXECUTOR_SERVE_PORT/mcp)
EOF
