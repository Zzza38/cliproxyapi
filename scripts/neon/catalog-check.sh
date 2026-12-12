#!/usr/bin/env bash
set -euo pipefail

url=${CLIPROXY_BASE_URL:-http://127.0.0.1:8317/v1}
url=${url%/}
key_file=${CLIPROXY_API_KEY_FILE:-"$HOME/.codex/cliproxy-api-key"}
[[ -s "$key_file" ]] || { printf 'Missing API key file %s\n' "$key_file" >&2; exit 1; }
auth_header() {
  printf 'Authorization: Bearer '
  tr -d '\r\n' < "$key_file"
  printf '\n'
}
check_catalog() {
  local catalog attempt
  for attempt in {1..15}; do
    if catalog=$(auth_header | curl -fsS --max-time 8 -H @- "$url/models?client_version=0.158.0" 2>/dev/null); then
      jq -e -c '[.models[] | select(.slug | test("^gemini-4-neon(-low|-medium|-high|-xhigh)?$")) | {slug, levels: [.supported_reasoning_levels[].effort]}]
        | select(length == 1 and .[0].slug == "gemini-4-neon" and (.[0].levels|sort) == ["high","low","medium","xhigh"])' <<< "$catalog"
      return
    fi
    sleep 1
  done
  return 1
}
check_catalog
