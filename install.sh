#!/bin/sh
# Installs, updates or removes this NX addon on a Linux host — by hand, or
# by the panel over SSH (the same way it installs a node). Run it as root.
#
#   sh install.sh --method docker --opt port=8098 --opt public_url=https://mesh.example.com:8098 --opt https=panel --opt admin_password='a long password' --panel-url https://panel.example --claim-code ABC123
#   sh install.sh --method script --version v0.0.1 --opt base_path=k3x9q2
#   sh install.sh --uninstall [--purge]
#
# --method script   the binary under a systemd unit (no Docker needed)
# --method docker   the release's compose.yml (deploy/compose.yml with the
#                   image pinned by the digest the release built)
# --version TAG     a release tag (default: the latest release)
# --binary-file F   install this archive instead of downloading one (script)
# --sha256 HEX      the archive's SHA-256, checked before it is installed: the
#                   panel hands it from the release's signed SHA256SUMS
# --opt KEY=VALUE   an answer to one of the manifest's install options; repeat.
#                   A first install with no base_path draws one;
#                   base_path= puts NX Mesh at the root.
# --panel-url URL   the panel's address, passed as NX_PANEL_URL
# --claim-code C    the one-time code the panel registers the addon with
# --uninstall       stop and remove the addon; --purge also deletes its data
#
# Running it again updates in place: the answers already given are kept
# unless --opt changes them, and the data directory is never touched.
set -eu
# What it makes is readable unless it says otherwise (the .env and the data
# are set apart by hand): a host's stricter umask would leave the service
# user unable to reach /opt/nx-addons or run bin/mesh.
umask 022

SLUG="mesh"
REPO="nx-panel/mesh"
BIN="mesh"
DIR="/opt/nx-addons/${SLUG}"
UNIT="nx-addon-${SLUG}"

METHOD=""
VERSION=""
BINARY_FILE=""
SHA256=""
PANEL_URL=""
CLAIM_CODE=""
UNINSTALL=0
PURGE=0
OPTS=""

die() { echo "install: $*" >&2; exit 1; }

while [ $# -gt 0 ]; do
	case "$1" in
	--method) METHOD="$2"; shift 2 ;;
	--version) VERSION="$2"; shift 2 ;;
	--binary-file) BINARY_FILE="$2"; shift 2 ;;
	--sha256) SHA256="$2"; shift 2 ;;
	--opt)
		case "$2" in *=*) ;; *) die "--opt takes KEY=VALUE" ;; esac
		OPTS="${OPTS}$2
"
		shift 2 ;;
	--panel-url) PANEL_URL="$2"; shift 2 ;;
	--claim-code) CLAIM_CODE="$2"; shift 2 ;;
	--uninstall) UNINSTALL=1; shift ;;
	--purge) PURGE=1; shift ;;
	*) die "unknown argument $1" ;;
	esac
done

[ "$(id -u)" = 0 ] || die "run as root"

# One EXIT trap for the run: the files it leaves to clean up.
CLEANUP=""
on_exit() {
	# shellcheck disable=SC2086 # a list of paths without spaces
	[ -z "$CLEANUP" ] || rm -rf $CLEANUP
}
trap on_exit EXIT

if [ "$UNINSTALL" = 1 ]; then
	if [ -f "/etc/systemd/system/${UNIT}.service" ]; then
		systemctl disable --now "$UNIT" 2>/dev/null || true
		rm -f "/etc/systemd/system/${UNIT}.service"
		systemctl daemon-reload
	fi
	if [ "$PURGE" = 1 ] && id "nx-${SLUG}" >/dev/null 2>&1; then
		userdel "nx-${SLUG}" 2>/dev/null || deluser "nx-${SLUG}" 2>/dev/null || true
	fi
	if [ -f "${DIR}/compose.yml" ] && command -v docker >/dev/null 2>&1; then
		docker compose -f "${DIR}/compose.yml" --env-file "${DIR}/.env" down || true
	fi
	if [ "$PURGE" = 1 ]; then
		rm -rf "$DIR"
	else
		rm -rf "${DIR}/bin" "${DIR}/compose.yml"
	fi
	echo "removed ${SLUG}"
	exit 0
