#!/usr/bin/env bash
# =============================================================================
# Plugin asset caching check for the paca-edge Caddyfiles (SPA-12232).
#
#   deploy/caddy/tests/plugin-cache-headers.sh deploy/caddy/Caddyfile
#   deploy/caddy/tests/plugin-cache-headers.sh deploy/caddy/Caddyfile.dev
#
# Run by .github/workflows/caddy-pr-ci.yml for every Caddyfile. Boots the
# given Caddyfile in the same image the stacks run (caddy:2-alpine) with a
# throwaway plugin tree, then asserts:
#   - a MISSING file under /plugins/ and /plugins-mcp/ answers 404 WITHOUT
#     "immutable" (Bugbase 38f43bae: a 404 pinned as immutable for 15 min at
#     the browser and the CDN edge, even once the plugin was installed);
#   - an EXISTING file under /plugins/ gets "private, no-cache": what it holds
#     depends on the tenant (SPA-19088);
#   - an EXISTING file under /plugins-mcp/ still gets "public, max-age=900,
#     immutable";
#   - /plugins/ is answered by the api alone, also where the plugin volume is
#     still mounted into the gateway (SPA-19088).
# A file server stands in for the api; web, minio and realtime do not exist
# here. Only the plugin routes are exercised. Needs docker and curl.
# =============================================================================
set -euo pipefail

CADDYFILE="${1:?usage: $0 <Caddyfile>}"
IMAGE="${CADDY_IMAGE:-caddy:2-alpine}"
PORT="${CADDY_TEST_PORT:-18080}"
NAME="paca-caddy-cache-test-$$"

CADDYFILE_ABS="$(cd "$(dirname "$CADDYFILE")" && pwd)/$(basename "$CADDYFILE")"
# CADDY_TEST_TMPDIR: a parent dir the docker daemon can bind-mount (on a Mac,
# Docker Desktop may not share the default $TMPDIR under /var/folders).
WORK="$(mktemp -d "${CADDY_TEST_TMPDIR:-${TMPDIR:-/tmp}}/caddy-test.XXXXXX")"
cleanup() {
	docker rm -f "$NAME" "$NAME-api" >/dev/null 2>&1 || true
	docker network rm "$NAME" >/dev/null 2>&1 || true
	rm -rf "$WORK"
}
trap cleanup EXIT

# Throwaway plugin tree, laid out like the mounts in docker-compose.*.yml.
mkdir -p "$WORK/plugins/demo/assets" "$WORK/plugins-mcp/demo"
echo 'export const x = 1;' >"$WORK/plugins/demo/assets/chunk-abc123.js"
echo 'export const remote = 1;' >"$WORK/plugins/demo/assets/remoteEntry.js"
echo 'export const mcp = 1;' >"$WORK/plugins-mcp/demo/mcp.js"
mkdir -p "$WORK/volume/demo/assets"
echo 'export const unchecked = 1;' >"$WORK/volume/demo/assets/only-in-volume.js"
chmod -R a+rX "$WORK"

# The production file listens on {$SITE_ADDRESS::80}; the dev file on :80.
# Both are reached through the container's port 80.
# The API answers /plugins/*; a file server stands in for it.
docker network create "$NAME" >/dev/null
docker run -d --name "$NAME-api" --network "$NAME" --network-alias api \
	-v "$WORK/plugins:/srv/plugins:ro" \
	"$IMAGE" caddy file-server --root /srv --listen :8080 >/dev/null
docker run -d --name "$NAME" --network "$NAME" \
	-p "127.0.0.1:$PORT:80" \
	-e SITE_ADDRESS=:80 \
	-v "$CADDYFILE_ABS:/etc/caddy/Caddyfile:ro" \
	-v "$WORK/volume:/var/www/plugins:ro" \
	-v "$WORK/plugins-mcp:/var/www/plugins-mcp:ro" \
	"$IMAGE" >/dev/null

for _ in $(seq 1 50); do
	if curl -sf -o /dev/null "http://127.0.0.1:$PORT/plugins/demo/assets/chunk-abc123.js"; then
		break
	fi
	sleep 0.2
done

fail=0

# check <path> <want status> <grep -E pattern that Cache-Control must match> <must NOT match>
check() {
	local path="$1" want="$2" must="$3" mustnot="$4"
	local headers status cc
	headers="$(curl -s -o /dev/null -D - "http://127.0.0.1:$PORT$path")"
	status="$(printf '%s\n' "$headers" | head -n1 | awk '{print $2}')"
	cc="$(printf '%s\n' "$headers" | grep -i '^cache-control:' | cut -d' ' -f2- | tr -d '\r' || true)"
	if [ "$status" != "$want" ]; then
		echo "FAIL $path: status $status, want $want"
		fail=1
		return
	fi
	if [ -n "$must" ] && ! printf '%s' "$cc" | grep -Eq "$must"; then
		echo "FAIL $path ($status): Cache-Control '$cc' does not match /$must/"
		fail=1
		return
	fi
	if [ -n "$mustnot" ] && printf '%s' "$cc" | grep -Eq "$mustnot"; then
		echo "FAIL $path ($status): Cache-Control '$cc' must not match /$mustnot/"
		fail=1
		return
	fi
	echo "ok   $path -> $status Cache-Control: ${cc:-<none>}"
}

check /plugins/demo/assets/chunk-abc123.js 200 '^private, no-cache$' ''
check /plugins/demo/assets/remoteEntry.js 200 '^private, no-cache$' ''
check /plugins/demo/assets/only-in-volume.js 404 '' 'immutable|max-age=[1-9]'
check /plugins-mcp/demo/mcp.js 200 'immutable' ''
check /plugins/missing/assets/chunk-zzz.js 404 '' 'immutable|max-age=[1-9]'
check /plugins/missing/assets/remoteEntry.js 404 '' 'immutable|max-age=[1-9]'
check /plugins-mcp/missing/mcp.js 404 '' 'immutable|max-age=[1-9]'

if [ "$fail" -ne 0 ]; then
	echo "--- caddy logs"
	docker logs "$NAME" 2>&1 | tail -20 || true
	exit 1
fi
echo "PASS $CADDYFILE"
