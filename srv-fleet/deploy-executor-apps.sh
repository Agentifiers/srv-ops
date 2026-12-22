#!/usr/bin/env bash
# Creates or updates the Executor apps in srv-fleet/executor-apps/ on the
# Executor that install-ops-macos.sh runs. Each directory is one app, named
# after the directory (which is also its slug). An app's skill-sources file
# pins GitHub skill folders that are packaged into its skills/ on each deploy,
# so reading them needs no fetch. Re-running deploys the repo's source again;
# apps that are not in the repo are left alone.
#
# Needs the executor CLI (curl -fsSL https://executor.sh/docs/install.sh | sh)
# signed in once with `executor login --host <Executor URL>`, approving All apps.
#
# srv-fleet/deploy-executor-apps.sh [APP...]
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SITE_TAILNET_DNS AGENTS_TS_NAME EXECUTOR_SERVE_PORT
export EXECUTOR_HOST="https://$AGENTS_TS_NAME.$SITE_TAILNET_DNS:$EXECUTOR_SERVE_PORT"

command -v executor >/dev/null 2>&1 || { echo "executor CLI is required: curl -fsSL https://executor.sh/docs/install.sh | sh" >&2; exit 1; }

if (($# == 0)); then
	for d in "$HERE"/executor-apps/*/; do set -- "$@" "$(basename "$d")"; done
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# package_skills BUILD_DIR SOURCES_FILE: copy each pinned source's skill folders into BUILD_DIR/skills.
package_skills() {
	local build=$1 repo ref path src skill name n=0
	while read -r repo ref path; do
		[[ -z $repo || $repo == \#* ]] && continue
		src="$tmp/src-$((n++))"
		git init -q "$src"
		git -C "$src" sparse-checkout set "$path"
		git -C "$src" fetch -q --depth 1 --filter=blob:none "https://github.com/$repo.git" "$ref"
		git -C "$src" checkout -q FETCH_HEAD
		for skill in "$src/$path"/*/; do
			[[ -f $skill/SKILL.md ]] || continue
			name="$(basename "$skill")"
			[[ ! -e $build/skills/$name ]] || { echo "skill $name comes from two sources" >&2; exit 1; }
			mkdir -p "$build/skills"
			cp -R "$skill" "$build/skills/$name"
		done
	done <"$2"
}

framework="$(executor apps framework | jq -er .version)"
apps="$(executor apps list)"

for slug in "$@"; do
	dir="$HERE/executor-apps/$slug"
	pinned="$(jq -er .dependencies.apps "$dir/package.json")"
	[[ $pinned == "$framework" ]] || {
		echo "$slug: package.json pins apps $pinned, but $EXECUTOR_HOST runs $framework; set dependencies.apps to $framework" >&2
		exit 1
	}
	build="$tmp/$slug"
	cp -R "$dir" "$build"
	[[ ! -f $dir/skill-sources ]] || package_skills "$build" "$dir/skill-sources"

	id="$(jq -r --arg slug "$slug" '.[] | select(.slug == $slug) | .id' <<<"$apps")"
	if [[ -z $id ]]; then
		echo "==> Creating $slug"
		id="$(executor apps create --name "$slug" --files "$build" | jq -er .id)"
	fi
	echo "==> Deploying $slug ($id)"
	executor apps deploy --app "$id" --files "$build" --message "srv-ops $(git -C "$HERE" rev-parse --short HEAD)" >/dev/null
	skills="$(executor skills --app "$slug")"
	echo "$slug: $(jq '.skills | length' <<<"$skills") skills"
done
