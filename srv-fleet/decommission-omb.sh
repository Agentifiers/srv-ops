#!/usr/bin/env bash
# Retires unused OpenMausBot and its desktop host VMs (omb-desktops-1/2), reclaiming
# 32 vCPU / 128 GiB RAM / 400 GB disk on omarchy-1/2 while PRESERVING Kody and
# Executor containers and their Docker volumes (agents-mcp_kody-data, agents-mcp_executor-data).
#
# Default mode is --dry-run. Pass --apply to stop OMB, and --delete-desktop-hosts to
# also delete OMB_DESKTOP_HOSTS via srv-front.
#
#   srv-fleet/decommission-omb.sh                      # preview actions
#   srv-fleet/decommission-omb.sh --apply              # stop OMB LaunchAgent & disable :8455
#   srv-fleet/decommission-omb.sh --apply --delete-desktop-hosts
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SRV_FRONT_HOST OMB_SERVE_PORT OMB_DESKTOP_HOSTS

APPLY=0
DELETE_VMS=0
while (($#)); do
	case "$1" in
	--apply) APPLY=1; shift ;;
	--delete-desktop-hosts) DELETE_VMS=1; shift ;;
	--dry-run) APPLY=0; shift ;;
	*) echo "usage: $0 [--dry-run] [--apply] [--delete-desktop-hosts]" >&2; exit 64 ;;
	esac
done

run() {
	if ((APPLY)); then
		printf '+ %s\n' "$*"
		"$@"
	else
		printf '[dry-run] %s\n' "$*"
	fi
}

uid="$(id -u)"
plist="$HOME/Library/LaunchAgents/com.openmausbot.serve.plist"
omb_data="${OMB_DATA_DIR:-$HOME/.openmausbot}"

echo "==> 1. Stop OpenMausBot LaunchAgent (leaving Kody & Executor untouched)"
if [[ -f $plist ]]; then
	run launchctl bootout "gui/$uid/com.openmausbot.serve" || true
	run mv "$plist" "$plist.disabled"
else
	echo "    LaunchAgent plist not present: $plist"
fi

echo "==> 2. Remove Tailscale Serve listener for OpenMausBot (:$OMB_SERVE_PORT)"
if command -v tailscale >/dev/null 2>&1; then
	run tailscale serve "--https=$OMB_SERVE_PORT" off || true
fi

echo "==> 3. Archive ~/.openmausbot (if present) instead of deleting"
if [[ -d $omb_data ]]; then
	archive="$omb_data.retired-$(date +%Y%m%d%H%M%S)"
	run mv "$omb_data" "$archive"
else
	echo "    Data dir not present: $omb_data"
fi

echo "==> 4. Reclaim OMB desktop hosts ($OMB_DESKTOP_HOSTS)"
IFS=',' read -r -a hosts <<<"$OMB_DESKTOP_HOSTS"
if ((DELETE_VMS)); then
	for vm in "${hosts[@]}"; do
		[[ -n $vm ]] || continue
		run ssh -o BatchMode=yes "$SRV_FRONT_HOST" delete "$vm"
	done
	if [[ -f $HOME/.ssh/srv-omb.conf ]]; then
		run mv "$HOME/.ssh/srv-omb.conf" "$HOME/.ssh/srv-omb.conf.retired"
	fi
else
	echo "    Skipped VM deletion (pass --delete-desktop-hosts to delete ${hosts[*]} via $SRV_FRONT_HOST)"
fi

echo "==> Done. Preserved Docker volumes: agents-mcp_kody-data, agents-mcp_executor-data."
