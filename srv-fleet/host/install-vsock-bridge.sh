#!/usr/bin/env bash
# Installs srv-vsock-bridge on an omarchy Firecracker backend (omarchy-1/2/3).
#
# Usage:
#   sudo srv-fleet/host/install-vsock-bridge.sh [/path/to/srv-vsock-bridge-linux-amd64]
#   (builds from FLEET_SRC_DIR if no binary argument is supplied)
set -euo pipefail

[[ $(id -u) == 0 ]] || { echo "run with sudo" >&2; exit 1; }

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../../common/site-env.sh"
site_env_load SITE_HOST_TAILNET_IP FLEET_VSOCK_BRIDGE_PORT SRV_JAILER_BASE_DIR SRV_DATA_DIR FLEET_SRC_DIR

BIN_SRC="${1:-}"
STAGED=""
cleanup() { [[ -z $STAGED ]] || rm -f "$STAGED"; }
trap cleanup EXIT

if [[ -z $BIN_SRC ]]; then
	if [[ -x $FLEET_SRC_DIR/bin/srv-vsock-bridge-linux-amd64 ]]; then
		BIN_SRC="$FLEET_SRC_DIR/bin/srv-vsock-bridge-linux-amd64"
	elif [[ -f $FLEET_SRC_DIR/go.mod ]] && command -v go >/dev/null 2>&1; then
		STAGED="$(mktemp)"
		(cd "$FLEET_SRC_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$STAGED" ./cmd/srv-vsock-bridge)
		BIN_SRC="$STAGED"
	else
		echo "usage: sudo $0 /path/to/srv-vsock-bridge-linux-amd64" >&2
		exit 64
	fi
fi
[[ -f $BIN_SRC ]] || { echo "binary not found: $BIN_SRC" >&2; exit 1; }

install -o root -g root -m 0755 "$BIN_SRC" /usr/local/bin/srv-vsock-bridge

TOKEN_FILE=/etc/srv/vsock-bridge.token
if [[ ! -s $TOKEN_FILE ]]; then
	install -d -o root -g srv -m 0750 /etc/srv
	openssl rand -hex 32 >"$TOKEN_FILE.new"
	chown root:srv "$TOKEN_FILE.new"
	chmod 0640 "$TOKEN_FILE.new"
	mv "$TOKEN_FILE.new" "$TOKEN_FILE"
	echo "Generated new bridge token at $TOKEN_FILE (copy the same token to all backends and winstons-mac-mini)"
fi

site_env_render "$HERE/srv-vsock-bridge.service.example" >/etc/systemd/system/srv-vsock-bridge.service.new
mv /etc/systemd/system/srv-vsock-bridge.service.new /etc/systemd/system/srv-vsock-bridge.service
systemctl daemon-reload
systemctl enable --now srv-vsock-bridge.service
systemctl restart srv-vsock-bridge.service

cat <<EOF
srv-vsock-bridge active on $SITE_HOST_TAILNET_IP:$FLEET_VSOCK_BRIDGE_PORT
Firewall recommendation (allow ONLY winstons-mac-mini over tailscale0, NEVER tap+):
  sudo ufw allow in on tailscale0 from <MAC_MINI_TAILNET_IP> to $SITE_HOST_TAILNET_IP port $FLEET_VSOCK_BRIDGE_PORT proto tcp
EOF
