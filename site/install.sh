#!/bin/sh
# swarmshell installer — downloads the client binary for this machine, verifies
# it against the release's SHA256SUMS, and puts it on your PATH.
#
#   curl -fsSL https://swarmshell.dev/install.sh | sh
#
# Read it first if you like; that is the point of keeping it short. Everything
# below is a function, and nothing runs until the last line, so a download cut
# off half way executes nothing.
#
# Environment:
#   SWARMSHELL_VERSION     a release tag, e.g. v1.19.2 (default: the latest)
#   SWARMSHELL_INSTALL_DIR where to put the binary (default: /usr/local/bin if
#                          writable, else ~/.local/bin)
#   SWARMSHELL_BASE_URL    download from this directory instead — a mirror that
#                          holds the release's binaries and its SHA256SUMS
#
# It never uses sudo, never edits shell profiles, and refuses to install a
# binary it could not verify. Windows: download swarmshell-windows-amd64.exe
# from the releases page instead.

set -eu

# The binaries are published as GitHub release assets (the GitLab project at
# gitlab.logle.io/cs-public/swarm-remote-exec is where the code lives).
RELEASES="https://github.com/ekrotov/swarmexec/releases"

# The client was called swarmexec before v2.0.0. Its variables are still read,
# so a pinned install in someone's script keeps working; resolve each pair once
# here rather than in three places.
VERSION="${SWARMSHELL_VERSION:-${SWARMEXEC_VERSION:-}}"
INSTALL_DIR="${SWARMSHELL_INSTALL_DIR:-${SWARMEXEC_INSTALL_DIR:-}}"
BASE_URL="${SWARMSHELL_BASE_URL:-${SWARMEXEC_BASE_URL:-}}"

say() { printf '%s\n' "$*" >&2; }
die() { say "swarmshell install: $*"; exit 1; }

platform() {
	os=$(uname -s)
	arch=$(uname -m)
	case "$os" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "unsupported OS '$os' (Linux and macOS only; Windows: use the .exe from $RELEASES)" ;;
	esac
	case "$arch" in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) die "unsupported architecture '$arch' (amd64 and arm64 only)" ;;
	esac
	printf 'swarmshell-%s-%s' "$os" "$arch"
}

base_url() {
	if [ -n "$BASE_URL" ]; then
		printf '%s' "${BASE_URL%/}"
	elif [ -n "$VERSION" ]; then
		printf '%s/download/%s' "$RELEASES" "$VERSION"
	else
		printf '%s/latest/download' "$RELEASES"
	fi
}

fetch() { # url dest
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		die "needs curl or wget"
	fi
}

sha256() { # file
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d' ' -f1
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | cut -d' ' -f1
	else
		die "needs sha256sum or shasum to verify the download — refusing to install an unverified binary"
	fi
}

install_dir() {
	if [ -n "$INSTALL_DIR" ]; then
		printf '%s' "$INSTALL_DIR"
	elif [ -w /usr/local/bin ]; then
		printf '/usr/local/bin'
	else
		printf '%s/.local/bin' "$HOME"
	fi
}

main() {
	name=$(platform)
	url=$(base_url)
	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT INT TERM

	say "downloading $name ${VERSION:-(latest)}"
	fetch "$url/$name" "$tmp/$name" || die "download failed: $url/$name"
	fetch "$url/SHA256SUMS" "$tmp/SHA256SUMS" || die "download failed: $url/SHA256SUMS"

	want=$(awk -v n="$name" '$2 == n || $2 == "*"n { print $1 }' "$tmp/SHA256SUMS")
	[ -n "$want" ] || die "$name is not listed in SHA256SUMS"
	got=$(sha256 "$tmp/$name")
	[ "$got" = "$want" ] || die "checksum mismatch for $name (got $got, want $want) — not installing"
	say "checksum ok"

	dir=$(install_dir)
	mkdir -p "$dir" || die "cannot create $dir (set SWARMSHELL_INSTALL_DIR)"
	chmod 0755 "$tmp/$name"
	mv "$tmp/$name" "$dir/swarmshell" || die "cannot write $dir/swarmshell (set SWARMSHELL_INSTALL_DIR, or run with sudo yourself)"
	say "installed $("$dir/swarmshell" --version 2>/dev/null || echo swarmshell) to $dir/swarmshell"

	# The client was called swarmexec before v2.0.0. A link keeps an existing
	# script, alias or cron entry working; it is not an error when it cannot be
	# written, because the install itself has already succeeded.
	if ln -sf swarmshell "$dir/swarmexec" 2>/dev/null; then
		say "linked $dir/swarmexec -> swarmshell (the old name, for now)"
	fi

	case ":$PATH:" in
	*":$dir:"*) ;;
	*) say "note: $dir is not on your PATH — add it, e.g. export PATH=\"$dir:\$PATH\"" ;;
	esac
}

main "$@"
