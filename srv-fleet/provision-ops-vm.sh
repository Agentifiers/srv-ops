#!/usr/bin/env bash
# Optional unattended-boot alternative to macOS OrbStack/Docker Desktop:
# Provisions a dedicated always-on Linux srv VM (`ops-personal`) on omarchy-1..3
# running 1Password Connect + Kody + Executor under systemd+Docker so a power
# flicker on winstons-mac-mini (which has no auto-login) never stalls the ops stack.
#
# winstons-mac-mini tunnels 127.0.0.1:{8080,8090,4400} -> ops-personal over SSH
# (LaunchDaemon) so fleetd continues talking strictly to 127.0.0.1.
#
#   srv-fleet/provision-ops-vm.sh [VM_NAME]
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SRV_FRONT_HOST SITE_TAILNET_DNS OP_CONNECT_VERSION OP_CONNECT_PORT \
	KODY_PORT EXECUTOR_PORT KODY_IMAGE EXECUTOR_IMAGE AGENTS_TS_NAME KODY_SERVE_PORT EXECUTOR_SERVE_PORT

VM_NAME="${1:-ops-personal}"
export AGENTS_FQDN="$AGENTS_TS_NAME.$SITE_TAILNET_DNS"
export OP_CREDENTIALS_FILE="/etc/fleet-ops/1password-credentials.json"

existing="$(ssh -o BatchMode=yes "$SRV_FRONT_HOST" list --json \
	| jq -r --arg name "$VM_NAME" '.hosts[] | select(.error == null) | .data.instances[] | select(.name == $name) | .name' || true)"

if [[ -z $existing ]]; then
	echo "==> Creating $VM_NAME via $SRV_FRONT_HOST (2 vCPU, 4 GiB RAM, 30 GiB disk)"
	ssh -o BatchMode=yes "$SRV_FRONT_HOST" new "$VM_NAME" --vcpus 2 --mem 4G --disk 30G
else
	echo "==> Reusing existing srv VM $VM_NAME"
fi

rendered="$(site_env_render "$HERE/ops-compose.yaml.example")"

ssh -o BatchMode=yes "root@$VM_NAME.$SITE_TAILNET_DNS" 'bash -euo pipefail -s' <<EOF
pacman -Sy --needed --noconfirm docker docker-compose
systemctl enable --now docker.service
install -d -m 0700 /etc/fleet-ops /opt/fleet-ops
cat >/opt/fleet-ops/compose.yaml <<'COMPOSE'
$rendered
COMPOSE
chmod 600 /opt/fleet-ops/compose.yaml
EOF

echo "==> $VM_NAME ready. Copy 0600 1password-credentials.json to root@$VM_NAME.$SITE_TAILNET_DNS:/etc/fleet-ops/1password-credentials.json"
echo "    then run: ssh root@$VM_NAME.$SITE_TAILNET_DNS 'docker compose -f /opt/fleet-ops/compose.yaml up -d'"
