#!/bin/sh
set -eu
dir=$(dirname "$0")
case "${1-}" in
  --version) echo '2.1.283 (Claude Code)'; exit 0 ;;
  --help)
    if [ -f "$dir/unsupported" ]; then echo '--print'; exit 0; fi
    echo '--print --output-format --verbose --model --bare --safe-mode --restricted --tools --permission-mode --setting-sources --strict-mcp-config --mcp-config --disable-slash-commands --no-session-persistence'
    exit 0 ;;
esac
printf 'start\n' >> "$dir/starts"
printf '%s\n' "$@" > "$dir/args"
pwd > "$dir/cwd"
cat > "$dir/prompt"
if [ -f "$dir/hang" ]; then
  cat "$dir/start.jsonl"
  exec /bin/sleep 30
fi
cat "$dir/events.jsonl"
if [ -f "$dir/hang-after-output" ]; then
  exec /bin/sleep 30
fi
