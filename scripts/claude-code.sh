#!/usr/bin/env bash
# Runs the real Claude Code CLI through record, replay and test, with the scripted
# model and the fake MCP server behind it. It needs `claude` on PATH, uses a throwaway
# config directory and a fake key, and costs nothing.
set -euo pipefail
cd "$(dirname "$0")/.."
dir=$(mktemp -d)
exe=""
native="$dir"
case "$(uname -s)" in MINGW* | MSYS*) exe=.exe native=$(cygpath -m "$dir") ;; esac
for v in $(env | grep -oE '^(CLAUDE|ANTHROPIC)[A-Z_]*' || true); do unset "$v"; done
export AGENTREPLAY_HMAC_KEY=local-test ANTHROPIC_API_KEY=sk-ant-not-a-real-key-000000 CLAUDE_CONFIG_DIR="$native/config"
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 DISABLE_AUTOUPDATER=1
claude=claude
[ -n "$exe" ] && claude=claude.cmd

go build -o "$native/" ./cmd/agentreplay ./examples/fakemodel ./examples/fakemcp
echo "{\"mcpServers\":{\"files\":{\"command\":\"$native/fakemcp$exe\"}}}" >"$dir/mcp.json"
"$dir/fakemodel$exe" -addr 127.0.0.1:8797 >/dev/null 2>&1 &
trap 'kill $! 2>/dev/null; rm -rf "$dir"' EXIT
sleep 1

failed=0
check() { # check <expected exit> <label> <model> <agentreplay arguments...>
	local want=$1 label=$2 model=$3 got=0
	shift 3
	"$dir/agentreplay$exe" "$@" --mcp-config "$native/mcp.json" --timeout 60s -- "$claude" \
		-p "Find the quarterly report for user u-1 and check whether it has a backup." --model "fake/$model" \
		--bare --mcp-config "{mcp_config}" --strict-mcp-config --tools "" --allowedTools mcp__files \
		>"$dir/log" 2>&1 || got=$?
	if [ "$got" = "$want" ]; then echo "ok    $label"; else
		echo "WRONG $label: exit $got, want $want"
		tail -20 "$dir/log"
		failed=1
	fi
}
up=(--anthropic-upstream http://127.0.0.1:8797)
base="$native/base.jsonl"
"$claude" --version
check 0 "record" baseline record --out "$base" "${up[@]}"
check 0 "replay offline: SAME" baseline replay --cassette "$base"
check 2 "replay with another model: INCONCLUSIVE" skip-step replay --cassette "$base"
for c in "0 reworded SAME" "1 wrong-user CHANGED" "1 skip-step CHANGED" "1 ignore-result CHANGED"; do
	read -r want model verdict <<<"$c"
	check "$want" "test $model: $verdict" "$model" test --baseline "$base" --out "$native/$model.jsonl" --policy examples/agentreplay.yaml "${up[@]}"
done
if grep -q device_id "$dir"/*.jsonl; then
	echo "WRONG a cassette holds the device id"
	failed=1
fi
exit $failed
