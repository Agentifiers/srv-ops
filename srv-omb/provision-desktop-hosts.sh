#!/usr/bin/env bash
# Creates or repairs the srv VMs that host OpenMausBot bots' desktops, one per
# name in OMB_DESKTOP_HOSTS, on the agents host (winstons-mac-mini):
#
#   srv-omb/provision-desktop-hosts.sh
#
# srv-front places a missing VM (srv's default arch image) on a backend. Each
# VM then gets Docker running and guest/omb-egress.nft, and an SSH alias of its
# own name in ~/.ssh/srv-omb.conf (Included from ~/.ssh/config) with its host
# key recorded, which is what OpenMausBot's "Self-hosted VPS" backend needs
# (`docker -H ssh://<name>`). install.sh registers the names as servers.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SITE_TAILNET_DNS SRV_FRONT_HOST OMB_DESKTOP_HOSTS OMB_DESKTOP_HOST_CPUS \
	OMB_DESKTOP_HOST_RAM OMB_DESKTOP_HOST_DISK

hosts=(${OMB_DESKTOP_HOSTS//,/ })
ssh_conf="$HOME/.ssh/srv-omb.conf"

# Aliases. An Include only applies to every host when it comes before any Host block.
mkdir -p -m 700 "$HOME/.ssh"
if ! grep -qxF "Include $ssh_conf" "$HOME/.ssh/config" 2>/dev/null; then
	tmp="$(mktemp "$HOME/.ssh/config.XXXXXX")"
	{
		echo "Include $ssh_conf"
		echo
		cat "$HOME/.ssh/config" 2>/dev/null || true
	} >"$tmp"
	chmod 600 "$tmp"
	mv "$tmp" "$HOME/.ssh/config"
fi
{
	echo "# OpenMausBot desktop hosts (srv VMs); written by srv-ops srv-omb/provision-desktop-hosts.sh."
	for name in "${hosts[@]}"; do
		printf 'Host %s\n\tHostName %s.%s\n\tUser root\n\n' "$name" "$name" "$SITE_TAILNET_DNS"
	done
} >"$ssh_conf"
chmod 600 "$ssh_conf"

# Listing fails unless every backend answers, so a VM is never created twice.
existing="$(ssh -o BatchMode=yes "$SRV_FRONT_HOST" -- --json list \
	| jq -r '.hosts[] | if .error then error("srv host \(.host): \(.error)") else .host + " " + (.data.instances[] | .name + " " + .state) end')"

for name in "${hosts[@]}"; do
	if ! awk -v n="$name" '$2 == n { found = 1 } END { exit !found }' <<<"$existing"; then
		echo "$name: creating"
		ssh -o BatchMode=yes "$SRV_FRONT_HOST" new "$name" --cpus "$OMB_DESKTOP_HOST_CPUS" \
			--ram "$OMB_DESKTOP_HOST_RAM" --rootfs-size "$OMB_DESKTOP_HOST_DISK" >/dev/null
	fi
	# The tailnet authenticates the address; OpenMausBot never accepts a host key itself.
	ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=20 "$name" true
	ssh -o BatchMode=yes "$name" 'install -d -m 0755 /etc/omb'
	ssh -o BatchMode=yes "$name" 'cat >/etc/omb/egress.nft' <"$HERE/guest/omb-egress.nft"
	ssh -o BatchMode=yes "$name" 'cat >/etc/systemd/system/omb-egress.service' <"$HERE/guest/omb-egress.service"
	ssh -o BatchMode=yes "$name" 'systemctl daemon-reload && systemctl enable --now omb-egress.service docker.service >/dev/null 2>&1 && systemctl restart omb-egress.service'
	docker -H "ssh://$name" info --format '{{.ServerVersion}} {{.NCPU}} {{.MemTotal}}' \
		| awk -v name="$name" '{ printf "%s: Docker %s, %s CPUs, %.0f GiB\n", name, $1, $2, $3 / 2^30 }'
done