fi

# The admin's password, when the command gives one, held to the rule
# NX Mesh's sign-in holds it to — 10 characters to 72 bytes — here, before
# anything is installed: NX Mesh would refuse it at its start and not start.
pw="$(printf '%s' "$OPTS" | sed -n 's/^admin_password=//p' | tail -n 1)"
if [ -n "$pw" ]; then
	n=$(printf '%s' "$pw" | LC_ALL=C tr -d '\200-\277' | wc -c)
	[ $((n)) -ge 10 ] || die "the admin password is shorter than 10 characters"
	n=$(printf '%s' "$pw" | wc -c)
	[ $((n)) -le 72 ] || die "the admin password is longer than 72 bytes (about 36 Persian or Russian letters)"
fi

# An update keeps the method the addon was installed with.
if [ -z "$METHOD" ] && [ -f "${DIR}/.method" ]; then
	METHOD="$(cat "${DIR}/.method")"
fi
case "$METHOD" in
script | docker) ;;
*) die "--method script or --method docker" ;;
esac

if [ -z "$VERSION" ]; then
	VERSION="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)"
	[ -n "$VERSION" ] || die "could not read the latest release of ${REPO}"
fi

# A first install, not an update: no answers written yet.
FRESH=1
[ ! -f "${DIR}/.env" ] || FRESH=0

mkdir -p "${DIR}/data"
# Passable, not readable, from the start and whatever happens after: the
# script method's service user reaches its data through it, and a run that
# stops on a check below leaves the running service able to.
chmod 711 "${DIR}"

# The answers go to a copy of the .env, which takes its place only once
# the checks below pass: a command refused leaves the install as it was.
ENVF="${DIR}/.env.new"
rm -f "$ENVF" "${ENVF}.tmp"
CLEANUP="${CLEANUP} ${DIR}/.env.new ${DIR}/.env.new.tmp"
[ ! -f "${DIR}/.env" ] || cp -p "${DIR}/.env" "$ENVF"

# envquote VALUE: the value as both readers of the .env take it literally —
# systemd's EnvironmentFile and docker compose's env_file. Single quotes are
# literal to both; a value holding one goes in double quotes, with \ and "
# escaped, and for compose, which expands $ inside them, $ doubled.
envquote() {
	case "$1" in
	*\'*) ;;
	*)
		printf "'%s'" "$1"
		return
		;;
	esac
	v="$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"
	[ "$METHOD" != docker ] || v="$(printf '%s' "$v" | sed 's/\$/$$/g')"
	printf '"%s"' "$v"
}

# setenv KEY VALUE: replace or add one line of the .env file.
setenv() {
	touch "$ENVF"
	chmod 600 "$ENVF"
	# The copy holds every secret written so far: made private, whatever
	# the umask.
	(umask 077 && { grep -v "^$1=" "$ENVF" >"${ENVF}.tmp" || true; })
	printf '%s=%s\n' "$1" "$(envquote "$2")" >>"${ENVF}.tmp"
	mv "${ENVF}.tmp" "$ENVF"
	chmod 600 "$ENVF" # the mv carries the temporary file's mode, not the 600 above
}

printf '%s' "$OPTS" | while IFS= read -r kv; do
	[ -n "$kv" ] || continue
	key="$(printf '%s' "${kv%%=*}" | tr 'a-z' 'A-Z')"
	setenv "NX_OPT_${key}" "${kv#*=}"
done
[ -z "$PANEL_URL" ] || setenv NX_PANEL_URL "$PANEL_URL"
[ -z "$CLAIM_CODE" ] || setenv NX_CLAIM_CODE "$CLAIM_CODE"
setenv NX_ADDON_VERSION "${VERSION#v}"

