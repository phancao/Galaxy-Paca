#!/usr/bin/env bash
# Prints the SHA-256 of every file of a built plugin, the way the API records them.
#
#   plugin-files-sha256.sh [--digest|--json] <backend dir> <frontend dir> <mcp dir>
#
# Each directory is the one plugin's own, laid out as the API's plugin stores hold
# it; "-" or a missing directory means the plugin has no such part. Run it where
# the plugin was built, not on the files of the server.
#
#   (default)  one "<hash>  <path>" line per file
#   --json     the same as an object, for "files_sha256" in the admin API
#   --digest   one hash over those lines, for PLUGINS_FILES_SHA256
set -euo pipefail

usage() { sed -n '2,14p' "$0" >&2; exit 2; }

format=lines
case "${1:-}" in
	--digest | --json) format="${1#--}"; shift ;;
esac
[[ $# -eq 3 ]] || usage
backend="${1%/}" frontend="${2%/}" mcp="${3%/}"

if command -v sha256sum >/dev/null 2>&1; then
	sha256() { sha256sum | cut -d ' ' -f 1; }
else
	sha256() { shasum -a 256 | cut -d ' ' -f 1; }
fi

print_file() { printf '%s  %s\n' "$(sha256 <"$1")" "$2"; }

print_tree() { # <dir> <prefix>
	[[ -d "$1" ]] || return 0
	if [[ -n "$(find "$1" ! -type f ! -type d)" ]]; then
		echo "$1 holds something that is neither a file nor a directory" >&2
		exit 1
	fi
	find "$1" -type f | while IFS= read -r file; do
		print_file "$file" "$2/${file#"$1"/}"
	done
}

lines() {
	local file
	for file in "$backend/backend.wasm" "$backend/plugin.json" "$backend"/migrations/*.sql; do
		[[ -f "$file" ]] || continue
		print_file "$file" "backend/${file#"$backend"/}"
	done
	print_tree "$frontend" frontend
	print_tree "$mcp" mcp
}

sorted="$(lines | LC_ALL=C sort -k 2)"
[[ -n "$sorted" ]] || { echo "no plugin files found" >&2; exit 1; }

case "$format" in
	lines) printf '%s\n' "$sorted" ;;
	digest) printf '%s\n' "$sorted" | sha256 ;;
	json) printf '%s\n' "$sorted" | jq -Rn '[inputs | {key: .[66:], value: .[:64]}] | from_entries' ;;
esac
