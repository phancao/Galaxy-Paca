#!/usr/bin/env bash
# Install/update the com.galaxy.analytics plugin on the PROD galaxy-paca stack.
#
# Prod uses named volumes (deploy/docker-compose.prod.yml):
#   backend_plugins  -> api:/plugins            (backend.wasm + plugin.json)
#   frontend_plugins -> api:/plugins-frontend   (the api serves it at /plugins/*)
# so unlike dev (bind mounts under plugins/local/), files are copied INTO the
# volumes through the running api container, then the plugin is registered
# via the admin API (which loads the stub WASM immediately — copy first!).
#
# Usage (on the prod host, after ./build.sh):
#   API_KEY=<paca-api-key> ./install-prod.sh
#
# Env overrides:
#   API_URL        (required — this estate's Paca origin, https://tasks.<domain>)
#   API_CONTAINER  (default galaxy-paca-api-1)
#   API_KEY        (required — Paca web: Settings -> API Keys)
set -euo pipefail
cd "$(dirname "$0")"

PLUGIN_ID=$(jq -r '.id' plugin.json)
PLUGIN_VERSION=$(jq -r '.version' plugin.json)
: "${API_URL:?API_URL is required: the Paca origin of THIS estate, e.g. https://tasks.<domain>}"
API_CONTAINER="${API_CONTAINER:-galaxy-paca-api-1}"
: "${API_KEY:?API_KEY is required (create one in Paca: Settings -> API Keys)}"

fail() { echo "FAIL: $*" >&2; exit 1; }
ok()   { echo "ok   $*"; }

command -v jq >/dev/null 2>&1 || fail "jq is required"
command -v docker >/dev/null 2>&1 || fail "docker is required"
[[ -f frontend/dist/assets/remoteEntry.js ]] || fail "frontend/dist/assets/remoteEntry.js missing — run ./build.sh first"
[[ -f backend/backend.wasm ]] || fail "backend/backend.wasm missing — run ./build.sh first"
docker inspect "$API_CONTAINER" >/dev/null 2>&1 || fail "container $API_CONTAINER not found (override with API_CONTAINER=...)"

# ── 1. Stage the two store layouts ───────────────────────────────────────────
STAGE=$(mktemp -d)
PREVIOUS=$(mktemp -d)
REPLACING=""
# The container's root may lack the right to delete other users' files (cap_drop),
# so they are handed to app, the owner of the stores, and app deletes them.
remove_installed() {
  docker exec -u 0 "$API_CONTAINER" sh -c \
    'for dir; do [ ! -d "$dir" ] || chown -hR app:app "$dir" || exit 1; done' - "$@" \
    && docker exec -u app "$API_CONTAINER" rm -rf "$@"
}

# Unless the api accepted the new files, the previous ones go back.
finish() {
  local status=$? store
  if [[ -n "$REPLACING" ]]; then
    for store in plugins plugins-frontend; do
      { remove_installed "/$store/$PLUGIN_ID" \
        && { [[ ! -d "$PREVIOUS/$store" ]] \
          || docker cp "$PREVIOUS/$store" "$API_CONTAINER:/$store/$PLUGIN_ID"; }; } \
        || { echo "FAIL: could not put /$store/$PLUGIN_ID back; its files are in $PREVIOUS" >&2; exit 1; }
    done
    echo "the previous files of $PLUGIN_ID are back in place" >&2
  fi
  rm -rf "$STAGE" "$PREVIOUS"
  exit "$status"
}
trap finish EXIT
./package.sh "$STAGE"

# The hashes of what was built here; the api loads the plugin only with these files.
FILES=$(../../../../scripts/plugin-files-sha256.sh --json "$STAGE/backend/$PLUGIN_ID" "$STAGE/frontend/$PLUGIN_ID" -)

# ── 2. Copy into the volumes via the api container ───────────────────────────
LIST=$(curl -fsS -H "X-API-Key: $API_KEY" "$API_URL/api/v1/plugins") \
  || fail "GET $API_URL/api/v1/plugins failed (API key? gateway?)"
