#!/bin/sh
# Signs nx-addon.json. NX Mesh is an official addon, so a release carries
# NX's signature, made here before the tag is pushed, since it covers the
# version; the release workflow refuses a manifest NX did not sign. (The
# same key signs the release's SHA256SUMS in that workflow's sign job.)
#
#   scripts/sign.sh          sign in place with the key file NX_ADDON_KEY names
#   scripts/sign.sh -dev     write signed.json with the development key, for a
#                            panel built with -tags addondev:
#                            NX_MANIFEST_FILE=signed.json go run .
#
# The signature covers every field, the version included: any edit to the
# manifest means signing again.
set -eu
cd "$(dirname "$0")/.."
kit() { go run github.com/nx-panel/addon-kit/cmd/nx-addon "$@"; }

if [ "${1:-}" = "-dev" ]; then
	kit sign -dev nx-addon.json >signed.json
	kit verify signed.json
	exit 0
fi

KEY="${NX_ADDON_KEY:?set NX_ADDON_KEY to the path of the NX addon key}"
[ -f "$KEY" ] || { echo "sign: no key at $KEY (set NX_ADDON_KEY)" >&2; exit 1; }
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT
kit sign -key "$KEY" nx-addon.json >"$tmp"
[ "$(kit verify "$tmp")" = "signed by: NX" ] || { echo "sign: $KEY is not NX's addon key" >&2; exit 1; }
mv "$tmp" nx-addon.json
trap - EXIT
echo "nx-addon.json signed by NX"
