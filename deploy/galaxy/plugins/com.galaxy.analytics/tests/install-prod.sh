#!/usr/bin/env bash
# Runs install-prod.sh against a throwaway container with the api's two stores
# and a small HTTP server in the place of the api (SPA-19155).
#
# Everything runs under umask 077: whoever installs, the api's own user has to be
# able to read the files. Needs docker, jq, curl and python3.
#
# Usage: ./tests/install-prod.sh
set -euo pipefail
umask 077
PLUGIN_DIR=$(cd "$(dirname "$0")/.." && pwd)
REPO=$(cd "$PLUGIN_DIR/../../../.." && pwd)
WORK=$(mktemp -d)
CONTAINER="paca-install-test-$$"
SERVER=""
cleanup() {
  [[ -z "$SERVER" ]] || { kill "$SERVER" && wait "$SERVER"; } 2>/dev/null || true
  docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  rm -rf "$WORK"
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; [[ ! -f "$WORK/out" ]] || cat "$WORK/out" >&2; exit 1; }

# The plugin as build.sh leaves it. The entry is far larger than a pipe holds.
COPY="$WORK/repo/deploy/galaxy/plugins/com.galaxy.analytics"
mkdir -p "$COPY/frontend/dist/assets" "$COPY/backend" "$WORK/repo/scripts"
cp "$PLUGIN_DIR"/*.sh "$PLUGIN_DIR/plugin.json" "$COPY/"
cp "$REPO/scripts/plugin-files-sha256.sh" "$WORK/repo/scripts/"
printf 'wasm' > "$COPY/backend/backend.wasm"
build() { { echo "import \"$1\";"; head -c 3000000 /dev/zero | tr '\0' ' '; } > "$COPY/frontend/dist/assets/remoteEntry.js"; }
PLUGIN_ID=$(jq -r .id "$COPY/plugin.json")

docker run -d --name "$CONTAINER" alpine:3.21 sh -c \
  'adduser -S -D app && addgroup -S app && mkdir /plugins /plugins-frontend && chown app:app /plugins /plugins-frontend && touch /ready && sleep 600' >/dev/null
for _ in $(seq 50); do docker exec "$CONTAINER" test -f /ready && break; sleep 0.2; done
docker exec "$CONTAINER" test -f /ready || fail "the container did not start"

cat > "$WORK/server.py" <<'PY'
import http.server, json, os, subprocess, sys

container, plugin, work = sys.argv[1:]
registered = []

def as_app(*command):
    return subprocess.run(["docker", "exec", "-u", "app", container, *command], capture_output=True)

class Api(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, body):
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/api/v1/plugins":
            return self.answer(200, json.dumps({"data": {"plugins": registered}}).encode())
        read = as_app("cat", "/plugins-frontend/" + self.path.removeprefix("/plugins/"))
        self.answer(404 if read.returncode else 200, read.stdout)

    def register(self, status):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        stores = ["/plugins/" + plugin, "/plugins-frontend/" + plugin]
        # Like the api: every file must be readable by its own user.
        read = as_app("sh", "-c", 'find "$@" -type f -exec cat {} + >/dev/null', "-", *stores)
        if read.returncode or os.path.exists(work + "/refuse"):
            return self.answer(409, read.stderr or b"refused")
        registered[:] = [{"id": "1", "name": plugin, "version": body["version"], "enabled": True}]
        self.answer(status, b"{}")

    def do_POST(self):
        self.register(201)

    def do_PATCH(self):
        self.register(200)

server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Api)
with open(work + "/port.tmp", "w") as f:
    f.write(str(server.server_port))
os.rename(work + "/port.tmp", work + "/port")
server.serve_forever()
PY
python3 "$WORK/server.py" "$CONTAINER" "$PLUGIN_ID" "$WORK" &
SERVER=$!
for _ in $(seq 50); do [[ -f "$WORK/port" ]] && break; sleep 0.1; done
[[ -f "$WORK/port" ]] || fail "the server did not start"

install() {
  API_URL="http://127.0.0.1:$(cat "$WORK/port")" API_KEY=test API_CONTAINER="$CONTAINER" \
    "$COPY/install-prod.sh" > "$WORK/out" 2>&1
}
installed() { # <build name>: the files in the store are of that build, with the modes they need
  local modes
  [[ "$(docker exec -u app "$CONTAINER" head -n 1 "/plugins-frontend/$PLUGIN_ID/assets/remoteEntry.js")" == "import \"$1\";" ]] \
    || fail "$2: the store does not hold build $1"
  modes=$(docker exec -u 0 "$CONTAINER" sh -c \
    'find "$@" -type d ! -perm 755; find "$@" -type f ! -perm 644' - "/plugins/$PLUGIN_ID" "/plugins-frontend/$PLUGIN_ID")
  [[ -z "$modes" ]] || fail "$2: wrong modes on $modes"
  echo "ok   $2"
}

build first
install || fail "a first installation failed"
installed first "first installation"

build second
install || fail "an update failed"
installed second "update"

build third
touch "$WORK/refuse"
! install || fail "the script succeeded although the api refused the files"
installed second "the previous files are back after a refusal"