UUID=$(echo "$LIST" | jq -r --arg n "$PLUGIN_ID" '.data.plugins[] | select(.name == $n) | .id' | head -n1)
for store in plugins plugins-frontend; do
  if docker exec -u 0 "$API_CONTAINER" test -d "/$store/$PLUGIN_ID"; then
    docker cp "$API_CONTAINER:/$store/$PLUGIN_ID" "$PREVIOUS/$store"
  fi
done

# Files of an earlier build have to go: the api does not load a plugin with files
# that are not in the list.
REPLACING=1
remove_installed "/plugins-frontend/$PLUGIN_ID" "/plugins/$PLUGIN_ID" \
  || fail "could not remove the previous files of $PLUGIN_ID"
docker cp "$STAGE/backend/$PLUGIN_ID"  "$API_CONTAINER:/plugins/"
docker cp "$STAGE/frontend/$PLUGIN_ID" "$API_CONTAINER:/plugins-frontend/"
ok "stores populated: /plugins/$PLUGIN_ID + /plugins-frontend/$PLUGIN_ID"

# ── 3. Register (or update) via the admin API ────────────────────────────────
MANIFEST=$(cat plugin.json)

RESP=$(mktemp)
if [[ -n "$UUID" && "$UUID" != "null" ]]; then
  echo "plugin already registered ($UUID) — updating to $PLUGIN_VERSION"
  HTTP=$(curl -sS -o "$RESP" -w '%{http_code}' -X PATCH \
    "$API_URL/api/v1/admin/plugins/$UUID" \
    -H "X-API-Key: $API_KEY" -H "Content-Type: application/json" \
    -d "{\"version\":\"$PLUGIN_VERSION\",\"manifest\":$MANIFEST,\"files_sha256\":$FILES,\"enabled\":true}")
  [[ "$HTTP" == "200" ]] || { cat "$RESP"; rm -f "$RESP"; fail "update failed (HTTP $HTTP)"; }
else
  echo "registering $PLUGIN_ID $PLUGIN_VERSION"
  HTTP=$(curl -sS -o "$RESP" -w '%{http_code}' -X POST \
    "$API_URL/api/v1/admin/plugins" \
    -H "X-API-Key: $API_KEY" -H "Content-Type: application/json" \
    -d "{\"name\":\"$PLUGIN_ID\",\"version\":\"$PLUGIN_VERSION\",\"manifest\":$MANIFEST,\"files_sha256\":$FILES,\"enabled\":true}")
  [[ "$HTTP" == "201" ]] || { cat "$RESP"; rm -f "$RESP"; fail "install failed (HTTP $HTTP)"; }
fi
rm -f "$RESP"
REPLACING=""
ok "plugin registered and enabled"

# ── 4. Verify ────────────────────────────────────────────────────────────────
# Into a file: a reader that stops early makes curl fail, and pipefail reports it.
curl -fsS -o "$STAGE/served.js" "$API_URL/plugins/$PLUGIN_ID/assets/remoteEntry.js" \
  || fail "gateway does not serve /plugins/$PLUGIN_ID/assets/remoteEntry.js"
[[ "$(head -c 6 "$STAGE/served.js")" == "import" ]] || fail "remoteEntry.js served but does not look like an ES module"
ok "gateway serves $API_URL/plugins/$PLUGIN_ID/assets/remoteEntry.js"
curl -fsS -H "X-API-Key: $API_KEY" "$API_URL/api/v1/plugins" \
  | jq -r --arg n "$PLUGIN_ID" '.data.plugins[] | select(.name == $n) | "ok   registry: \(.name) \(.version) enabled=\(.enabled)"'

cat <<EOF

Done. In the SPA (allow ~5 min for the plugins query cache, or hard-reload):
  - project sidebar shows the "Analytics" nav item (chart icon)
  - /projects/<id>/plugins/$PLUGIN_ID/analytics renders the dashboard
  - "+ Add view" on any board offers the Analytics plugin layout
Charts are computed from the caller's own session against /api/v1 — if every
panel shows an auth error, the Paca session expired: reload the SPA to refresh
the cookie, then reopen the page. See README.md.
EOF
