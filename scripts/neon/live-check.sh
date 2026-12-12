#!/usr/bin/env bash
set -euo pipefail

source "$(dirname -- "$0")/catalog-check.sh"
auth_header | curl -fsS --max-time 35 -H @- --json '{"model":"gemini-4-neon","input":"Reply with only OK.","reasoning":{"effort":"xhigh"},"store":false}' "$url/responses" |
  jq -e -c '{model, status, effort: .reasoning.effort, text: [.output[]?.content[]?.text? // empty]}
    | select(.model == "gemini-4-neon" and .status == "completed" and .effort == "xhigh" and (.text|length) > 0)'
