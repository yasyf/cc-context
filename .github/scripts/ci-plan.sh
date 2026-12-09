#!/usr/bin/env bash
# Decides which parts of CI a run owes, so the full suite runs once per merge.
#
#   core       every job a pull request runs on each push
#   contracts  the env-gated contracts job, which a pull request runs only with
#              the full-ci label
#   vuln       govulncheck, which a pull request or push runs only when it
#              changes go.mod or go.sum; the schedule and a dispatch always run it
#
# A pull request runs core, and contracts when labelled. A push to main runs
# only what earlier passing CI left unproven: core unless a passing run already
# tested this tree (see ci-tree.sh, and the ci-tree artifact the plan job
# records), and contracts unless the merged pull request's passing run ran
# them. A pull request's run tests its refs/pull/N/merge commit, so a merge that
# lands on the main that run tested, or with only release-sync commits since,
# finds that run's tree. A push with no merged pull request behind it, the
# schedule, and an exact-commit dispatch run everything. A lookup that fails
# also runs: a spare run beats an unproven merge.
#
# Env: EVENT (github.event_name, or "commit" for an exact-commit run), SHA,
# REPO, REPO_ID (github.repository_id), TREE (ci-tree.sh of SHA), DEPS ("true"
# when the commit changes go.mod or go.sum against its first parent), FULL_CI
# ("true" when the pull request carries the full-ci label), and GH_TOKEN for gh.
# Writes core=, contracts= and vuln= to $GITHUB_OUTPUT.
set -euo pipefail

# govulncheck runs with core when the commit changes go.mod or go.sum.
deps="${DEPS:-true}"

emit() {
	local vuln=false
	if [ "$1" = true ] && [ "$deps" = true ]; then
		vuln=true
	fi
	printf 'core=%s\ncontracts=%s\nvuln=%s\n' "$1" "$2" "$vuln" >>"$GITHUB_OUTPUT"
	echo "ci-plan: core=$1 contracts=$2 vuln=$vuln: $3"
}

case "$EVENT" in
pull_request)
	emit true "$FULL_CI" "a pull request runs core, contracts with the full-ci label, and govulncheck when it changes go.mod or go.sum"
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
	emit true true "could not look up the pull request behind $SHA"
	exit 0
fi
if [ -z "$pr" ]; then
	emit true true "no merged pull request has $SHA as its merge commit, so it was pushed directly"
	exit 0
fi
read -r number head <<<"$pr"

contracts=true
why="#$number's head $head has no passing CI run, so contracts run"
if ! run="$(gh api "repos/$REPO/actions/workflows/ci.yml/runs?head_sha=$head&event=pull_request&status=success&per_page=1" \
	--jq '.workflow_runs[0].id // empty')"; then
	why="could not look up CI for #$number's head $head, so contracts run"
elif [ -n "$run" ]; then
	why="#$number's passing run $run skipped or failed contracts, so they run"
	if passed="$(gh api "repos/$REPO/actions/runs/$run/jobs?per_page=100" \
		--jq '[.jobs[] | select(.name | startswith("contracts")) | .conclusion] | length > 0 and all(. == "success")')" &&
		[ "$passed" = true ]; then
		contracts=false
		why="#$number's passing run $run ran contracts"
	fi
fi

if [ -z "${TREE:-}" ]; then
	emit true "$contracts" "the plan job could not work out the tree of $SHA; $why"
	exit 0
fi

# The newest few same-repo runs that recorded this tree; any one that passed
# proves it. A fork's run could name an artifact anything, so it never counts.
if ! runs="$(gh api "repos/$REPO/actions/artifacts?name=ci-tree-$TREE&per_page=5" \
	--jq "[.artifacts[] | select((.expired | not) and .workflow_run.head_repository_id == $REPO_ID) | .workflow_run.id] | unique | .[]")"; then
	emit true "$contracts" "could not look up runs that tested tree $TREE; $why"
	exit 0
fi
for tested in $runs; do
	if conclusion="$(gh api "repos/$REPO/actions/runs/$tested" --jq .conclusion)" && [ "$conclusion" = success ]; then
		emit false "$contracts" "run $tested passed tree $TREE, the tree of $SHA apart from release-sync fields; $why"
		exit 0
	fi
done
emit true "$contracts" "no passing run tested tree $TREE (#$number merged onto a main its CI did not test); $why"
