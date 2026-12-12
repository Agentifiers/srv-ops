#!/usr/bin/env bash
# Installs or updates the agent stack on the agents host (AGENTS_TS_NAME,
# winstons-mac-mini), as the user whose Docker and agent CLIs it uses:
#
#   srv-omb/provision-desktop-hosts.sh && srv-omb/install.sh
#
# - OpenMausBot OMB_VERSION from npm in ~/.local/share/srv-ops/omb/<version>,
#   run by the LaunchAgent com.openmausbot.serve on 127.0.0.1:OMB_PORT with its
#   data in ~/.openmausbot (OMB_DATA_DIR).
# - Its engines: two Claude Code custom endpoints on CLIProxyAPI, "Kimi + Claude"
#   and "GPT"; new bots start on OMB_DEFAULT_MODEL.
# - Its MCP servers kody and executor, and the desktop hosts as Self-hosted VPS
#   servers (the first is the default).
# - Kody and Executor in Docker under $AGENTS_DIR/mcp (~/.local/share/srv-ops/agents).
# - `tailscale serve` for all three.
#
# Re-running applies changes and keeps OpenMausBot's data, the Kody and
# Executor volumes, and every sign-in.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
. "$HERE/../common/site-env.sh"
site_env_load SITE_TAILNET_DNS AGENTS_TS_NAME OMB_VERSION OMB_SERVE_PORT KODY_SERVE_PORT \
	EXECUTOR_SERVE_PORT OMB_PORT KODY_PORT EXECUTOR_PORT KODY_IMAGE EXECUTOR_IMAGE OMB_MODEL_URL \
	OMB_DEFAULT_MODEL OMB_CLAUDE_OPUS_MODEL OMB_CLAUDE_SONNET_MODEL OMB_CLAUDE_HAIKU_MODEL \
	OMB_GPT_MODEL OMB_GPT_HAIKU_MODEL OMB_DESKTOP_HOSTS

