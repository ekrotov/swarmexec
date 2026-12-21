#!/bin/sh
# Point the pre-v2.0.0 Homebrew tap and Scoop bucket at their successors.
#
#   GITHUB_PACKAGES_TOKEN=... ci/retire-old-package-repos.sh
#
# Environment:
#   GITHUB_OLD_TAP_REPO    default ekrotov/homebrew-swarmexec
#   GITHUB_OLD_SCOOP_REPO  default ekrotov/scoop-swarmexec
#   NEW_TAP                default ekrotov/swarmshell   (Homebrew tap name:
#                          the repo is ekrotov/homebrew-swarmshell, and brew
#                          always strips that prefix)
#   NEW_SCOOP_REPO         default ekrotov/scoop-swarmshell
#   GITHUB_PACKAGES_TOKEN  token that may push to both old repos
#   GIT_REMOTE_BASE        test hook: where the repos live (default https://github.com)
#
# Run once, by hand. The releases themselves publish to the NEW repositories;
# this only leaves a forwarding address in the old ones. It is idempotent:
# a second run finds nothing to commit and says so.
#
# Homebrew can forward on its own. tap_migrations.json maps a formula name to
# the tap that now owns it, so `brew upgrade` moves an installed swarmexec or
# swarmshell across by itself — which is why the old tap's formula is deleted
# in the same commit: while it is there, brew keeps installing from here and
# never looks at the migration.
#
# Scoop cannot. It has no migration mechanism at all, so the old manifests stay
# where they are, frozen at the last version this bucket saw, with a note that
# scoop prints telling the user which bucket to add. Anyone who ignores it
# keeps that version and gets no more updates — that is the whole reason the
# note exists.
set -eu

old_tap=${GITHUB_OLD_TAP_REPO:-ekrotov/homebrew-swarmexec}
old_scoop=${GITHUB_OLD_SCOOP_REPO:-ekrotov/scoop-swarmexec}
new_tap=${NEW_TAP:-ekrotov/swarmshell}
new_scoop=${NEW_SCOOP_REPO:-ekrotov/scoop-swarmshell}
token=${GITHUB_PACKAGES_TOKEN:-${GITHUB_MIRROR_TOKEN:-}}
base=${GIT_REMOTE_BASE:-https://github.com}

[ -n "$token" ] || { echo "no GITHUB_PACKAGES_TOKEN — cannot push" >&2; exit 1; }

note="swarmexec is now swarmshell. This bucket is no longer updated. Run: scoop bucket add swarmshell https://github.com/$new_scoop ; scoop update swarmshell ; scoop bucket rm swarmexec"

clone_to() {
	url="$base/$1.git"
	case "$base" in
	https://*) url="https://x-access-token:${token}@${base#https://}/$1.git" ;;
	esac
	git clone --quiet --depth 1 "$url" "$2"
}

commit_and_push() {
	# $1 = label, $2 = work dir, $3 = commit subject
	cd "$2"
	git add -A
	if git diff --cached --quiet; then
		echo "$1: already points at the new repository"
	else
		git -c user.name="swarmshell release" -c user.email="noreply@cloud-surfers.de" \
			commit --quiet -m "$3"
		git push --quiet origin HEAD
		echo "$1: forwarding address published"
	fi
	cd - >/dev/null
}

# ---------------------------------------------------------------- Homebrew
work=$(mktemp -d)
clone_to "$old_tap" "$work"

cat > "$work/tap_migrations.json" <<EOF
{
  "swarmexec": "$new_tap",
  "swarmshell": "$new_tap"
}
EOF

# Both names, because the two can be installed from this tap: swarmexec from
# before v2.0.0, and swarmshell from the one release this tap carried after the
# rename.
rm -f "$work/Formula/swarmshell.rb" "$work/Formula/swarmexec.rb"

cat > "$work/README.md" <<EOF
# This tap moved

swarmexec was renamed to **swarmshell** with v2.0.0, and the formula lives in
[\`$new_tap\`](https://github.com/${new_tap%/*}/homebrew-${new_tap#*/}) now.

You do not have to do anything: \`tap_migrations.json\` in this repository sends
\`brew\` to the new tap the next time it updates. To move by hand:

\`\`\`sh
brew untap ${old_tap%/*}/${old_tap#*/homebrew-}
brew install $new_tap/swarmshell
\`\`\`

The command installs as \`swarmshell\`, with \`swarmexec\` kept beside it as a
symlink, so existing scripts and aliases keep working.
EOF

commit_and_push "Homebrew" "$work" "the formula moved to $new_tap"
rm -rf "$work"

# ------------------------------------------------------------------- Scoop
work=$(mktemp -d)
clone_to "$old_scoop" "$work"

for f in "$work"/bucket/*.json; do
	[ -e "$f" ] || continue
	tmp=$(mktemp)
	# jq is not assumed: the note is one key, added with the same shell that
	# generated these manifests in the first place. Any note already there is
	# dropped first, so a second run replaces it instead of stacking a second
	# copy of the same key on top.
	sed -e '/^  "notes":/d' -e "1a\\
  \"notes\": \"$note\"," "$f" > "$tmp"
	mv "$tmp" "$f"
done

cat > "$work/README.md" <<EOF
# This bucket moved

swarmexec was renamed to **swarmshell** with v2.0.0, and the manifests live in
[\`$new_scoop\`](https://github.com/$new_scoop) now.

Scoop has no automatic migration, so the manifests here are frozen at the last
version this bucket saw. To move:

\`\`\`powershell
scoop bucket add swarmshell https://github.com/$new_scoop
scoop update swarmshell
scoop bucket rm swarmexec
\`\`\`

\`swarmexec\` stays available as a second name for the same binary, so existing
scripts keep working.
EOF

commit_and_push "Scoop" "$work" "the manifests moved to $new_scoop"
rm -rf "$work"
