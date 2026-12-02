#!/usr/bin/env bash
#
# Check that every commit in a revision range is signed off under the
# Developer Certificate of Origin (see DCO and CONTRIBUTING.md).
#
#   scripts/check-dco.sh [<range>]    default: origin/main..HEAD
#
# A commit passes when its message has a `Signed-off-by:` trailer with the
# email of the commit's author or of its committer (whoever ports someone
# else's commit signs it off as committer). Emails are compared ignoring case;
# names are not compared. Merge commits are skipped.
#
# CI runs it on the merge commit GitHub creates for a pull request, with the
# range HEAD^1..HEAD^2: the commits of the pull request.
set -euo pipefail

range=${1:-origin/main..HEAD}

lower() {
	tr '[:upper:]' '[:lower:]'
}

# Not in a pipeline or a process substitution, so that a bad range fails the
# script instead of looking like a range without commits.
commits=$(git rev-list --no-merges --reverse "$range")
if [ -z "$commits" ]; then
	echo "No commits to check in $range."
	exit 0
fi

checked=0
missing=0
for sha in $commits; do
	checked=$((checked + 1))
	author=$(git log -1 --format=%ae "$sha" | lower)
	committer=$(git log -1 --format=%ce "$sha" | lower)
	signers=$(git log -1 --format='%(trailers:key=Signed-off-by,valueonly)' "$sha" |
		sed -n 's/.*<\([^>]*\)>.*/\1/p' | lower)
	if [ -n "$signers" ] && grep -qxF -e "$author" -e "$committer" <<<"$signers"; then
		continue
	fi

	missing=$((missing + 1))
	subject=$(git log -1 --format=%s "$sha")
	short=$(git rev-parse --short "$sha")
	echo "$short $subject"
	echo "    author:    $(git log -1 --format='%an <%ae>' "$sha")"
	echo "    committer: $(git log -1 --format='%cn <%ce>' "$sha")"
	if [ -n "$signers" ]; then
		echo "    signed off by: $(tr '\n' ' ' <<<"$signers")(no match)"
	else
		echo "    no Signed-off-by trailer"
	fi
	if [ "${GITHUB_ACTIONS:-}" = true ]; then
		echo "::error title=DCO::$short is not signed off by its author or committer: $subject"
	fi
done

if [ "$missing" -eq 0 ]; then
	echo "All $checked commit(s) in $range are signed off."
	exit 0
fi

# The commit the branch starts from, so that the rebase below adds the
# sign-offs without moving the branch onto a newer base.
base="<the commit your branch starts from>"
if [[ $range == *..* && $range != *...* ]]; then
	from=${range%%..*}
	to=${range#*..}
	base=$(git merge-base "${from:-HEAD}" "${to:-HEAD}" || echo "$base")
fi

cat <<EOF

$missing of $checked commit(s) in $range lack a sign-off by their author or
committer. Sign them off and force-push the branch:

    git rebase --signoff $base
    git push --force-with-lease

For the last commit alone, \`git commit --amend --signoff --no-edit\` is enough.
Signing off certifies the Developer Certificate of Origin (the DCO file in the
repository); see "Sign off your commits" in CONTRIBUTING.md.
EOF
exit 1
