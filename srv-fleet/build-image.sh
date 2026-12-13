#!/usr/bin/env bash
# Builds the zero-secret, zero-Tailscale Personal Agent Fleet srv image
# (FLEET_IMAGE, default `t3-personal`) as a thin Btrfs reflink layer on top of
# ORB_IMAGE (inheriting Google Chrome Stable, labwc, agent-browser, agent-desktop,
# pstack skills, Node/Bun/Python/Go/Docker tooling).
#
# Delta over ORB_IMAGE:
#   - Installs fleet-guest (linux/amd64) listening on AF_VSOCK :4050 (host CID 2 only).
#   - Installs wayvnc (loopback :5900 for signed-ticket takeover via fleetd) and
#     fleet-desktop.service (headed Chrome + CDP :9222, direct home-IP NAT egress).
#   - Installs Claude Code / ACP runner CLI (override with FLEET_ACP_NPM_PACKAGES).
#   - Disables amp-orb-tailscale.service, tailscaled.service, and srv-orb-guest.service
#     so VMs stay off Tailscale and vsock :4050 belongs exclusively to fleet-guest.
#   - Enables fstrim.timer for Btrfs/ext4 space reclamation.
#
# Usage:
#   sudo FLEET_GUEST_BIN=/path/to/fleet-guest-linux-amd64 srv-fleet/build-image.sh
#   sudo srv-fleet/build-image.sh   # compiles fleet-guest from FLEET_SRC_DIR if present
set -euo pipefail
umask 022

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SRV_IMAGES_DIR ORB_IMAGE FLEET_IMAGE FLEET_SRC_DIR

BASE_DIR="${BASE_DIR:-$SRV_IMAGES_DIR/$ORB_IMAGE}"
OUTPUT_DIR="${OUTPUT_DIR:-$SRV_IMAGES_DIR/$FLEET_IMAGE}"
FLEET_GUEST_BIN="${FLEET_GUEST_BIN:-}"
FLEET_ACP_NPM_PACKAGES="${FLEET_ACP_NPM_PACKAGES:-@anthropic-ai/claude-code @zed-industries/claude-code-acp}"

[[ $(id -u) == 0 ]] || { echo "run as root" >&2; exit 1; }
[[ -f $BASE_DIR/rootfs-base.img && -f $BASE_DIR/manifest.txt ]] || {
	echo "base image $BASE_DIR not found (build $ORB_IMAGE first)" >&2
	exit 1
}

staged_guest=""
if [[ -z $FLEET_GUEST_BIN ]]; then
	if [[ -x $FLEET_SRC_DIR/bin/fleet-guest-linux-amd64 ]]; then
		FLEET_GUEST_BIN="$FLEET_SRC_DIR/bin/fleet-guest-linux-amd64"
	elif [[ -f $FLEET_SRC_DIR/go.mod ]] && command -v go >/dev/null 2>&1; then
		staged_guest="$(mktemp)"
		(cd "$FLEET_SRC_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$staged_guest" ./cmd/fleet-guest)
		FLEET_GUEST_BIN="$staged_guest"
	else
		echo "set FLEET_GUEST_BIN=/path/to/fleet-guest-linux-amd64 or point FLEET_SRC_DIR at agent-fleet" >&2
		exit 1
	fi
fi
[[ -f $FLEET_GUEST_BIN ]] || { echo "fleet-guest binary not found: $FLEET_GUEST_BIN" >&2; exit 1; }

mkdir -p "$OUTPUT_DIR"
img="$OUTPUT_DIR/rootfs-base.img.new"
mnt="$(mktemp -d)"
udev_rule=/run/udev/rules.d/99-srv-fleet-image-no-automount.rules

cleanup() {
	local status=$?
	trap - EXIT
	pkill -f "gpg-agent --homedir $mnt/" 2>/dev/null || true
	if mountpoint -q "$mnt"; then
		umount -R "$mnt" || { echo "failed to unmount $mnt; leaving it in place" >&2; exit 1; }
	fi
	rmdir "$mnt"
	rm -f "$udev_rule" ${staged_guest:+"$staged_guest"}
	udevadm control --reload 2>/dev/null || true
	[[ $status == 0 ]] || rm -f "$img"
	exit "$status"
}
trap cleanup EXIT

