#!/usr/bin/env bash
set -euo pipefail

# Determines whether all changed files in a CI event are documentation-only.
# Outputs docs_only=true or docs_only=false to stdout and $GITHUB_OUTPUT.
# Any missing ref, new branch (all-zero before SHA), empty diff, or diff error
# safely falls back to docs_only=false so full CI runs.

is_doc_file() {
  local path="$1"
  case "$path" in
    *.md|docs/*|LICENSE|LICENSE[^/]*|.github/ISSUE_TEMPLATE/*)
      return 0
      ;;
    *)
      return 1
      ;;
  esac
}

are_all_docs() {
  local count=0
  local file
  while IFS= read -r file || [ -n "$file" ]; do
    if [ -z "$file" ]; then
      continue
    fi
    count=$((count + 1))
    if ! is_doc_file "$file"; then
      return 1
    fi
  done
  [ "$count" -gt 0 ]
}

is_zero_sha() {
  [[ "$1" =~ ^0+$ ]]
}

get_changed_files() {
  local event_name="${EVENT_NAME:-}"
  case "$event_name" in
    pull_request)
      local base="${PR_BASE:-}"
      local head="${PR_HEAD:-}"
      if [ -z "$base" ] || [ -z "$head" ] || is_zero_sha "$base" || is_zero_sha "$head"; then
        return 1
      fi
      git -c core.quotePath=false diff --name-only --no-renames "${base}...${head}"
      ;;
    push)
      local before="${PUSH_BEFORE:-}"
      local sha="${PUSH_SHA:-}"
      if [ -z "$before" ] || [ -z "$sha" ] || is_zero_sha "$before" || is_zero_sha "$sha"; then
        return 1
      fi
      git -c core.quotePath=false diff --name-only --no-renames "${before}..${sha}"
      ;;
    *)
      return 1
      ;;
  esac
}

main() {
  local docs_only="false"
  if [ "${1:-}" = "--from-stdin" ]; then
    if are_all_docs; then
      docs_only="true"
    fi
  else
    local files
    if files="$(get_changed_files)" && [ -n "$files" ]; then
      if printf '%s\n' "$files" | are_all_docs; then
        docs_only="true"
      fi
    fi
  fi

  echo "docs_only=$docs_only"
  if [ -n "${GITHUB_OUTPUT:-}" ]; then
    echo "docs_only=$docs_only" >> "$GITHUB_OUTPUT"
  fi
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
