#!/usr/bin/env bash
# =============================================================================
# Security headers on errors Caddy raises itself (SPA-12210, Bugbase 79687af7).
#
#   deploy/caddy/tests/error-security-headers.sh deploy/caddy/Caddyfile
#
# Run by .github/workflows/caddy-pr-ci.yml for every Caddyfile. A file that
# declares no Strict-Transport-Security (the plain-HTTP dev override) is
# skipped. Otherwise the file is booted in caddy:2-alpine and a 404 of the api
# under /plugins/ and of file_server under /plugins-mcp/ must carry the same security set as a
# normal response: Strict-Transport-Security, X-Content-Type-Options nosniff,
# X-Frame-Options DENY — and no Server header. Needs docker and curl.
# =============================================================================
set -euo pipefail

CADDYFILE="${1:?usage: $0 <Caddyfile>}"
IMAGE="${CADDY_IMAGE:-caddy:2-alpine}"
PORT="${CADDY_TEST_PORT:-18081}"
NAME="paca-caddy-sec-test-$$"

if ! grep -q 'Strict-Transport-Security' "$CADDYFILE"; then
	echo "skip $CADDYFILE: declares no Strict-Transport-Security"
	exit 0
fi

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

mkdir -p "$WORK/plugins/demo/assets" "$WORK/plugins-mcp/demo"
echo 'export const x = 1;' >"$WORK/plugins/demo/assets/chunk-abc123.js"
chmod -R a+rX "$WORK"

# The API answers /plugins/*; a file server stands in for it.
docker network create "$NAME" >/dev/null
docker run -d --name "$NAME-api" --network "$NAME" --network-alias api \
	-v "$WORK/plugins:/srv/plugins:ro" \
	"$IMAGE" caddy file-server --root /srv --listen :8080 >/dev/null
docker run -d --name "$NAME" --network "$NAME" \
	-p "127.0.0.1:$PORT:80" \
	-e SITE_ADDRESS=:80 \
	-v "$CADDYFILE_ABS:/etc/caddy/Caddyfile:ro" \
	-v "$WORK/plugins-mcp:/var/www/plugins-mcp:ro" \
	"$IMAGE" >/dev/null

for _ in $(seq 1 50); do
	if curl -sf -o /dev/null "http://127.0.0.1:$PORT/plugins/demo/assets/chunk-abc123.js"; then
		break
	fi
	sleep 0.2
done

fail=0

check() {
	local path="$1" want="$2"
	local headers status
	headers="$(curl -s -o /dev/null -D - "http://127.0.0.1:$PORT$path" | tr -d '\r')"
	status="$(printf '%s\n' "$headers" | head -n1 | awk '{print $2}')"
	if [ "$status" != "$want" ]; then
		echo "FAIL $path: status $status, want $want"
		fail=1
		return
	fi
	local missing=()
	printf '%s\n' "$headers" | grep -qi '^strict-transport-security: max-age=[1-9]' || missing+=("Strict-Transport-Security")
	printf '%s\n' "$headers" | grep -qi '^x-content-type-options: nosniff' || missing+=("X-Content-Type-Options")
	printf '%s\n' "$headers" | grep -qi '^x-frame-options: deny' || missing+=("X-Frame-Options")
	if printf '%s\n' "$headers" | grep -qi '^server:'; then
		missing+=("(Server header present)")
	fi
	if [ ${#missing[@]} -ne 0 ]; then
		echo "FAIL $path ($status): missing ${missing[*]}"
		fail=1
		return
	fi
	echo "ok   $path -> $status with HSTS, nosniff, DENY, no Server"
}

check /plugins/demo/assets/chunk-abc123.js 200
check /plugins/missing/assets/chunk-zzz.js 404
check /plugins-mcp/missing/mcp.js 404

if [ "$fail" -ne 0 ]; then
	echo "--- caddy logs"
	docker logs "$NAME" 2>&1 | tail -20 || true
	exit 1
fi
echo "PASS $CADDYFILE"