mkdir -p "$(dirname "$udev_rule")"
echo 'KERNEL=="loop*", ENV{UDISKS_IGNORE}="1", ENV{UDISKS_AUTO}="0"' > "$udev_rule"
udevadm control --reload 2>/dev/null || true

cp --reflink=always "$BASE_DIR/rootfs-base.img" "$img"
mount -o loop "$img" "$mnt"

# Install wayvnc (for signed-ticket takeover via fleet-guest tcp_forward).
arch-chroot "$mnt" pacman -Sy --needed --noconfirm wayvnc

# Optional ACP / agent CLI packages inside the guest.
if [[ -n $FLEET_ACP_NPM_PACKAGES ]]; then
	# shellcheck disable=SC2086
	arch-chroot "$mnt" npm install -g --no-fund --no-audit $FLEET_ACP_NPM_PACKAGES
	# Provide a stable `claude-agent-acp` symlink matching fleet.toml's default acp_command.
	if [[ -x $mnt/usr/bin/claude-code-acp && ! -e $mnt/usr/local/bin/claude-agent-acp ]]; then
		ln -s /usr/bin/claude-code-acp "$mnt/usr/local/bin/claude-agent-acp"
	elif [[ -x $mnt/usr/local/bin/claude-code-acp && ! -e $mnt/usr/local/bin/claude-agent-acp ]]; then
		ln -s /usr/local/bin/claude-code-acp "$mnt/usr/local/bin/claude-agent-acp"
	fi
fi

user_owner="$(arch-chroot "$mnt" id -u user):$(arch-chroot "$mnt" id -g user)"
install -d -m 0755 -o "${user_owner%:*}" -g "${user_owner#*:}" "$mnt/workspace" "$mnt/home/user/.config/fleet-chrome"

# Install fleet-guest binary and desktop session units.
install -D -m 0755 "$FLEET_GUEST_BIN" "$mnt/usr/local/bin/fleet-guest"
install -D -m 0755 "$HERE/guest/fleet-desktop-session" "$mnt/usr/local/lib/srv/fleet-desktop-session"
install -D -m 0644 "$HERE/guest/fleet-guest.service" "$mnt/etc/systemd/system/fleet-guest.service"
install -D -m 0644 "$HERE/guest/fleet-desktop.service" "$mnt/etc/systemd/system/fleet-desktop.service"

# Enforce zero-Tailscale and exclusive vsock :4050 ownership for fleet-guest.
systemctl --root="$mnt" disable amp-orb-tailscale.service >/dev/null 2>&1 || true
systemctl --root="$mnt" disable tailscaled.service >/dev/null 2>&1 || true
systemctl --root="$mnt" disable srv-orb-guest.service >/dev/null 2>&1 || true
rm -f "$mnt/etc/amp-orb-tailscale.env"

systemctl --root="$mnt" enable fleet-guest.service >/dev/null
systemctl --root="$mnt" enable fleet-desktop.service >/dev/null
systemctl --root="$mnt" enable fstrim.timer >/dev/null 2>&1 || true

guest_sha=$(sha256sum <"$FLEET_GUEST_BIN" | cut -c1-16)
{
	echo "image=$FLEET_IMAGE"
	echo "base=$BASE_DIR"
	echo "base_built_at=$(sed -n 's/^built_at=//p' "$BASE_DIR/manifest.txt")"
	echo "built_at=$(date --iso-8601=seconds)"
	echo "fleet_guest_sha256=$guest_sha"
	echo "wayvnc=$(arch-chroot "$mnt" pacman -Q wayvnc 2>/dev/null || echo installed)"
	echo "acp_packages=$FLEET_ACP_NPM_PACKAGES"
} > "$OUTPUT_DIR/manifest.txt.new"

rm -rf "$mnt/var/cache/pacman/pkg/"* "$mnt/root/.cache"
pkill -f "gpg-agent --homedir $mnt/" 2>/dev/null || true
umount "$mnt"
e2fsck -fn "$img" >/dev/null || { echo "filesystem check failed on $img" >&2; exit 1; }

mv "$img" "$OUTPUT_DIR/rootfs-base.img"
mv "$OUTPUT_DIR/manifest.txt.new" "$OUTPUT_DIR/manifest.txt"
echo "built $OUTPUT_DIR/rootfs-base.img"
cat "$OUTPUT_DIR/manifest.txt"
