#!/usr/bin/env bash
# Rebuilds every srv image on this host (the image builder, omarchy-1) and
# copies the result to the other backends, so all of them run identical images:
#
#   sudo host/srv/rebuild-images.sh [HOST...]
#   sudo host/srv/rebuild-images.sh omarchy-2.tail5311f9.ts.net omarchy-3.tail5311f9.ts.net
#
# Builds into $SRV_IMAGES_DIR.next (same filesystem, so layers reflink their
# base) in dependency order: arch-base, $ORB_IMAGE-base, mobile-kernel,
# $ORB_IMAGE, $GHA_RUNNER_IMAGE, $MOBILE_ORB_IMAGE, $MOBILE_TEST_IMAGE. The live
# images stay untouched until every build has finished and every file
# $SRV_IMAGES_FILE and srv.env's SRV_BASE_* name exists in the new tree. Then
# the trees are swapped atomically (mv --exchange), here and on each HOST in
# turn; the old tree stays as $SRV_IMAGES_DIR.prev until the next run. Roll back
# a host with `sudo mv -T --exchange $SRV_IMAGES_DIR.prev $SRV_IMAGES_DIR`.
#
# Running VMs keep their own disks; new VMs and restarts use the new images.
# HOSTs are reached over SSH as the user who ran sudo, with sudo there; their
# catalogs must already equal this one (the paths are the same on every host).
# The orb providers on winstons-mac-mini hash each orb image's manifest.txt:
# copy the new ones there afterwards (srv-orbs/README.md, "Provider on the Mac").
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
. "$ROOT/common/site-env.sh"
site_env_load SRV_SRC_DIR SRV_IMAGES_DIR SRV_IMAGES_FILE ORB_IMAGE GHA_RUNNER_IMAGE MOBILE_ORB_IMAGE MOBILE_TEST_IMAGE FLEET_IMAGE

[[ $(id -u) == 0 ]] || { echo "run with sudo" >&2; exit 1; }
hosts=("$@")
user=${SUDO_USER:-}
((${#hosts[@]} == 0)) || [[ -n $user && $user != root ]] || { echo "run with sudo from your own account (HOSTs are reached as \$SUDO_USER)" >&2; exit 1; }

live=${SRV_IMAGES_DIR%/}
next=$live.next
prev=$live.prev
build=$SRV_SRC_DIR/images/arch-base/build.sh
[[ -x $build ]] || { echo "srv image build script not found at $build (SRV_SRC_DIR)" >&2; exit 1; }
mv --help | grep -q -- --exchange || { echo "mv has no --exchange (coreutils 9.5+ needed)" >&2; exit 1; }
# srv's arch-base build copies its overlay with the checkout's owner unless
# patch 0004 is applied (README: srv patches).
grep -q -- '--chown=root:root "${SCRIPT_DIR}/overlay/"' "$build" ||
	{ echo "$build lacks host/srv/patches/0004 (overlay owned by root)" >&2; exit 1; }

as_user() { sudo -u "$user" -H "$@"; }
remote() { local h=$1; shift; as_user ssh -o BatchMode=yes "$h" "$@"; }
step() { printf '\n==> %s: %s\n' "$(date +%T)" "$*"; }

# Fail before hours of building, not after.
for h in "${hosts[@]}"; do
	remote "$h" "sudo -n mv --help | grep -q -- --exchange && sudo -n cmp -s - '$SRV_IMAGES_FILE'" <"$SRV_IMAGES_FILE" ||
		{ echo "$h: unreachable, no sudo or mv --exchange, or its $SRV_IMAGES_FILE differs from this host's" >&2; exit 1; }
done

step "staging $next"
# An interrupted build can leave its rootfs (and arch-chroot's /dev, /proc and
# /sys bind mounts) mounted inside the old staging tree; rm -rf would follow them.
if findmnt -rno TARGET | grep -qF "$next/"; then
	echo "something is still mounted under $next:" >&2
	findmnt -rno TARGET | grep -F "$next/" >&2
	exit 1
fi
rm -rf "$next"
install -d -m 0755 "$next" "$next/arch-base"
# Keep the kernel tarball and the built tree: the kernel then only relinks.
[[ ! -d $live/arch-base/work ]] || cp -a --reflink=always "$live/arch-base/work" "$next/arch-base/work"
export SRV_IMAGES_DIR=$next

step "arch-base"
OUTPUT_DIR="$next/arch-base" WORK_DIR="$next/arch-base/work" "$build"
step "$ORB_IMAGE-base"
SRV_AMP_ORB=1 OUTPUT_DIR="$next/$ORB_IMAGE-base" WORK_DIR="$next/arch-base/work" "$build"
step "mobile-kernel"
"$ROOT/srv-orbs/mobile/kernel/build-kernel.sh"
step "$ORB_IMAGE"
"$ROOT/srv-orbs/build-image.sh"
step "$GHA_RUNNER_IMAGE"
"$ROOT/srv-gha/build-image.sh"
step "$MOBILE_ORB_IMAGE"
"$ROOT/srv-orbs/mobile/build-mobile-image.sh" --target orb
step "$MOBILE_TEST_IMAGE"
"$ROOT/srv-orbs/mobile/build-mobile-image.sh" --target test
if jq -e --arg img "$FLEET_IMAGE" 'has($img)' "$SRV_IMAGES_FILE" >/dev/null 2>&1; then
	step "$FLEET_IMAGE"
	"$ROOT/srv-fleet/build-image.sh"
fi

step "checking the new tree"
mapfile -t paths < <(
	jq -r '.[] | .kernel, .rootfs, (.initrd // empty)' "$SRV_IMAGES_FILE"
	sed -n 's/^SRV_BASE_\(KERNEL\|ROOTFS\|INITRD\)=//p' /etc/srv/srv.env
)
for p in "${paths[@]}"; do
	[[ $p == "$live"/* ]] || { echo "$p is outside $live" >&2; exit 1; }
	[[ -s $next${p#"$live"} ]] || { echo "missing in the new tree: $next${p#"$live"}" >&2; exit 1; }
done
while IFS= read -r img; do
	[[ -z $(losetup -j "$img") ]] || { echo "$img is still attached to a loop device" >&2; exit 1; }
done < <(find "$next" -name rootfs-base.img)

step "swapping $live on $(hostname)"
mv -T --exchange "$next" "$live"
rm -rf "$prev"
mv -T "$next" "$prev"

for h in "${hosts[@]}"; do
	step "copying to $h"
	remote "$h" "sudo -n rm -rf '$next' && sudo -n install -d -m 0755 '$next'"
	rsync -aH --sparse --numeric-ids --delete --exclude='/*/work/' --exclude='.build.lock' \
		-e "sudo -u $user -H ssh -o BatchMode=yes" --rsync-path='sudo -n rsync' "$live/" "$h:$next/"
	remote "$h" "sudo -n mv -T --exchange '$next' '$live' && sudo -n rm -rf '$prev' && sudo -n mv -T '$next' '$prev'"
done

step "done"
for img in "$ORB_IMAGE" "$MOBILE_ORB_IMAGE" "$FLEET_IMAGE"; do
	[[ -f $live/$img/manifest.txt ]] || continue
	echo "$img manifest sha256: $(sha256sum <"$live/$img/manifest.txt" | cut -c1-16)"
done
echo "copy those manifests to winstons-mac-mini (srv-orbs/README.md, \"Provider on the Mac\")"