agents_dir="${AGENTS_DIR:-$HOME/.local/share/srv-ops/agents}"
export AGENTS_FQDN="$AGENTS_TS_NAME.$SITE_TAILNET_DNS"
export OMB_PUBLIC_URL="https://$AGENTS_FQDN:$OMB_SERVE_PORT"
export OMB_DATA_DIR="${OMB_DATA_DIR:-$HOME/.openmausbot}"
export OMB_CLI="$HOME/.local/share/srv-ops/omb/$OMB_VERSION/node_modules/openmausbot/cli.js"
kody_url="https://$AGENTS_FQDN:$KODY_SERVE_PORT"
executor_url="https://$AGENTS_FQDN:$EXECUTOR_SERVE_PORT"
key_file="$HOME/.config/cliproxyapi/omb-key"
plist="$HOME/Library/LaunchAgents/com.openmausbot.serve.plist"
service="gui/$(id -u)/com.openmausbot.serve"
api="http://127.0.0.1:$OMB_PORT"
hosts=(${OMB_DESKTOP_HOSTS//,/ })

die() {
	echo "$*" >&2
	exit 1
}

# The real node binary: a version manager's per-shell path disappears with the shell.
node_bin="${OMB_NODE:-$(command -v node || true)}"
[[ -n $node_bin ]] || die "no node in PATH: install Node.js 24 or newer, or set OMB_NODE"
export OMB_NODE="$(realpath "$node_bin")"
(($("$OMB_NODE" -p 'process.versions.node.split(".")[0]') >= 24)) || die "$OMB_NODE is older than Node.js 24"
command -v claude >/dev/null || die "Claude Code (claude) is not installed; the engines run it"
[[ -s $key_file ]] || die "missing $key_file: a CLIProxyAPI client key for OpenMausBot (README.md here, \"Models\")"
for name in "${hosts[@]}"; do
	ssh -G "$name" 2>/dev/null | grep -qx "hostname $name.$SITE_TAILNET_DNS" || die "no SSH alias $name: run provision-desktop-hosts.sh"
done

wait_health() { # up|down
	for _ in $(seq 150); do
		if curl -fsS -o /dev/null "$api/healthz" 2>/dev/null; then [[ $1 == up ]] && return 0; else [[ $1 == down ]] && return 0; fi
		sleep 0.2
	done
	[[ $1 == up ]] && tail -n 20 "$OMB_DATA_DIR/logs/service.log" >&2
	die "OpenMausBot did not come $1"
}
stop_omb() {
	launchctl bootout "$service" 2>/dev/null || true
	# bootout returns before launchd lets go of the label; bootstrapping it again before then fails.
	for _ in $(seq 100); do
		launchctl print "$service" >/dev/null 2>&1 || break
		sleep 0.1
	done
	wait_health down
}
start_omb() {
	launchctl bootstrap "${service%/*}" "$plist"
	wait_health up
}
omb_api() { # METHOD PATH [JSON body on stdin]
	curl -fsS -X "$1" "$api$2" -H 'content-type: application/json' ${3:+--data-binary @-}
}

# --- OpenMausBot --------------------------------------------------------------
[[ -f $OMB_CLI ]] || npm install --prefix "${OMB_CLI%/node_modules/*}" --no-fund --no-audit --omit=dev \
	"openmausbot@$OMB_VERSION" >/dev/null
# claude in ~/.local/bin, omp in ~/.bun/bin, docker (OrbStack) in /usr/local/bin.
export OMB_PATH="$HOME/.local/bin:$HOME/.bun/bin:$(dirname "$OMB_NODE"):/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin"
mkdir -p "$OMB_DATA_DIR/logs" "$(dirname "$plist")"
site_env_render "$HERE/launchd/com.openmausbot.serve.plist.example" >"$plist.new"
plutil -lint "$plist.new" >/dev/null
mv "$plist.new" "$plist"
stop_omb
start_omb

# Engines, through the server's own API (loopback is its owner). The key goes
# in on stdin, never in an argument.
endpoint() { # NAME MODEL OPUS SONNET HAIKU: create or update, print the instance id
	local name=$1 id body
	body="$(jq -n --arg name "$name" --arg url "$OMB_MODEL_URL" --rawfile token "$key_file" \
		--arg model "$2" --arg opus "$3" --arg sonnet "$4" --arg haiku "$5" \
		'{displayName: $name, baseUrl: $url, token: ($token | rtrimstr("\n")), model: $model,
		  opusModel: $opus, sonnetModel: $sonnet, haikuModel: $haiku}')"
	id="$(omb_api GET /api/instances | jq -r --arg name "$name" \
		'[.. | objects | select(.displayName? == $name and (.claudeEndpoint? != null)) | (.id // .instanceId)] | first // empty')"
	if [[ -n $id ]]; then
		omb_api PATCH "/api/instances/$id/claude-endpoint" body <<<"$body" >/dev/null
	else
		id="$(omb_api POST /api/instances/claude-endpoint body <<<"$(jq 'with_entries(select(.value != ""))' <<<"$body")" \
			| jq -r .instanceId)"
	fi
	echo "$id"
}
kimi="$(endpoint "Kimi + Claude (CLIProxyAPI)" "$OMB_DEFAULT_MODEL" "$OMB_CLAUDE_OPUS_MODEL" \
	"$OMB_CLAUDE_SONNET_MODEL" "$OMB_CLAUDE_HAIKU_MODEL")"
endpoint "GPT (CLIProxyAPI)" "$OMB_GPT_MODEL" "" "" "$OMB_GPT_HAIKU_MODEL" >/dev/null

# The rest lives in config.json, edited while the server is stopped so it cannot
# write over the change. Sign-ins and other settings are kept. New bots start
# on the default model with a desktop container on the default desktop host.
stop_omb
cfg="$OMB_DATA_DIR/config.json"
tmp="$(mktemp "$cfg.XXXXXX")"
jq --arg kimi "$kimi" --arg model "$OMB_DEFAULT_MODEL" --arg kody "$kody_url/mcp" \
	--arg executor "$executor_url/mcp" --args '
	.defaultModelSelection = {instanceId: $kimi, model: $model}
	| .newBotDefaults.profile += {modelSelection: .defaultModelSelection, computer: "cloud", cloudBackend: "vps"}
	| .mcpServers.kody = ((.mcpServers.kody // {}) + {type: "http", url: $kody})
	| .mcpServers.executor = ((.mcpServers.executor // {}) + {type: "http", url: $executor})
	| .vps = ((.vps // {}) + {sshAlias: $ARGS.positional[0]})
	| (.vpsServers // []) as $old
	| .vpsServers = [$ARGS.positional[1:][] as $h
		| (($old | map(select(.sshAlias == $h)) | first) // {name: $h, sshAlias: $h})]
' "${hosts[@]}" <"$cfg" >"$tmp"
chmod 600 "$tmp"
mv "$tmp" "$cfg"
start_omb

# --- Kody and Executor --------------------------------------------------------
mkdir -p "$agents_dir/mcp"
site_env_render "$HERE/mcp.compose.yaml.example" >"$agents_dir/mcp/compose.yaml"
docker compose -f "$agents_dir/mcp/compose.yaml" up -d --pull missing --wait --wait-timeout 300

# --- Tailnet ------------------------------------------------------------------
tailscale serve --bg --https="$OMB_SERVE_PORT" "http://127.0.0.1:$OMB_PORT" >/dev/null
tailscale serve --bg --https="$KODY_SERVE_PORT" "http://127.0.0.1:$KODY_PORT" >/dev/null
tailscale serve --bg --https="$EXECUTOR_SERVE_PORT" "http://127.0.0.1:$EXECUTOR_PORT" >/dev/null

curl -fsS -o /dev/null "$OMB_PUBLIC_URL/healthz" || die "OpenMausBot is not answering at $OMB_PUBLIC_URL"
curl -fsS -o /dev/null "$kody_url/health" || die "Kody is not answering at $kody_url"
curl -fsS -o /dev/null "$executor_url/health" || die "Executor is not answering at $executor_url"

cat <<EOF
OpenMausBot  $OMB_PUBLIC_URL  (new bots: $OMB_DEFAULT_MODEL; desktops on ${OMB_DESKTOP_HOSTS//,/, })
Kody         $kody_url/mcp
Executor     $executor_url/mcp
Pair a browser, the desktop app or a phone (srv-omb/README.md, "First start"):
  OMB_DATA_DIR=$OMB_DATA_DIR $OMB_NODE $OMB_CLI pair
EOF