# unsetenv KEY: drop a line of the .env file.
unsetenv() {
	[ -f "$ENVF" ] || return 0
	(umask 077 && { grep -v "^$1=" "$ENVF" >"${ENVF}.tmp" || true; })
	mv "${ENVF}.tmp" "$ENVF"
	chmod 600 "$ENVF"
}

# getenv KEY: a value of the .env, its quotes taken off (setenv's quoting
# of a value with no quote in it).
getenv() {
	sed -n "s/^$1=//p" "$ENVF" 2>/dev/null | tail -n 1 | sed -e "s/^'\(.*\)'\$/\1/" -e 's/^"\(.*\)"$/\1/'
}

# The base path everything is served under: a first install the command
# gives none draws one, so NX Mesh is not where a scanner looks; an update
# keeps what the install has — none, for one from before base paths, is
# the root.
if [ "$FRESH" = 1 ] && ! grep -q '^NX_OPT_BASE_PATH=' "$ENVF"; then
	setenv NX_OPT_BASE_PATH "$(LC_ALL=C tr -dc 'a-z0-9' </dev/urandom | head -c 12)"
fi

# With HTTPS on, NX Mesh's port is its HTTPS port and nothing plain listens
# (one address, as on the panel): the public
# address names that port (443 when it names none). acme answers the CA on
# it, so it is 443; acme-http answers the CA on port 80 as well, which
# compose publishes only then.
HTTPS_MODE="$(getenv NX_OPT_HTTPS)"
PORT_NOW="$(getenv NX_OPT_PORT)"
PORT_NOW="${PORT_NOW:-8098}"
case "$HTTPS_MODE" in
panel | acme | acme-http | self-signed)
	PUBLIC="$(getenv NX_OPT_PUBLIC_URL)"
	case "$PUBLIC" in https://*) ;; *) die "https ${HTTPS_MODE} serves the public address over HTTPS: it starts with https://" ;; esac
	p="$(printf '%s' "$PUBLIC" | sed -n 's#^https://[^/]*:\([0-9][0-9]*\)\(/.*\)\{0,1\}$#\1#p')"
	[ -n "$p" ] || p=443
	# self-signed is only for a proxy in front with a real certificate,
	# which holds the public address's port itself.
	[ "$HTTPS_MODE" = self-signed ] || [ "$p" = "$PORT_NOW" ] || die "NX Mesh serves HTTPS on its port ${PORT_NOW}: the public address must name it (https://<host>:${PORT_NOW}), or give NX Mesh port ${p}"
	[ "$HTTPS_MODE" != acme ] || [ "$PORT_NOW" = 443 ] || die "acme answers the CA on port 443: give NX Mesh port 443, or choose acme-http or panel"
	# acme-http holds port 80 — 8080 in the container, where NX Mesh listens too.
	[ "$HTTPS_MODE" != acme-http ] || [ "$PORT_NOW" != 80 ] || die "acme-http answers the CA on port 80: give NX Mesh another port"
	[ "$HTTPS_MODE" != acme-http ] || [ "$METHOD" != docker ] || [ "$PORT_NOW" != 8080 ] || die "acme-http answers the CA on port 8080 inside the container: give NX Mesh another port"
	;;
esac
case "$HTTPS_MODE" in
acme-http) setenv NX_HTTP_PUBLISH "80:8080" ;;
*) setenv NX_HTTP_PUBLISH "127.0.0.1::8080" ;;
esac

# The address the port is bound on (listen): empty is every interface.
# Under systemd NX Mesh binds it itself; in a container NX Mesh listens on all
# of the container's, and compose publishes the port on this address.
LISTEN="$(getenv NX_OPT_LISTEN | tr -d '[] ')"
case "$LISTEN" in
"") unsetenv NX_PORT_PUBLISH ;;
*:*) setenv NX_PORT_PUBLISH "[${LISTEN}]:${PORT_NOW}:${PORT_NOW}" ;;
*) setenv NX_PORT_PUBLISH "${LISTEN}:${PORT_NOW}:${PORT_NOW}" ;;
esac

