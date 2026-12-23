#!/bin/bash
# Install or update srv-openbot as the LaunchAgent gui/<uid>/srv-openbot of the
# user who runs OpenBot. Its socket is open to that user only, so run this as
# that user, without sudo, after building the binary:
#
#   go build -trimpath -o srv-openbot ./cmd/srv-openbot
#   ./install-macos.sh [BINARY]          # default ./srv-openbot next to this script
#
# The first run renders config.toml.example with ../site.env to
# ~/.config/srv-openbot/config.toml. Re-running replaces the binary and the
# plist and restarts the daemon; the config and the sandbox records are kept,
# and VMs keep running. omp sessions that run through the old binary go on with
# it until they end.
set -euo pipefail

[[ $(id -u) != 0 ]] || { echo "run as the user who runs OpenBot, without sudo" >&2; exit 1; }
(($# <= 1)) || { echo "usage: $0 [BINARY]" >&2; exit 64; }
HERE="$(cd "$(dirname "$0")" && pwd)"
. "$HERE/../common/site-env.sh"

binary=${1:-$HERE/srv-openbot}
bin=$HOME/.local/bin/srv-openbot
config=$HOME/.config/srv-openbot/config.toml
log=$HOME/Library/Logs/srv-openbot.log
plist=$HOME/Library/LaunchAgents/srv-openbot.plist
domain=gui/$(id -u)

[[ -f $binary ]] || { echo "missing $binary; build it first (see the top of $0)" >&2; exit 1; }

if [[ ! -f $config ]]; then
	site_env_load SRV_FRONT_HOST SRV_OPENBOT_IMAGE
	rendered=$(site_env_render "$HERE/config.toml.example")
	install -d -m 0700 "$(dirname "$config")"
	(umask 077 && printf '%s\n' "$rendered" >"$config")
	echo "wrote $config; every agent stays local until you give it a mode there"
fi

rendered=$(site_env_render "$HERE/launchd/srv-openbot.plist")
plutil -lint - <<<"$rendered" >/dev/null
install -d -m 0755 "$(dirname "$bin")" "$(dirname "$plist")" "$(dirname "$log")"

if launchctl print "$domain/srv-openbot" >/dev/null 2>&1; then
	launchctl bootout "$domain/srv-openbot" 2>/dev/null || true
	for _ in $(seq 40); do # bootout returns before the daemon has exited
		launchctl print "$domain/srv-openbot" >/dev/null 2>&1 || break
		sleep 1
	done
fi
install -m 0755 "$binary" "$bin"
printf '%s\n' "$rendered" >"$plist"
launchctl bootstrap "$domain" "$plist"

for _ in $(seq 30); do
	"$bin" status >/dev/null 2>&1 && break
	sleep 1
done
launchctl print "$domain/srv-openbot" | awk '/^\tstate = /{s=$3} /^\tpid = /{p=$3} END{print "srv-openbot: state=" s, "pid=" p}'
"$bin" status || { echo "srv-openbot is not answering; see $log" >&2; exit 1; }
echo "OpenBot's environment needs OPENBOT_SANDBOX_ACP=$bin and the other variables in $HERE/README.md (\"Install\")"
