#!/usr/bin/env bash
# Decides which halves of CI a run owes, so the full suite runs once per merge.
#
#   core       every job a pull request runs on each push
#   contracts  the env-gated contracts job, which a pull request runs only with
#              the full-ci label
#
# A pull request runs core, and contracts when labelled. A push to main runs
# only what the merged pull request's passing CI left unproven: core when the
# merged tree differs from the head that passed (it merged behind main), and
# contracts when that passing run skipped them. A push with no merged pull
# request behind it, the schedule, and an exact-commit dispatch run everything.
# A lookup that fails also runs everything: a spare run beats an unproven merge.
#
# Env: EVENT (github.event_name, or "commit" for an exact-commit run), SHA,
# REPO, FULL_CI ("true" when the pull request carries the full-ci label), and
# GH_TOKEN for gh. Writes core= and contracts= to $GITHUB_OUTPUT.
set -euo pipefail

emit() {
	printf 'core=%s\ncontracts=%s\n' "$1" "$2" >>"$GITHUB_OUTPUT"
	echo "ci-plan: core=$1 contracts=$2: $3"
}

case "$EVENT" in
pull_request)
	emit true "$FULL_CI" "a pull request runs core, and contracts with the full-ci label"
	exit 0
	;;
push) ;;
*)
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

if ! run="$(gh api "repos/$REPO/actions/workflows/ci.yml/runs?head_sha=$head&event=pull_request&status=success&per_page=1" \
	--jq '.workflow_runs[0].id // empty')"; then
	emit true true "could not look up CI for #$number's head $head"
	exit 0
fi
if [ -z "$run" ]; then
	emit true true "#$number's head $head has no passing CI run"
	exit 0
fi

contracts=true
if passed="$(gh api "repos/$REPO/actions/runs/$run/jobs?per_page=100" \
	--jq '[.jobs[] | select(.name | startswith("contracts")) | .conclusion] | length > 0 and all(. == "success")')" &&
	[ "$passed" = true ]; then
	contracts=false
fi

if merged="$(gh api "repos/$REPO/git/commits/$SHA" --jq .tree.sha)" &&
	tested="$(gh api "repos/$REPO/git/commits/$head" --jq .tree.sha)" &&
	[ "$merged" = "$tested" ]; then
	emit false "$contracts" "the merged tree equals #$number's head $head, which passed CI run $run"
else
	emit true "$contracts" "the merged tree differs from #$number's tested head $head, which merged behind main"
fi
