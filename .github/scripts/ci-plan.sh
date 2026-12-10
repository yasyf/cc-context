#!/usr/bin/env bash
# Decides which parts of CI a run owes, so the full suite runs once per merge.
#
#   core       every job a pull request runs on each push
#   contracts  the env-gated contracts job, which a pull request runs when it
#              touches the contract packages or carries the full-ci label
#   vuln       govulncheck, which a pull request or push runs only when it
#              changes go.mod or go.sum; the schedule and a dispatch always run it
#   compile    build and vet alone, for a merge whose pull request head passed
#              CI on a main other than the one it merged onto
#
# A pull request runs core, and contracts when it touches them or is labelled.
# A push to main never runs contracts, and runs only what earlier passing CI
# left unproven: nothing when a passing run already tested this tree (see
# ci-tree.sh, and the ci-tree artifact the plan job records), compile when the
# merged pull request's head passed but no run tested the merged tree, and core
# otherwise. A pull request's run tests its refs/pull/N/merge commit, so a merge
# that lands on the main that run tested, or with only release-sync commits
# since, finds that run's tree. A push with no merged pull request behind it
# runs core; an exact-commit dispatch runs everything. The schedule runs
# everything on Mondays; on other days core unless a passing run tested HEAD's
# tree, contracts unless a passing run recorded them for it (the ci-contracts
# artifact), and govulncheck always. A lookup that fails also runs: a spare run
# beats an unproven merge.
#
# Env: EVENT (github.event_name, or "commit" for an exact-commit run), SHA,
# REPO, REPO_ID (github.repository_id), TREE (ci-tree.sh of SHA), DEPS ("true"
# when the commit changes go.mod or go.sum against its first parent), FULL_CI
# ("true" when the pull request carries the full-ci label), WEEKDAY (date -u +%u
# by default), and GH_TOKEN for gh. Writes core=, contracts=, vuln= and compile=
# to $GITHUB_OUTPUT.
set -euo pipefail

deps="${DEPS:-true}"
tree="${TREE:-}"

emit() {
	printf 'core=%s\ncontracts=%s\nvuln=%s\ncompile=%s\n' "$1" "$2" "$3" "$4" >>"$GITHUB_OUTPUT"
	echo "ci-plan: core=$1 contracts=$2 vuln=$3 compile=$4: $5"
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

PROVEN_RUN=""

artifact_proven() {
	local name="$1" runs tested conclusion failed=false
	PROVEN_RUN=""
	if [ -z "$tree" ]; then
		return 2
	fi
	# The newest few same-repo runs that recorded this artifact; any one that
	# passed proves it. A fork's run could name an artifact anything, so it never
	# counts.
	if ! runs="$(gh api "repos/$REPO/actions/artifacts?name=$name&per_page=5" \
		--jq "[.artifacts[] | select((.expired | not) and .workflow_run.head_repository_id == $REPO_ID) | .workflow_run.id] | unique | .[]")"; then
		return 2
	fi
	for tested in $runs; do
		if ! conclusion="$(gh api "repos/$REPO/actions/runs/$tested" --jq .conclusion)"; then
			failed=true
		elif [ "$conclusion" = success ]; then
			PROVEN_RUN="$tested"
			return 0
		fi
	done
	if [ "$failed" = true ]; then
		return 2
	fi
	return 1
}

case "$EVENT" in
pull_request)
	contracts=false
	if [ "${FULL_CI:-false}" = true ] || contracts_touched; then
		contracts=true
	fi
	emit true "$contracts" "$deps" false "a pull request runs core, contracts on full-ci or contract paths, and govulncheck when it changes go.mod or go.sum"
	exit 0
	;;
schedule)
	weekday="${WEEKDAY:-$(date -u +%u)}"
	if [ "$weekday" = 1 ]; then
		emit true true true false "Monday schedule runs the full weekly suite"
		exit 0
	fi
	core=true
	core_why="no passing run tested tree ${tree:-unknown}"
	rc=0
	artifact_proven "ci-tree-$tree" || rc=$?
	if [ "$rc" -eq 0 ]; then
		core=false
		core_why="run $PROVEN_RUN passed tree $tree"
	elif [ "$rc" -eq 2 ]; then
		core_why="could not verify tree ${tree:-unknown}"
	fi
	contracts=true
	contracts_why="no passing run ran contracts on tree ${tree:-unknown}"
	rc=0
	artifact_proven "ci-contracts-$tree" || rc=$?
	if [ "$rc" -eq 0 ]; then
		contracts=false
		contracts_why="run $PROVEN_RUN ran contracts on tree $tree"
	elif [ "$rc" -eq 2 ]; then
		contracts_why="could not verify contracts on tree ${tree:-unknown}"
	fi
	emit "$core" "$contracts" true false "daily schedule: $core_why; $contracts_why"
	exit 0
	;;
push) ;;
*)
	emit true true true false "a $EVENT run validates everything"
	exit 0
	;;
esac

if ! pr="$(gh api "repos/$REPO/commits/$SHA/pulls" \
	--jq '[.[] | select(.merged_at != null and .merge_commit_sha == env.SHA)][0] // empty | "\(.number) \(.head.sha)"')"; then
	emit true false "$deps" false "could not look up the pull request behind $SHA"
	exit 0
fi
if [ -z "$pr" ]; then
	emit true false "$deps" false "no merged pull request has $SHA as its merge commit, so it was pushed directly"
	exit 0
fi
read -r number head <<<"$pr"

if [ -z "$tree" ]; then
	emit true false "$deps" false "the plan job could not work out the tree of $SHA"
	exit 0
fi

rc=0
artifact_proven "ci-tree-$tree" || rc=$?
if [ "$rc" -eq 0 ]; then
	emit false false false false "run $PROVEN_RUN passed tree $tree, the tree of $SHA apart from release-sync fields"
	exit 0
fi
if [ "$rc" -eq 2 ]; then
	emit true false "$deps" false "could not look up runs that tested tree $tree"
	exit 0
fi

if run="$(gh api "repos/$REPO/actions/workflows/ci.yml/runs?head_sha=$head&event=pull_request&status=success&per_page=1" \
	--jq '.workflow_runs[0].id // empty')" && [ -n "$run" ]; then
	emit false false false true "#$number's head $head passed run $run, but no passing run tested tree $tree"
	exit 0
fi
emit true false "$deps" false "no passing run tested tree $tree and #$number's head $head has no passing pull_request run"
