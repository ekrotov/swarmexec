#!/bin/sh
# Push the generated Homebrew formula and Scoop manifest to their public
# repositories, so `brew upgrade` and `scoop update` see a new release.
#
#   ci/publish-packages.sh <tag> <packaging-dir>
#
# Environment:
#   GITHUB_TAP_REPO        owner/repo of the Homebrew tap, e.g. ekrotov/homebrew-swarmshell
#   GITHUB_SCOOP_REPO      owner/repo of the Scoop bucket, e.g. ekrotov/scoop-swarmshell
#   GITHUB_PACKAGES_TOKEN  token that may push to both (falls back to GITHUB_MIRROR_TOKEN)
#
# Each repository also gets the README generated beside the formula and the
# manifest: they hold one generated file each, so without it a visitor lands on
# a bare formula with nothing saying what the project is.
#   GIT_REMOTE_BASE        test hook: where the repos live (default https://github.com)
#
# A repository that is not configured is skipped with a note, so either one can
# be set up first. A prerelease is never published: the formula and the
# manifest name ONE version, and a release candidate must not become what
# `brew upgrade` installs.
set -eu

tag=$1
dir=$2
token=${GITHUB_PACKAGES_TOKEN:-${GITHUB_MIRROR_TOKEN:-}}
base=${GIT_REMOTE_BASE:-https://github.com}

case "$tag" in
*-*)
	echo "prerelease $tag — not published to Homebrew or Scoop"
	exit 0
	;;
esac

# publish() reads the generated files from inside a temporary clone, so their
# paths have to be absolute. Resolve the packaging directory once, here: the
# call sites used to prepend the working directory themselves, which silently
# produced /builds/project//tmp/... whenever the caller passed an absolute
# directory, and every file "was not generated".
dir=$(cd "$dir" && pwd) || exit 1

# git_logged <what> <action> <git args...>: run git and, if it fails, say why.
# git's own message is the useful part — "remote: Internal Server Error" is a
# GitHub outage, "Permission denied" a token, "rejected (fetch first)" a race —
# but it may repeat the remote URL, and the URL carries the token. So the
# message is shown with the token cut out, never raw and never not at all.
git_logged() {
	what=$1 action=$2
	shift 2
	if ! out=$(git "$@" 2>&1); then
		echo "$what: $action failed:"
		printf '%s\n' "$out" | redact | sed 's/^/    /'
		return 1
	fi
}

redact() {
	if [ -n "$token" ]; then
		# The token as a literal, whatever characters it holds.
		pat=$(printf '%s' "$token" | sed 's/[][\\.*^$|/&]/\\&/g')
		sed "s|$pat|***|g"
	else
		cat
	fi
}

# publish <repo> <what> <path to delete, or -> <src:dest> [<src:dest>...]
#
# More than one file per push, because the Homebrew tap needs two in the SAME
# commit: the formula and the formula_renames.json that points the old name at
# it. Two commits would leave a window in which an installed swarmexec maps to
# a formula that is not there yet. The delete is for the old formula file,
# which the rename replaces rather than keeps.
publish() {
	repo=$1 what=$2 drop=$3
	shift 3
	if [ -z "$repo" ]; then
		echo "$what: no repository configured — skipped"
		return 0
	fi
	[ -n "$token" ] || { echo "$what: no token (GITHUB_PACKAGES_TOKEN) — cannot push to $repo"; return 1; }
	for pair in "$@"; do
		[ -f "${pair%%:*}" ] || { echo "$what: ${pair%%:*} was not generated"; return 1; }
	done

	work=$(mktemp -d)
	url="$base/$repo.git"
	case "$base" in
	https://*) url="https://x-access-token:${token}@${base#https://}/$repo.git" ;;
	esac
	# The token is in the URL only for git's own use; the log shows the repo.
	git_logged "$what" "clone of $repo (does it exist, may the token read it?)" clone --quiet --depth 1 "$url" "$work" || { rm -rf "$work"; return 1; }
	cd "$work"
	# An empty repository has no branch yet; give it main.
	git rev-parse --verify --quiet HEAD >/dev/null || git checkout --quiet -b main
	for pair in "$@"; do
		src=${pair%%:*} dest=${pair#*:}
		mkdir -p "$(dirname "$dest")"
		cp "$src" "$dest"
		git add "$dest"
	done
	if [ "$drop" != "-" ] && [ -e "$drop" ]; then
		git rm --quiet "$drop"
	fi
	if git diff --cached --quiet; then
		echo "$what: $repo already has $tag"
	else
		git -c user.name="swarmshell release" -c user.email="noreply@cloud-surfers.de" \
			commit --quiet -m "swarmshell $tag"
		git_logged "$what" "push to $repo" push --quiet origin HEAD || { cd - >/dev/null; rm -rf "$work"; return 1; }
		echo "$what: published $tag to $repo"
	fi
	cd - >/dev/null
	rm -rf "$work"
}

rc=0
publish "${GITHUB_TAP_REPO:-}" "Homebrew" Formula/swarmexec.rb \
	"$dir/swarmshell.rb:Formula/swarmshell.rb" \
	"$dir/formula_renames.json:formula_renames.json" \
	"$dir/tap-README.md:README.md" || rc=1
# Scoop has no rename map: the old manifest stays so an installed swarmexec
# keeps updating, and it names the same binaries as the new one.
publish "${GITHUB_SCOOP_REPO:-}" "Scoop" - \
	"$dir/swarmshell.json:bucket/swarmshell.json" \
	"$dir/swarmshell.json:bucket/swarmexec.json" \
	"$dir/scoop-README.md:README.md" || rc=1
exit $rc
