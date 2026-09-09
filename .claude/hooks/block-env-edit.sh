#!/usr/bin/env bash
# PreToolUse: refuse edits to .env files — secrets live there. Edit manually instead.
# Receives hook JSON on stdin: {"tool_name": ..., "tool_input": {"file_path": ...}}
file=$(jq -r '.tool_input.file_path // empty' 2>/dev/null)
if [ "$(basename "$file")" = ".env" ]; then
  echo "Blocked: .env holds secrets — edit it manually, not via Claude." >&2
  exit 2
fi
exit 0
