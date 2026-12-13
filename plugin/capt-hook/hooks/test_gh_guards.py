"""Unit tests for the ``gh_guards`` pull-request read nudge."""

from __future__ import annotations

import pytest
from conftest import make_evt

from hooks.gh_guards import GhPrJsonRead


class TestGhPrJsonRead:
    @pytest.mark.parametrize(
        "command",
        [
            (
                "gh pr list --repo yasyf/cc-unichat --state open "
                "--json number,title,mergeable,mergeStateStatus,additions,deletions,"
                "headRefName,isDraft,updatedAt,statusCheckRollup --jq '...tsv...'"
            ),
            (
                "for n in 171 173 175 166; do gh pr view $n --repo yasyf/cc-unichat "
                "--json body,reviewDecision,comments "
                "--jq '(.body[0:900]), (.comments[-1].body)[0:500]'; done"
            ),
            "gh pr view 171 --json number,mergeable,mergeStateStatus,files --jq '...'",
            "/opt/homebrew/bin/gh pr list --json=number",
            "ccx vcs gh -- pr list --repo yasyf/cc-unichat --json number",
            "ccx vcs gh --max-age 5m -- pr view 171 --json body",
            "ccx format -- gh pr view 171 --json body",
            "ccx format --budget 2000 -- ccx vcs gh -- pr list --json number",
        ],
        ids=[
            "owner-pr-list",
            "owner-for-loop-pr-view",
            "owner-pr-view-files",
            "absolute-gh-json-equals",
            "vcs-gh-pr-list",
            "vcs-gh-max-age-pr-view",
            "format-gh-pr-view",
            "format-vcs-gh-pr-list",
        ],
    )
    def test_matches_pr_json_reads(self, command: str) -> None:
        evt = make_evt(command)
        assert GhPrJsonRead().check_command_line(evt, evt.cmd.line) is True

    @pytest.mark.parametrize(
        "command",
        [
            "gh pr merge 12 --squash",
            "gh pr comment 12 --body hi",
            "gh pr checks 12",
            "gh pr checks 12 --json name,state",
            "gh pr list --state open",
            "gh pr view 171",
            "gh issue list --json number",
            "ccx vcs pr view -R yasyf/cc-unichat",
            "ccx format -- kubectl get pods -o json",
        ],
        ids=[
            "merge",
            "comment",
            "checks",
            "checks-json",
            "list-without-json",
            "view-without-json",
            "issue-list-json",
            "ccx-pr-view",
            "format-other-cmd",
        ],
    )
    def test_ignores_other_commands(self, command: str) -> None:
        evt = make_evt(command)
        assert GhPrJsonRead().check_command_line(evt, evt.cmd.line) is False
