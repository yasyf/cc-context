#!/usr/bin/env bash
set -euo pipefail

deps="${DEPS:-true}"
tree="${TREE:-}"

emit() {
	local vuln=false
	if [ "$1" = true ] && [ "$deps" = true ]; then
		vuln=true
	fi
	printf 'core=%s\ncontracts=%s\nvuln=%s\n' "$1" "$2" "$vuln" >>"$GITHUB_OUTPUT"
	echo "ci-plan: core=$1 contracts=$2 vuln=$vuln: $3"
}

contracts_touched() {
	local files path
	files="$(git diff --name-only HEAD^ HEAD)" || return 0
	while IFS= read -r path; do
		case "$path" in
		internal/cleanup/*|internal/vcs/*|internal/search/*|internal/ripgrep/*) return 0 ;;
		internal/cli/search*.go)
			case "${path#internal/cli/}" in
			*/*) ;;
			*) return 0 ;;
			esac
			;;
		esac
	done <<<"$files"
	return 1
}

case "$EVENT" in
pull_request)
	contracts=false
	if [ "${FULL_CI:-false}" = true ] || contracts_touched; then
		contracts=true
	fi
	emit true "$contracts" "a pull request runs core, contracts on full-ci or contract paths, and govulncheck when it changes go.mod or go.sum"
	exit 0
	;;
push) ;;
*)
	deps=true
	emit true true "a $EVENT run validates everything"
	exit 0
	;;
esac

if ! pr="$(gh api "repos/$REPO/commits/$SHA/pulls" \
	--jq '[.[] | select(.merged_at != null and .merge_commit_sha == env.SHA)][0] // empty | "\(.number) \(.head.sha)"')"; then
	emit true false "could not look up the pull request behind $SHA"
	exit 0
fi
if [ -z "$pr" ]; then
	emit true false "no merged pull request has $SHA as its merge commit, so it was pushed directly"
	exit 0
fi
read -r number _ <<<"$pr"

if [ -z "$tree" ]; then
	emit true false "the plan job could not work out the tree of $SHA"
	exit 0
fi

if ! runs="$(gh api "repos/$REPO/actions/artifacts?name=ci-tree-$tree&per_page=5" \
	--jq "[.artifacts[] | select((.expired | not) and .workflow_run.head_repository_id == $REPO_ID) | .workflow_run.id] | unique | .[]")"; then
	emit true false "could not look up runs that tested tree $tree"
	exit 0
fi
for tested in $runs; do
	if conclusion="$(gh api "repos/$REPO/actions/runs/$tested" --jq .conclusion)" && [ "$conclusion" = success ]; then
		emit false false "run $tested passed tree $tree, the tree of $SHA apart from release-sync fields"
		exit 0
	fi
done
emit true false "no passing run tested tree $tree (#$number merged onto a main its CI did not test)"
