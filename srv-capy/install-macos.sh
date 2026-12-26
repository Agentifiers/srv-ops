#!/bin/bash
# Install or update the Capy org dock connector on winstons-mac-mini as the
# LaunchDaemon system/srv-capy, running as the role account _srvcapy. Build the
# dispatcher first, then run this from the checkout:
#
#   go build -trimpath -o srv-capy-dispatch .     # in srv-capy/
#   sudo ./install-macos.sh
#
# The first run asks for the dock token (Capy: Settings > Organization > Docks >
# Add a dock). Re-running updates the dispatcher, the connector (CAPY_VERSION)
# and the plist and restarts the connector; it keeps the token, the sandbox
# records and running sandboxes. For a rotated token, run it with --token.
set -euo pipefail

[[ $(id -u) == 0 ]] || { echo "run with sudo" >&2; exit 1; }
new_token=0
case "$*" in
"") ;;
--token) new_token=1 ;;
*) echo "usage: $0 [--token]" >&2; exit 64 ;;
esac
cd "$(dirname "$0")"
. ../common/site-env.sh
site_env_load SRV_FRONT_HOST CAPY_IMAGE CAPY_VERSION CAPY_DISK

id=455 # role-account range: _srvfront 450, _garm 451, _tang 452, _srvorbs 453, _bazelremote 454
state=/usr/local/var/srv-capy
lib=/usr/local/lib/srv-capy
log=/usr/local/var/log/srv-capy.log
plist=/Library/LaunchDaemons/srv-capy.plist
capy=$state/.capy/bin/capy
known_hosts=/usr/local/var/srv-orbs/.ssh/known_hosts

[[ -x srv-capy-dispatch ]] || { echo "missing srv-capy-dispatch: go build -trimpath -o srv-capy-dispatch ." >&2; exit 1; }
[[ -f $known_hosts ]] || { echo "missing $known_hosts, which pins srv-front's host key" >&2; exit 1; }

if ! dscl . -read /Groups/_srvcapy >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Groups PrimaryGroupID "$id") ]] || { echo "GID $id is taken" >&2; exit 1; }
	dscl . -create /Groups/_srvcapy PrimaryGroupID "$id"
fi
if ! dscl . -read /Users/_srvcapy >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Users UniqueID "$id") ]] || { echo "UID $id is taken" >&2; exit 1; }
	dscl . -create /Users/_srvcapy UniqueID "$id"
	dscl . -create /Users/_srvcapy PrimaryGroupID "$id"
	dscl . -create /Users/_srvcapy UserShell /usr/bin/false
	dscl . -create /Users/_srvcapy NFSHomeDirectory "$state" # ssh reads ~/.ssh/known_hosts from here
	dscl . -create /Users/_srvcapy IsHidden 1
fi

install -d -o root -g wheel -m 0755 "$lib" /usr/local/var/log
install -d -o _srvcapy -g _srvcapy -m 0700 "$state" "$state/.ssh" "$state/sandboxes"
[[ -f $state/.ssh/known_hosts ]] || install -o _srvcapy -g _srvcapy -m 0600 "$known_hosts" "$state/.ssh/known_hosts"
[[ -f $log ]] || install -o _srvcapy -g _srvcapy -m 0600 /dev/null "$log"
install -o root -g wheel -m 0755 srv-capy-dispatch "$lib/srv-capy-dispatch"

as_capy() { (cd "$state" && sudo -u _srvcapy env -i HOME="$state" PATH=/usr/bin:/bin:/usr/sbin:/sbin TERM="${TERM:-dumb}" "$@"); }

# srv-front and the role account must work together before Capy is told so.
as_capy ssh -o BatchMode=yes -o ConnectTimeout=10 "$SRV_FRONT_HOST" -- node list

if [[ ! -x $capy || $(as_capy "$capy" dock version) != "$CAPY_VERSION" ]]; then
	installer=$lib/capy-install.sh # readable by _srvcapy, unlike root's temporary directory
	curl -fsSL https://downloads.capy.ai/stable/dock/install.sh -o "$installer"
	chmod 0644 "$installer"
	as_capy CAPY_DOCK_VERSION="$CAPY_VERSION" CAPY_NO_MODIFY_PATH=1 /bin/sh "$installer"
	rm -f "$installer"
fi

if ((new_token)) || [[ ! -f $state/.capy/dock-connector/config.json ]]; then
	as_capy "$capy" dock init --dispatch "$lib/srv-capy-dispatch"
fi

site_env_render launchd/srv-capy.plist >"$plist.new"
plutil -lint "$plist.new" >/dev/null
chown root:wheel "$plist.new"
chmod 0644 "$plist.new"
mv "$plist.new" "$plist"
if launchctl print system/srv-capy >/dev/null 2>&1; then
	launchctl bootout system/srv-capy
	while launchctl print system/srv-capy >/dev/null 2>&1; do sleep 1; done
fi
launchctl bootstrap system "$plist"

sleep 5
launchctl print system/srv-capy | awk '/^\tstate = /{s=$3} /^\tpid = /{p=$3} END{print "srv-capy: state=" s, "pid=" p}'
tail -n 15 "$log"
echo "log: $log"
