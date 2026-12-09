#!/usr/bin/env bash
# Prints the tree CI proves for a commit: its tree with the fields only the
# release bot writes taken out. A release-sync commit (plugin/bin/ccx.binrun and
# the two manifests' "version") that lands between a pull request's run and its
# merge leaves this tree unchanged, so the merge's push run can still see the
# tree that pull request's CI passed. Anything else that differs changes it.
#
#   ci-tree.sh <commit>
set -euo pipefail

commit="$1"
index="$(mktemp)"
trap 'rm -f "$index"' EXIT
export GIT_INDEX_FILE="$index"

git read-tree "$commit"
git update-index --force-remove plugin/bin/ccx.binrun
for manifest in plugin/.claude-plugin/plugin.json .cursor-plugin/plugin.json; do
	if git cat-file -e "$commit:$manifest" 2>/dev/null; then
		blob="$(git cat-file blob "$commit:$manifest" | jq -S '.version = "release"' | git hash-object -w --stdin)"
		git update-index --cacheinfo "100644,$blob,$manifest"
	fi
done
git write-tree
