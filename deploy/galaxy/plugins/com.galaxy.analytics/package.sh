#!/usr/bin/env bash
# Lay the built plugin out the way the api's plugin stores hold it:
#   <dir>/backend/<plugin id>/   backend.wasm, plugin.json, migrations/
#   <dir>/frontend/<plugin id>/  the web bundle
# install-prod.sh copies these into the stores. The hash to pin is taken from them
# as well, so both are of the same files.
#
# Usage, after ./build.sh:  ./package.sh <new or empty dir>
set -euo pipefail
[[ $# -eq 1 ]] || { echo "usage: $0 <new or empty dir>" >&2; exit 2; }
mkdir -p "$1"
OUT=$(cd "$1" && pwd)
[[ -z "$(ls -A "$OUT")" ]] || { echo "FAIL: $OUT is not empty" >&2; exit 1; }
cd "$(dirname "$0")"

PLUGIN_ID=$(jq -r '.id' plugin.json)
for built in frontend/dist/assets/remoteEntry.js backend/backend.wasm; do
  [[ -f "$built" ]] || { echo "FAIL: $built missing — run ./build.sh first" >&2; exit 1; }
done

mkdir -p "$OUT/backend/$PLUGIN_ID/migrations" "$OUT/frontend/$PLUGIN_ID"
cp backend/backend.wasm plugin.json "$OUT/backend/$PLUGIN_ID/"
cp -R frontend/dist/. "$OUT/frontend/$PLUGIN_ID/"
rm -f "$OUT/frontend/$PLUGIN_ID/index.html" "$OUT/frontend/$PLUGIN_ID/assets/remoteEntry.ssr.js"

# The api reads these as its own user, whatever umask this runs under (SPA-19155).
find "$OUT/backend" "$OUT/frontend" -type d -exec chmod 755 {} +
find "$OUT/backend" "$OUT/frontend" -type f -exec chmod 644 {} +
