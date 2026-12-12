#!/usr/bin/env bash
set -euo pipefail

# Stage cli-proxy-api and the current installation's sha256sum in the same directory.
stage=${1:?Pass the directory containing cli-proxy-api and installed.sha256}
scripts=$(dirname -- "$0")
installed="$HOME/.local/share/cliproxyapi/cli-proxy-api"
service=cliproxyapi.service
test -x "$stage/cli-proxy-api"
read -r expected _ < "$stage/installed.sha256"
[[ "$expected" =~ ^[a-fA-F0-9]{64}$ ]]
printf '%s  %s\n' "$expected" "$installed" | sha256sum -c -
backup="$installed.before-gemini-neon-$(date +%Y%m%dT%H%M%S)"
cp -p -- "$installed" "$backup"
replacement=$(mktemp "${installed}.neon.XXXXXX")
trap 'rm -f -- "$replacement"' EXIT
install -m 755 -- "$stage/cli-proxy-api" "$replacement"
mv -f -- "$replacement" "$installed"

if systemctl --user restart "$service" &&
   bash "$scripts/catalog-check.sh" &&
   systemctl --user is-active "$service"; then
  printf 'Rollback binary saved at %s\n' "$backup"
  exit 0
fi

printf 'Live verification failed. Restoring %s\n' "$backup" >&2
install -m 755 -- "$backup" "$replacement"
mv -f -- "$replacement" "$installed"
systemctl --user restart "$service"
systemctl --user is-active "$service"
exit 1
