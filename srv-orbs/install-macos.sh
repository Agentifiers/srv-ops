#!/bin/bash
# Install or update the Amp orb providers (srv-orbs, srv-orbs-mobile) on
# winstons-mac-mini as LaunchDaemons running as the role account _srvorbs, next
# to srv-front and GARM. Run it with sudo from a directory holding:
#
#   srv-orb-dispatch            darwin/arm64 build (patch 0003, see README "Provider on the Mac")
#   srv-orbs.env                provider env files, as on Linux (srv-orbs.env.example plus
#   srv-orbs-mobile.env         AMP_ORB_PROVIDER_TOKEN); the state and manifest paths are
#                               rewritten here for the Mac
#   known_hosts                 srv-front's pinned SSH host key line
#   manifests/IMAGE/manifest.txt  each provider image's manifest.txt (SRV_ORB_IMAGE),
#                               from the srv backend that builds the images
#   import/                     optional: dispatch*/ state from stopped Linux providers;
#                               used only when the Mac has no state yet
#
#   sudo srv-orbs/install-macos.sh DIR
#
# Needs Homebrew bash, coreutils and flock (srv-orb-keepalive uses GNU date,
# sha256sum and flock). Re-running replaces programs, env files, manifests and
# plists and restarts the providers; dispatcher state, known_hosts and the Amp
# CLI (which updates itself) are kept. After an image rebuild alone, copying the
# new manifest.txt into $state/images/<image>/ is enough (no restart).
set -euo pipefail

[[ $(id -u) == 0 ]] || { echo "run with sudo" >&2; exit 1; }
(($# == 1)) || { echo "usage: $0 DIR" >&2; exit 64; }
here="$(cd "$(dirname "$0")" && pwd)"
cd "$1"

id=453 # role-account range: _srvfront 450, _garm 451, _tang 452
providers=(srv-orbs srv-orbs-mobile)
state=/usr/local/var/srv-orbs
etc=/usr/local/etc/srv-orbs
libexec=/usr/local/libexec/srv-orbs
amp=$state/.amp/bin/amp
path=/opt/homebrew/opt/coreutils/libexec/gnubin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin

for f in srv-orb-dispatch known_hosts "${providers[@]/%/.env}"; do
	[[ -f $f ]] || { echo "missing $f in $PWD" >&2; exit 1; }
done
for tool in /opt/homebrew/bin/bash /opt/homebrew/bin/flock /opt/homebrew/opt/coreutils/libexec/gnubin/date; do
	[[ -x $tool ]] || { echo "missing $tool: brew install bash coreutils flock" >&2; exit 1; }
done
image_of() { sed -n 's/^SRV_ORB_IMAGE=//p' "$1.env"; }
for p in "${providers[@]}"; do
	image="$(image_of "$p")"
	[[ -n $image && -f manifests/$image/manifest.txt ]] || { echo "missing manifests/$image/manifest.txt for $p" >&2; exit 1; }
done

if ! dscl . -read /Groups/_srvorbs >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Groups PrimaryGroupID "$id") ]] || { echo "GID $id is taken" >&2; exit 1; }
	dscl . -create /Groups/_srvorbs PrimaryGroupID "$id"
fi
if ! dscl . -read /Users/_srvorbs >/dev/null 2>&1; then
	[[ -z $(dscl . -search /Users UniqueID "$id") ]] || { echo "UID $id is taken" >&2; exit 1; }
	dscl . -create /Users/_srvorbs UniqueID "$id"
	dscl . -create /Users/_srvorbs PrimaryGroupID "$id"
	dscl . -create /Users/_srvorbs UserShell /usr/bin/false
	dscl . -create /Users/_srvorbs NFSHomeDirectory "$state" # ssh reads ~/.ssh/known_hosts from here
	dscl . -create /Users/_srvorbs IsHidden 1
fi

install -d -o root -g wheel -m 0755 /usr/local/bin "$libexec" /usr/local/var/log
install -d -o root -g _srvorbs -m 0750 "$etc"
install -d -o _srvorbs -g _srvorbs -m 0700 "$state" "$state/.ssh"
install -d -o root -g wheel -m 0755 "$state/images"

# Dispatcher state: import once, never overwrite (each record names its endpoint
# and backend host; srv-orb-dispatch refuses a changed endpoint).
if [[ -d import ]] && ! compgen -G "$state/dispatch*" >/dev/null; then
	cp -Rp import/dispatch* "$state/"
	chown -R _srvorbs:_srvorbs "$state"/dispatch*
	echo "imported $(cd import && echo dispatch*) from $PWD/import"
fi
[[ -f $state/.ssh/known_hosts ]] || install -o _srvorbs -g _srvorbs -m 0600 known_hosts "$state/.ssh/known_hosts"

