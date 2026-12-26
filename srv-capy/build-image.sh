#!/usr/bin/env bash
# Builds the CAPY_IMAGE (default capy-dock) srv image as a layer on srv's
# arch-base image: a reflink copy of its rootfs with Capy's sandbox image
# already in Docker's store and the guest runtime in guest/. The kernel is
# shared with arch-base. srv-capy-dispatch boots one VM per sandbox from it.
#
#   sudo ./build-image.sh
#
# Rebuild after rebuilding arch-base and after changing CAPY_VERSION, which must
# be the connector's version (`capy dock version`): the connector asks for that
# tag, and a VM without it downloads 1.7 GB before its first start. Existing VMs
# keep their own rootfs.
set -euo pipefail
# srv (user srv) must be able to read and reflink the image.
umask 022

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SRV_IMAGES_DIR CAPY_IMAGE CAPY_VERSION CAPY_IMAGE_SIZE
BASE_DIR="${BASE_DIR:-$SRV_IMAGES_DIR/arch-base}"
OUTPUT_DIR="${OUTPUT_DIR:-$SRV_IMAGES_DIR/$CAPY_IMAGE}"
sandbox_image="ghcr.io/scrapybara/capy-dock:$CAPY_VERSION"

# Docker's default seccomp profile, pinned, plus the four namespace calls
# Chrome's sandbox needs (https://docs.capy.ai/docks/docker-script).
SECCOMP_URL=https://raw.githubusercontent.com/moby/profiles/4b8214fc4971e06172938a1f1554ccff6647ee80/seccomp/default.json
SECCOMP_SHA256=6416b47770785a41ac59073cdc77d9fe98517df2799dc83ef207e622de3053f6

[[ $(id -u) == 0 ]] || { echo "run as root" >&2; exit 1; }
# In a mount namespace of its own: otherwise the /sys and /dev trees mounted into
# the image are copied into other services' namespaces, which then keep the image
# mounted after umount returns.
if [[ -z ${CAPY_BUILD_UNSHARED-} ]]; then
	CAPY_BUILD_UNSHARED=1 exec unshare --mount --propagation private "$HERE/build-image.sh"
fi

mkdir -p "$OUTPUT_DIR"
img="$OUTPUT_DIR/rootfs-base.img.new"
seccomp="$OUTPUT_DIR/seccomp.json.new"
mnt="$(mktemp -d)"
run="$(mktemp -d)"
udev_rule=/run/udev/rules.d/99-srv-image-no-automount.rules
containerd=

stop_containerd() {
	[[ -n $containerd ]] || return 0
	kill "$containerd" 2>/dev/null || true
	wait "$containerd" 2>/dev/null || true
	containerd=
}

cleanup() {
	local status=$?
	trap - EXIT
	stop_containerd
	if mountpoint -q "$mnt"; then
		umount -R "$mnt" || { echo "failed to unmount $mnt; leaving it in place" >&2; exit 1; }
	fi
	rmdir "$mnt"
	rm -rf "$udev_rule" "$seccomp" "$run"
	udevadm control --reload
	[[ $status == 0 ]] || rm -f "$img" "$OUTPUT_DIR/manifest.txt.new"
	exit "$status"
}
trap cleanup EXIT

curl -fsSL --retry 3 "$SECCOMP_URL" -o "$seccomp"
echo "$SECCOMP_SHA256  $seccomp" | sha256sum -c --quiet - \
	|| { echo "sha256 mismatch for $SECCOMP_URL" >&2; exit 1; }

# Keep desktop automounters (udisks) off the loop device while we write to it.
mkdir -p "$(dirname "$udev_rule")"
echo 'KERNEL=="loop*", ENV{UDISKS_IGNORE}="1", ENV{UDISKS_AUTO}="0"' >"$udev_rule"
udevadm control --reload

cp --reflink=always "$BASE_DIR/rootfs-base.img" "$img"
truncate -s "$CAPY_IMAGE_SIZE" "$img"
e2fsck -fp "$img"
resize2fs "$img"
mount -o loop "$img" "$mnt"

install -d "$mnt/usr/local/lib/srv-capy"
install -m 0755 "$HERE/guest/sandbox" "$mnt/usr/local/lib/srv-capy/sandbox"
install -m 0644 "$HERE/guest/capy-agent.service" "$mnt/etc/systemd/system/capy-agent.service"
jq '.syscalls += [
	{names: ["clone"], action: "SCMP_ACT_ALLOW", args: [{index: 0, value: 268435473, op: "SCMP_CMP_EQ"}]},
	{names: ["clone"], action: "SCMP_ACT_ALLOW", args: [{index: 0, value: 1879048209, op: "SCMP_CMP_EQ"}]},
	{names: ["clone"], action: "SCMP_ACT_ALLOW", args: [{index: 0, value: 536870929, op: "SCMP_CMP_EQ"}]},
	{names: ["unshare"], action: "SCMP_ACT_ALLOW", args: [{index: 0, value: 268435456, op: "SCMP_CMP_EQ"}]}
]' "$seccomp" >"$mnt/usr/local/lib/srv-capy/chrome-seccomp.json"

# Pull with the guest's own containerd into the namespace its dockerd reads.
# Never run a second dockerd for this: it shares the host's network, where it
# would replace or delete the docker0 of the host's own Docker.
mount --bind "$run" "$mnt/mnt"
mount -t proc proc "$mnt/proc"
mount --rbind /sys "$mnt/sys"
mount --rbind /dev "$mnt/dev"
mount -t tmpfs tmpfs "$mnt/run"
# Where the guest's /etc/resolv.conf points.
install -Dm0644 /etc/resolv.conf "$mnt/run/systemd/resolve/stub-resolv.conf"
chroot "$mnt" containerd --root /var/lib/containerd --state /mnt/containerd \
	--address /mnt/containerd.sock >"$run/containerd.log" 2>&1 &
containerd=$!
ctr=(chroot "$mnt" ctr --address /mnt/containerd.sock --namespace moby)
for _ in $(seq 150); do
	"${ctr[@]}" version >/dev/null 2>&1 && break
	sleep 0.2
done
"${ctr[@]}" version >/dev/null || { tail -20 "$run/containerd.log" >&2; exit 1; }
"${ctr[@]}" images pull --platform linux/amd64 "$sandbox_image" >"$run/pull.log" 2>&1 \
	|| { tail -5 "$run/pull.log" >&2; exit 1; }
digest="$("${ctr[@]}" images list "name==$sandbox_image" | awk 'NR == 2 { print $3 }')"
[[ $digest == sha256:* ]] || { echo "$sandbox_image is missing after the pull" >&2; exit 1; }
stop_containerd

{
	echo "image=$CAPY_IMAGE"
	echo "base=$BASE_DIR"
	echo "built_at=$(date --iso-8601=seconds)"
	echo "capy=$CAPY_VERSION"
	echo "sandbox_image=$sandbox_image@$digest"
	echo "docker=$(chroot "$mnt" dockerd --version)"
} >"$OUTPUT_DIR/manifest.txt.new"

umount -R "$mnt"
check="$(e2fsck -fn "$img" 2>&1)" || { printf '%s\nfilesystem check failed on %s\n' "$check" "$img" >&2; exit 1; }

mv "$img" "$OUTPUT_DIR/rootfs-base.img"
mv "$OUTPUT_DIR/manifest.txt.new" "$OUTPUT_DIR/manifest.txt"
echo "built $OUTPUT_DIR/rootfs-base.img"
cat "$OUTPUT_DIR/manifest.txt"