# The STUN responder (stun_port, UDP; 0 is off): published on every
# interface whatever the listen address, since a reverse proxy in front of
# the port carries no UDP and a node must reach STUN itself; off publishes
# a loopback port nothing uses.
STUN_NOW="$(getenv NX_OPT_STUN_PORT)"
STUN_NOW="${STUN_NOW:-3478}"
case "$STUN_NOW" in
0) setenv NX_STUN_PUBLISH "127.0.0.1::3478/udp" ;;
*) setenv NX_STUN_PUBLISH "${STUN_NOW}:${STUN_NOW}/udp" ;;
esac
[ -n "$(getenv NX_OPT_PUBLIC_URL)" ] || die "public_url is required: the address the nodes reach NX Mesh at (--opt public_url=https://<host>:${PORT_NOW})"

# commit_env makes the checked answers the install's. Each method calls it
# once its own downloads and checks have passed, so a refused run leaves
# the running install's .env as it was.
commit_env() {
	mv "$ENVF" "${DIR}/.env"
	ENVF="${DIR}/.env"
}

case "$METHOD" in
script)
	case "$(uname -m)" in
	x86_64 | amd64) ARCH=amd64 ;;
	aarch64 | arm64) ARCH=arm64 ;;
	*) die "no build of ${SLUG} for $(uname -m)" ;;
	esac
	setenv NX_DATA_DIR "${DIR}/data"
	tmp="$(mktemp -d)"
	CLEANUP="${CLEANUP} ${tmp}"
	ARCHIVE="${BIN}-linux-${ARCH}.tar.gz"
	if [ -n "$BINARY_FILE" ]; then
		# An archive the operator brought is theirs to vouch for.
		cp "$BINARY_FILE" "${tmp}/${ARCHIVE}"
	else
		base="https://github.com/${REPO}/releases/download/${VERSION}"
		curl -fsSL -o "${tmp}/${ARCHIVE}" "${base}/${ARCHIVE}"
		# The release's checksums, or nothing is installed.
		curl -fsSL -o "${tmp}/SHA256SUMS" "${base}/SHA256SUMS" || die "the release ${VERSION} has no SHA256SUMS; not installing an archive that cannot be checked"
		grep " ${ARCHIVE}\$" "${tmp}/SHA256SUMS" >"${tmp}/expected" || die "SHA256SUMS of ${VERSION} does not list ${ARCHIVE}"
		(cd "$tmp" && sha256sum -c expected >/dev/null) || die "${ARCHIVE} does not match the release's SHA256SUMS"
	fi
	if [ -n "$SHA256" ]; then
		if command -v sha256sum >/dev/null 2>&1; then
			got="$(sha256sum "${tmp}/${ARCHIVE}" | cut -d' ' -f1)"
		else
			got="$(shasum -a 256 "${tmp}/${ARCHIVE}" | cut -d' ' -f1)"
		fi
		[ "$got" = "$(printf '%s' "$SHA256" | tr 'A-F' 'a-f')" ] || die "the archive's SHA-256 is ${got}, not the ${SHA256} the release signed"
	fi
	tar -xzf "${tmp}/${ARCHIVE}" -C "$tmp"
	commit_env
	# Moving from docker, once the new install can no longer fail on a
	# download or a check: the container would keep the port.
	if [ -f "${DIR}/compose.yml" ] && command -v docker >/dev/null 2>&1; then
		docker compose -f "${DIR}/compose.yml" --env-file "${DIR}/.env" down || true
		rm -f "${DIR}/compose.yml"
	fi
	mkdir -p "${DIR}/bin"
	install -m 755 "${tmp}/${BIN}" "${DIR}/bin/${BIN}"
	# Its own user, owning only the data: the service reads its settings
	# and writes its database, nothing else of the host.
	if ! id "nx-${SLUG}" >/dev/null 2>&1; then
		useradd --system --no-create-home --home-dir "${DIR}" --shell /usr/sbin/nologin "nx-${SLUG}" 2>/dev/null ||
			adduser -S -H -h "${DIR}" -s /sbin/nologin "nx-${SLUG}" ||
			die "could not make the user nx-${SLUG}"
	fi
	chown -R "nx-${SLUG}" "${DIR}/data"
	chmod 700 "${DIR}/data"
	# systemd reads the .env as root: the service user neither reads nor
	# owns the file that configures it. It only passes through the
	# directory to its data.
	chown root "${DIR}/.env"
	chmod 600 "${DIR}/.env"
	cat >"/etc/systemd/system/${UNIT}.service" <<UNIT
