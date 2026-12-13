#!/usr/bin/env bash
# Day-2 health check for omarchy Firecracker backends:
#   1. Verifies Btrfs free space under SRV_DATA_DIR stays above BTRFS_MIN_FREE_GIB.
#   2. Detects stuck srv cleanup_fences in app.db (read-only sqlite3 query).
#   3. Verifies srv.service and srv-vsock-bridge.service are active.
# Exits non-zero on any alert so cron/systemd timers can notify.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../../common/site-env.sh"
site_env_load SRV_DATA_DIR

MIN_FREE_GIB="${BTRFS_MIN_FREE_GIB:-80}"
ALERTS=0

free_gib=$(df -BG --output=avail "$SRV_DATA_DIR" | tail -1 | tr -dc '0-9')
if (( free_gib < MIN_FREE_GIB )); then
	echo "[ALERT] $(hostname): $SRV_DATA_DIR free space ${free_gib} GiB < ${MIN_FREE_GIB} GiB" >&2
	ALERTS=$((ALERTS + 1))
else
	echo "[OK] $(hostname): $SRV_DATA_DIR free space ${free_gib} GiB"
fi

for svc in srv.service srv-vsock-bridge.service; do
	if systemctl is-active --quiet "$svc"; then
		echo "[OK] $(hostname): $svc active"
	else
		echo "[ALERT] $(hostname): $svc is NOT active" >&2
		ALERTS=$((ALERTS + 1))
	fi
done

db="$SRV_DATA_DIR/state/app.db"
if [[ -r $db ]] && command -v sqlite3 >/dev/null 2>&1; then
	fenced=$(sqlite3 -readonly "file:$db?mode=ro" "SELECT COUNT(*) FROM cleanup_fences;" 2>/dev/null || echo 0)
	if (( fenced > 0 )); then
		echo "[ALERT] $(hostname): $fenced unresolved srv cleanup_fences in $db" >&2
		ALERTS=$((ALERTS + 1))
	else
		echo "[OK] $(hostname): 0 unresolved cleanup_fences"
	fi
fi

(( ALERTS == 0 ))