install -o root -g wheel -m 0755 srv-orb-dispatch /usr/local/bin/srv-orb-dispatch
install -o root -g wheel -m 0755 "$here/keepalive/srv-orb-keepalive" /usr/local/bin/srv-orb-keepalive
install -o root -g wheel -m 0755 "$here/launchd/with-env" "$libexec/with-env"

for p in "${providers[@]}"; do
	image="$(image_of "$p")"
	install -d -o root -g wheel -m 0755 "$state/images/$image"
	install -o root -g wheel -m 0644 "manifests/$image/manifest.txt" "$state/images/$image/manifest.txt"
	suffix=${p#srv-orbs}
	sed -e "s|^SRV_ORB_STATE_DIR=.*|SRV_ORB_STATE_DIR=$state/dispatch$suffix|" \
		-e "s|^SRV_ORB_IMAGE_MANIFEST=.*|SRV_ORB_IMAGE_MANIFEST=$state/images/$image/manifest.txt|" \
		"$p.env" >"$etc/$p.env.new"
	chown root:_srvorbs "$etc/$p.env.new"
	chmod 0640 "$etc/$p.env.new"
	mv "$etc/$p.env.new" "$etc/$p.env"
done

if [[ ! -x $amp ]]; then
	curl -fsSL https://ampcode.com/install.sh -o "$libexec/amp-install.sh"
	sudo -u _srvorbs env HOME="$state" AMP_HOME="$state/.amp" SHELL=/bin/bash PATH="$path" \
		/bin/bash "$libexec/amp-install.sh" </dev/null
	rm -f "$libexec/amp-install.sh"
fi
[[ -x $amp ]] || { echo "Amp CLI not installed at $amp" >&2; exit 1; }

# plist LABEL ENV_FILE LOG KIND ARG...: KIND is "daemon" (kept alive) or "reap" (every 10 min).
plist() {
	local label=$1 env_file=$2 log=$3 kind=$4 arg
	shift 4
	{
		cat <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<!-- Amp orb provider on winstons-mac-mini (role account _srvorbs); installed by srv-orbs/install-macos.sh. -->
<plist version="1.0">
<dict>
	<key>Label</key><string>$label</string>
	<key>ProgramArguments</key>
	<array>
		<string>$libexec/with-env</string>
		<string>$env_file</string>
EOF
		for arg; do printf '\t\t<string>%s</string>\n' "$arg"; done
		cat <<EOF
	</array>
	<key>UserName</key><string>_srvorbs</string>
	<key>GroupName</key><string>_srvorbs</string>
	<key>EnvironmentVariables</key>
	<dict>
		<key>HOME</key><string>$state</string>
		<key>PATH</key><string>$path</string>
	</dict>
	<key>WorkingDirectory</key><string>$state</string>
	<key>Umask</key><integer>63</integer>
	<key>SoftResourceLimits</key><dict><key>Core</key><integer>0</integer></dict>
	<key>HardResourceLimits</key><dict><key>Core</key><integer>0</integer></dict>
EOF
		if [[ $kind == daemon ]]; then
			cat <<EOF
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>ThrottleInterval</key><integer>5</integer>
	<key>ExitTimeOut</key><integer>30</integer>
EOF
		else
			echo '	<key>StartInterval</key><integer>600</integer>'
		fi
		cat <<EOF
	<key>StandardOutPath</key><string>$log</string>
	<key>StandardErrorPath</key><string>$log</string>
</dict>
</plist>
EOF
	} >"/Library/LaunchDaemons/$label.plist"
	chown root:wheel "/Library/LaunchDaemons/$label.plist"
	chmod 0644 "/Library/LaunchDaemons/$label.plist"
	plutil -lint "/Library/LaunchDaemons/$label.plist" >/dev/null
}

load() {
	if launchctl print "system/$1" >/dev/null 2>&1; then
		launchctl bootout "system/$1" 2>/dev/null || true
	fi
	launchctl bootstrap system "/Library/LaunchDaemons/$1.plist"
}

for p in "${providers[@]}"; do
	log=/usr/local/var/log/$p.log
	[[ -f $log ]] || install -o _srvorbs -g _srvorbs -m 0600 /dev/null "$log"
	plist "$p" "$etc/$p.env" "$log" daemon "$amp" orb provider /usr/local/bin/srv-orb-keepalive
	plist "srv-orb-keepalive-reap.$p" "$etc/$p.env" "$log" reap /usr/local/bin/srv-orb-keepalive reap
done
for p in "${providers[@]}"; do
	load "$p"
	load "srv-orb-keepalive-reap.$p"
done

sleep 3
for p in "${providers[@]}"; do
	launchctl print "system/$p" | awk -v p="$p" '/^\tstate = /{s=$3} /^\tpid = /{n=$3} END{print p ": state=" s, "pid=" n}'
done
for p in "${providers[@]}"; do echo "log: /usr/local/var/log/$p.log"; done
