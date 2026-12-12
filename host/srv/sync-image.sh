#!/usr/bin/env bash
# Copies an srv image built on this backend to other backends and adds it to
# their image catalog with the same kernel and rootfs paths as here:
#
#   host/srv/sync-image.sh gha-runner omarchy-2 omarchy-3
#
# srv-front only places a VM on a host that has the requested image, so every
# backend needs it. The kernel an entry names (e.g. arch-base/vmlinux) must
# already be on the target. srv reads the catalog only at startup: restart srv
# on each target whose catalog changed (the script says which).
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../../common/site-env.sh"
site_env_load SRV_IMAGES_DIR SRV_IMAGES_FILE

(($# >= 2)) || { echo "usage: $0 IMAGE HOST..." >&2; exit 64; }
image=$1
shift
entry="$(jq -ce --arg name "$image" '.[$name]' "$SRV_IMAGES_FILE")" \
	|| { echo "$image is not in $SRV_IMAGES_FILE" >&2; exit 1; }

for host in "$@"; do
	rsync -aH --sparse --rsync-path='sudo rsync' "$SRV_IMAGES_DIR/$image/" "$host:$SRV_IMAGES_DIR/$image/"
	# ssh joins its arguments into one remote command line: quote them for it.
	ssh "$host" "sudo bash -s -- $(printf '%q ' "$image" "$entry" "$SRV_IMAGES_FILE")" <<'EOF'
set -euo pipefail
image=$1 entry=$2 file=$3
for path in $(jq -r '.kernel, .rootfs, (.initrd // empty)' <<<"$entry"); do
	[[ -e $path ]] || { echo "$(hostname): missing $path" >&2; exit 1; }
done
if jq -e --arg name "$image" --argjson entry "$entry" '.[$name] == $entry' "$file" >/dev/null; then
	echo "$(hostname): $image already in $file"
	exit 0
fi
tmp="$(mktemp "$file.XXXXXX")"
jq --arg name "$image" --argjson entry "$entry" '.[$name] = $entry' "$file" >"$tmp"
chmod --reference="$file" "$tmp"
mv "$tmp" "$file"
echo "$(hostname): added $image to $file; restart srv to load it"
EOF
done
