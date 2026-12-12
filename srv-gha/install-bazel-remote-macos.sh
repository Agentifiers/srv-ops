#!/bin/bash
# Install or update bazel-remote on winstons-mac-mini as the LaunchDaemon
# system/bazel-remote, running as the role account _bazelremote, with its cache
# in BAZEL_REMOTE_DIR (site.env; an external volume). Run it with sudo from a
# directory holding:
#
#   bazel-remote         the darwin/arm64 release binary (README "Bazel cache on the Mac")
#   bazel-remote.plist   launchd/bazel-remote.plist, rendered by `./install.sh render`
#   htpasswd             the `ci` user's bcrypt line (write access for trusted jobs)
#
#   sudo ./install-bazel-remote-macos.sh DIR
#
# bazel-remote listens on 127.0.0.1; `tailscale serve` exposes its gRPC and
# HTTP ports on the Mac's tailnet IP (BAZEL_REMOTE_TAILNET_IP), which the runner
# image's /etc/bazel.bazelrc points at. Re-running replaces the binary, the
# password file and the plist and restarts bazel-remote; the cache is kept.
set -euo pipefail

[[ $(id -u) == 0 ]] || { echo "run with sudo" >&2; exit 1; }
(($# == 1)) || { echo "usage: $0 DIR" >&2; exit 64; }
HERE="$(cd "$(dirname "$0")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load BAZEL_REMOTE_DIR BAZEL_REMOTE_GRPC_PORT BAZEL_REMOTE_HTTP_PORT
cd "$1"

id=454 # role-account range: _srvfront 450, _garm 451, _tang 452, _srvorbs 453
etc=/usr/local/etc/bazel-remote
log=/usr/local/var/log/bazel-remote.log
plist=/Library/LaunchDaemons/bazel-remote.plist
tailscale=(/opt/homebrew/bin/tailscale --socket=/var/run/tailscaled.socket)

for f in bazel-remote bazel-remote.plist htpasswd; do
	[[ -f $f ]] || { echo "missing $f in $PWD" >&2; exit 1; }
done
plutil -lint bazel-remote.plist >/dev/null
[[ -d $(dirname "$BAZEL_REMOTE_DIR") ]] || { echo "$(dirname "$BAZEL_REMOTE_DIR") is not mounted" >&2; exit 1; }

if ! dscl . -read /Groups/_bazelremote >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Groups PrimaryGroupID "$id") ]] || { echo "GID $id is taken" >&2; exit 1; }
	dscl . -create /Groups/_bazelremote PrimaryGroupID "$id"
fi
if ! dscl . -read /Users/_bazelremote >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Users UniqueID "$id") ]] || { echo "UID $id is taken" >&2; exit 1; }
	dscl . -create /Users/_bazelremote UniqueID "$id"
	dscl . -create /Users/_bazelremote PrimaryGroupID "$id"
	dscl . -create /Users/_bazelremote UserShell /usr/bin/false
	dscl . -create /Users/_bazelremote NFSHomeDirectory /var/empty
	dscl . -create /Users/_bazelremote IsHidden 1
fi

install -d -o root -g wheel -m 0755 /usr/local/bin /usr/local/var/log
install -d -o root -g _bazelremote -m 0750 "$etc"
# A volume with ownership disabled ignores the owner and mode set here.
install -d -o _bazelremote -g _bazelremote -m 0700 "$BAZEL_REMOTE_DIR"
[[ -f $log ]] || install -o _bazelremote -g _bazelremote -m 0600 /dev/null "$log"

install -o root -g wheel -m 0755 bazel-remote /usr/local/bin/bazel-remote
install -o root -g _bazelremote -m 0640 htpasswd "$etc/htpasswd"
install -o root -g wheel -m 0644 bazel-remote.plist "$plist"

for port in "$BAZEL_REMOTE_GRPC_PORT" "$BAZEL_REMOTE_HTTP_PORT"; do
	"${tailscale[@]}" serve --bg --tcp "$port" "tcp://127.0.0.1:$port" >/dev/null
done

if launchctl print system/bazel-remote >/dev/null 2>&1; then
	launchctl bootout system/bazel-remote 2>/dev/null || true
fi
launchctl bootstrap system "$plist"

for _ in $(seq 30); do
	code=$(curl -s -o /dev/null -w '%{http_code}' "http://127.0.0.1:$BAZEL_REMOTE_HTTP_PORT/status" || true)
	[[ $code == 200 ]] && break
	sleep 1
done
launchctl print system/bazel-remote | awk '/^\tstate = /{s=$3} /^\tpid = /{p=$3} END{print "bazel-remote: state=" s, "pid=" p}'
[[ $code == 200 ]] || { echo "bazel-remote is not answering on 127.0.0.1:$BAZEL_REMOTE_HTTP_PORT; see $log" >&2; exit 1; }
echo "bazel-remote answers on 127.0.0.1:$BAZEL_REMOTE_HTTP_PORT and on the tailnet via tailscale serve"
