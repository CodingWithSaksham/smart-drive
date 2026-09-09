#!/usr/bin/env bash
# PostToolUse: format Go with gofmt, Python with ruff (matches Makefile fmt + pre-commit rules).
# Receives hook JSON on stdin: {"tool_name": ..., "tool_input": {"file_path": ...}}
set -u
file=$(jq -r '.tool_input.file_path // empty' 2>/dev/null)
[ -n "$file" ] || exit 0
case "$file" in
  *.go) gofmt -w "$file" ;;
  *.py)
    ruff="$(command -v ruff || echo services/model/.venv/bin/ruff)"
    "$ruff" check --fix --quiet "$file" && "$ruff" format --quiet "$file" ;;
esac
exit 0
