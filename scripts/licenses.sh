#!/bin/sh
# Writes THIRD_PARTY_LICENSES: every module compiled into the linux build,
# its licence, and every licence and NOTICE file it carries — the root
# one and the nested ones a vendored package brings (go-licenses save
# finds them) — which is what BSD-3-Clause, MIT and Apache-2.0 §4(d) ask a
# binary release to carry. It refuses a module whose licence GPL-3.0
# cannot carry.
#
#   scripts/licenses.sh          write THIRD_PARTY_LICENSES
#   scripts/licenses.sh --check  fail when it is out of date (CI)
#
# Needs go-licenses (go install github.com/google/go-licenses/v2@v2.0.1).
set -eu
cd "$(dirname "$0")/.."

# What GPL-3.0 can carry; anything else stops the build until a person
# has looked at it. Zero-clause BSD is listed by both its SPDX id, 0BSD,
# and BSD-0-Clause, the name go-licenses v2.0.1 reports it under.
ALLOWED="Apache-2.0 BSD-2-Clause BSD-3-Clause 0BSD BSD-0-Clause ISC MIT MPL-2.0 Unlicense CC0-1.0 GPL-3.0"
SELF="github.com/nx-panel/mesh"

command -v go-licenses >/dev/null 2>&1 || PATH="$PATH:$(go env GOPATH)/bin"
command -v go-licenses >/dev/null 2>&1 || { echo "licenses: go-licenses is not installed (go install github.com/google/go-licenses/v2@v2.0.1)" >&2; exit 1; }

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# Its warnings (modules with no licence file, assembly it cannot read) go
# to its stderr, kept in a file and shown when it fails, so a failure says
# why.
if ! GOOS=linux GOARCH=amd64 go-licenses report . >"$work/report" 2>"$work/log"; then
	cat "$work/log" >&2
	exit 1
fi
if ! GOOS=linux GOARCH=amd64 go-licenses save . --ignore "$SELF" --save_path "$work/files" >/dev/null 2>"$work/log"; then
	cat "$work/log" >&2
	exit 1
fi

out="$work/out"
{
	echo "NX Mesh is free software under the GNU General Public License v3.0 (LICENSE)."
	echo "It is built on Headscale (BSD-3-Clause, internal/hscontrol/LICENSE) and the"
	echo "modules below, each under its own licence. Every licence and NOTICE file"
	echo "they carry follows the list, under the path of the package it belongs to."
	echo
	echo "Package, licence"
	echo "--------------------------------------------------------------------------------"
} >"$out"
sort "$work/report" | while IFS=, read -r pkg url lic; do
	case "$pkg" in "$SELF" | "$SELF"/*) continue ;; esac
	case " $ALLOWED " in
	*" $lic "*) ;;
	*) echo "licenses: $pkg is under $lic, which is not on the list GPL-3.0 can carry" >&2; exit 1 ;;
	esac
	echo "$pkg  $lic" >>"$out"
done
echo >>"$out"
(cd "$work/files" && find . -type f | sed 's#^\./##' | LC_ALL=C sort) | while IFS= read -r f; do
	{
		echo "================================================================================"
		echo "$f"
		echo "================================================================================"
		cat "$work/files/$f"
		echo
	} >>"$out"
done

if [ "${1:-}" = "--check" ]; then
	if ! cmp -s "$out" THIRD_PARTY_LICENSES; then
		echo "licenses: THIRD_PARTY_LICENSES is out of date; run scripts/licenses.sh" >&2
		exit 1
	fi
	echo "THIRD_PARTY_LICENSES is current"
	exit 0
fi
cp "$out" THIRD_PARTY_LICENSES
echo "wrote THIRD_PARTY_LICENSES"