[Unit]
Description=NX addon ${SLUG}
After=network-online.target
Wants=network-online.target

[Service]
User=nx-${SLUG}
EnvironmentFile=${DIR}/.env
WorkingDirectory=${DIR}
ExecStart=${DIR}/bin/${BIN}
Restart=always
RestartSec=3
# Time for the nodes' long polls to be closed and the database to be shut.
TimeoutStopSec=30
# A port under 1024 is the one privilege it keeps.
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
ReadWritePaths=${DIR}/data

[Install]
WantedBy=multi-user.target
UNIT
	systemctl daemon-reload
	systemctl enable "$UNIT" >/dev/null 2>&1
	systemctl restart "$UNIT"
	;;
docker)
	command -v docker >/dev/null 2>&1 || die "docker is not installed; use --method script"
	# The container keeps its data at /data (the image's own setting). A .env left by
	# an install by script holds the host path, which the image's user cannot make.
	unsetenv NX_DATA_DIR
	# The compose file is the release's, checked against its SHA256SUMS like
	# the script method's archive.
	tmp="$(mktemp -d)"
	CLEANUP="${CLEANUP} ${tmp}"
	base="https://github.com/${REPO}/releases/download/${VERSION}"
	curl -fsSL -o "${tmp}/compose.yml" "${base}/compose.yml" || die "the release ${VERSION} has no compose.yml"
	curl -fsSL -o "${tmp}/SHA256SUMS" "${base}/SHA256SUMS" || die "the release ${VERSION} has no SHA256SUMS; not installing a compose file that cannot be checked"
	grep " compose.yml\$" "${tmp}/SHA256SUMS" >"${tmp}/expected" || die "SHA256SUMS of ${VERSION} does not list compose.yml"
	(cd "$tmp" && sha256sum -c expected >/dev/null) || die "compose.yml does not match the release's SHA256SUMS"
	docker compose -f "${tmp}/compose.yml" --env-file "$ENVF" pull
	commit_env
	# Moving from the script method, once the new install can no longer
	# fail on a download or a check: its service would keep the port.
	if [ -f "/etc/systemd/system/${UNIT}.service" ]; then
		systemctl disable --now "$UNIT" >/dev/null 2>&1 || true
		rm -f "/etc/systemd/system/${UNIT}.service"
		systemctl daemon-reload
	fi
	# The image runs as uid 10001, and what the script method's user made
	# under data/ is the container's to read now; nobody else's.
	chown -R 10001 "${DIR}/data"
	chmod 700 "${DIR}/data"
	install -m 644 "${tmp}/compose.yml" "${DIR}/compose.yml"
	docker compose -f "${DIR}/compose.yml" --env-file "${DIR}/.env" up -d
	;;
esac
# The method, once it is the one running: a run that stopped on the way
# leaves the next one to update the method that still runs.
echo "$METHOD" >"${DIR}/.method"

echo "installed ${SLUG} ${VERSION} (${METHOD}) in ${DIR}"
BASE="$(getenv NX_OPT_BASE_PATH | tr -d /)"
PORT="$(getenv NX_OPT_PORT)"
# With HTTPS on, the admin is at the public address.
ADMIN="http://<this host>:${PORT:-8098}"
case "$HTTPS_MODE" in panel | acme | acme-http | self-signed) ADMIN="$(getenv NX_OPT_PUBLIC_URL | sed 's#/*$##')" ;; esac
echo "the admin: ${ADMIN}/${BASE}${BASE:+/ — keep the path to yourself}"
