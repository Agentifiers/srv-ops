#!/usr/bin/env bash
# Optional unattended-boot alternative to macOS OrbStack/Docker Desktop:
# Provisions a dedicated always-on Linux srv VM (`ops-personal`) on omarchy-1..3
# running Executor under systemd+Docker so a power flicker on winstons-mac-mini
# (which has no auto-login) never stalls it.
#
# winstons-mac-mini tunnels 127.0.0.1:4400 -> ops-personal over SSH
# (LaunchDaemon) so fleetd continues talking strictly to 127.0.0.1.
#
#   srv-fleet/provision-ops-vm.sh [VM_NAME]
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SRV_FRONT_HOST SITE_TAILNET_DNS EXECUTOR_PORT EXECUTOR_IMAGE AGENTS_TS_NAME EXECUTOR_SERVE_PORT

VM_NAME="${1:-ops-personal}"
export AGENTS_FQDN="$AGENTS_TS_NAME.$SITE_TAILNET_DNS"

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
install -d -m 0700 /opt/fleet-ops
cat >/opt/fleet-ops/compose.yaml <<'COMPOSE'
$rendered
COMPOSE
chmod 600 /opt/fleet-ops/compose.yaml
EOF

echo "==> $VM_NAME ready. Start Executor with: ssh root@$VM_NAME.$SITE_TAILNET_DNS 'docker compose -f /opt/fleet-ops/compose.yaml up -d'"
