#!/bin/sh
# Writes THIRD_PARTY_LICENSES: every module compiled into the linux build,
# its licence, and that licence's text — what BSD-3-Clause and the other
# licences ask a binary release to carry. It refuses a module
# whose licence GPL-3.0 cannot carry.
#
#   scripts/licenses.sh          write THIRD_PARTY_LICENSES
#   scripts/licenses.sh --check  fail when it is out of date (CI)
#
# Needs go-licenses (go install github.com/google/go-licenses/v2@latest).
set -eu
cd "$(dirname "$0")/.."

# What GPL-3.0 can carry; anything else stops the build until a person
# has looked at it.
ALLOWED="Apache-2.0 BSD-2-Clause BSD-3-Clause BSD-0-Clause ISC MIT MPL-2.0 Unlicense CC0-1.0 GPL-3.0"

command -v go-licenses >/dev/null 2>&1 || PATH="$PATH:$(go env GOPATH)/bin"
report="$(GOOS=linux GOARCH=amd64 go-licenses report . 2>/dev/null)"
out="$(mktemp)"
trap 'rm -f "$out"' EXIT
{
	echo "NX Mesh is free software under the GNU General Public License v3.0 (LICENSE)."
	echo "It is built on Headscale (BSD-3-Clause, internal/hscontrol/LICENSE) and the"
	echo "modules below, each under its own licence, whose text follows."
	echo
} >"$out"
seen=""
echo "$report" | sort | while IFS=, read -r pkg url lic; do
	mod="$(go list -f '{{if .Module}}{{.Module.Path}}{{end}}' "$pkg" 2>/dev/null || true)"
	[ -n "$mod" ] || mod="$pkg"
	[ "$mod" = "github.com/nx-panel/mesh" ] && continue
	case " $ALLOWED " in
	*" $lic "*) ;;
	*) echo "licenses: $mod is under $lic, which is not on the list GPL-3.0 can carry" >&2; exit 1 ;;
	esac
	case " $seen " in *" $mod "*) continue ;; esac
	seen="$seen $mod"
	dir="$(go list -m -f '{{.Dir}}' "$mod" 2>/dev/null || true)"
	file=""
	for f in LICENSE LICENSE.md LICENSE.txt LICENCE COPYING License license LICENSE-MIT; do
		if [ -f "$dir/$f" ]; then file="$dir/$f"; break; fi
	done
	{
		echo "================================================================================"
		echo "$mod — $lic"
		echo "================================================================================"
		if [ -n "$file" ]; then cat "$file"; else echo "(the licence text is at $url)"; fi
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
