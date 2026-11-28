#!/bin/sh
# Fixture only. It never calls Codex or a provider.
fixture=$(dirname "$0")
if [ "$1" = "--version" ]; then
  printf 'codex-cli 0.100.0\n'
  exit 0
fi
if [ "$2" = "--help" ]; then
  if [ -f "$fixture/unsupported" ]; then
    printf '%s\n' '--json'
  else
    printf '%s\n' '--json --sandbox --ephemeral --model --config --cd'
  fi
  exit 0
fi
printf '%s\n' attempt >> "$fixture/attempts"
printf '%s\n' "$@" > "$fixture/args"
printf '%s\n' "$CODEX_HOME" > "$fixture/home"
pwd > "$fixture/cwd"
cat > "$fixture/prompt"
if [ -f "$fixture/hang" ]; then
  sleep 30 &
  printf '%s\n' "$!" > "$fixture/child"
  wait
  exit 1
fi
if [ -f "$fixture/output" ]; then
  cat "$fixture/output"
  if [ -f "$fixture/hold-exit" ]; then
    sleep 30 &
    printf '%s\n' "$!" > "$fixture/child"
    wait
  fi
  if [ -f "$fixture/kill-exit" ]; then
    kill -KILL "$$"
  fi
  if [ -f "$fixture/fail-exit" ]; then
    exit 7
  fi
  exit 0
fi
printf '%s\n' \
  '{"type":"thread.started","thread_id":"fixture-session"}' \
  '{"type":"item.completed","item":{"type":"agent_message","text":"fixture report"}}' \
  '{"type":"turn.completed","usage":{"input_tokens":7,"output_tokens":3}}'
