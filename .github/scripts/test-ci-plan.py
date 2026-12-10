import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
PLAN = ROOT / ".github/scripts/ci-plan.sh"
TREE_SCRIPT = ROOT / ".github/scripts/ci-tree.sh"
SHA = "a" * 40
HEAD = "b" * 40
RUN = "4242"
TESTED = "4343"
TREE = "c" * 40

FAKE_GH = """#!/usr/bin/env python3
import json, os, sys
answers = json.loads(os.environ["FAKE_GH_ANSWERS"])
endpoint = sys.argv[2]
for prefix, answer in answers.items():
    if endpoint.startswith(prefix):
        if answer is None:
            sys.exit(1)
        print(answer)
        sys.exit(0)
sys.exit("unexpected gh call: " + endpoint)
"""


def merged(tested=True, passed=True, run=True):
    return {
        f"repos/o/r/commits/{SHA}/pulls": f"7 {HEAD}",
        f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": RUN if run else "",
        f"repos/o/r/actions/artifacts?name=ci-tree-{TREE}": TESTED if tested else "",
        f"repos/o/r/actions/runs/{TESTED}": "success" if passed else "failure",
    }


def make_repo(root, changed):
    repo = root / "repo"
    repo.mkdir()

    def git(*args):
        subprocess.run(["git", *args], cwd=repo, check=True, capture_output=True, text=True)

    git("init", "-q")
    (repo / "base.txt").write_text("base\n")
    git("add", "-A")
    git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "base")
    if changed is not None:
        for path in changed or ("other.go",):
            target = repo / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("changed\n")
        git("add", "-A")
        git("-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "head")
    return repo


class CIPlanTest(unittest.TestCase):
    def plan(self, event, answers=None, full_ci="false", deps="false", tree=TREE, changed=()):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gh = root / "gh"
            gh.write_text(FAKE_GH)
            gh.chmod(0o755)
            output = root / "output"
            output.touch()
            cwd = make_repo(root, changed) if event == "pull_request" else root
            env = dict(
                os.environ,
                PATH=f"{root}{os.pathsep}{os.environ['PATH']}",
                FAKE_GH_ANSWERS=json.dumps(answers or {}),
                GITHUB_OUTPUT=str(output),
                EVENT=event,
                SHA=SHA,
                REPO="o/r",
                REPO_ID="99",
                TREE=tree,
                DEPS=deps,
                FULL_CI=full_ci,
            )
            subprocess.run(["bash", str(PLAN)], cwd=cwd, env=env, check=True, capture_output=True)
            return dict(line.split("=", 1) for line in output.read_text().splitlines())

    def test_plans(self):
        for name, event, answers, full_ci, deps, tree, changed, want in [
            ("pull request", "pull_request", None, "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("pull request changing go.mod", "pull_request", None, "false", "true", TREE, (), ("true", "false", "true", "false")),
            ("labelled pull request", "pull_request", None, "true", "false", TREE, (), ("true", "true", "false", "false")),
            ("pull request touching cleanup", "pull_request", None, "false", "false", TREE, ("internal/cleanup/daemon/cold_startup_test.go",), ("true", "true", "false", "false")),
            ("pull request touching vcs", "pull_request", None, "false", "false", TREE, ("internal/vcs/coholders_cost_test.go",), ("true", "true", "false", "false")),
            ("pull request touching search", "pull_request", None, "false", "false", TREE, ("internal/search/query.go",), ("true", "true", "false", "false")),
            ("pull request touching ripgrep", "pull_request", None, "false", "false", TREE, ("internal/ripgrep/run.go",), ("true", "true", "false", "false")),
            ("pull request touching cli search", "pull_request", None, "false", "false", TREE, ("internal/cli/search.go",), ("true", "true", "false", "false")),
            ("pull request touching cli search test", "pull_request", None, "false", "false", TREE, ("internal/cli/search_scope_test.go",), ("true", "true", "false", "false")),
            ("pull request touching sibling cleanup dir", "pull_request", None, "false", "false", TREE, ("internal/cleanup2/foo.go",), ("true", "false", "false", "false")),
            ("pull request touching nested cli search", "pull_request", None, "false", "false", TREE, ("internal/cli/search/nested.go",), ("true", "false", "false", "false")),
            ("pull request git diff fails open", "pull_request", None, "false", "false", TREE, None, ("true", "true", "false", "false")),
            ("schedule", "schedule", None, "false", "false", TREE, (), ("true", "true", "true", "false")),
            ("exact commit", "commit", None, "false", "false", TREE, (), ("true", "true", "true", "false")),
            ("tested tree", "push", merged(), "false", "false", TREE, (), ("false", "false", "false", "false")),
            ("tested tree changing go.mod", "push", merged(), "false", "true", TREE, (), ("false", "false", "false", "false")),
            ("tested tree when head never passed", "push", merged(run=False), "false", "false", TREE, (), ("false", "false", "false", "false")),
            ("untested tree with passing PR head", "push", merged(tested=False), "false", "false", TREE, (), ("false", "false", "false", "true")),
            ("untested tree with passing PR head changing go.mod", "push", merged(tested=False), "false", "true", TREE, (), ("false", "false", "false", "true")),
            ("tree's run failed with passing PR head", "push", merged(passed=False), "false", "false", TREE, (), ("false", "false", "false", "true")),
            ("untested tree without passing PR head", "push", merged(tested=False, run=False), "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("untested tree without passing PR head changing go.mod", "push", merged(tested=False, run=False), "false", "true", TREE, (), ("true", "false", "true", "false")),
            ("tree's run failed without passing PR head", "push", merged(passed=False, run=False), "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("no tree", "push", merged(), "false", "false", "", (), ("true", "false", "false", "false")),
            ("direct push", "push", {f"repos/o/r/commits/{SHA}/pulls": ""}, "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("direct push changing go.mod", "push", {f"repos/o/r/commits/{SHA}/pulls": ""}, "false", "true", TREE, (), ("true", "false", "true", "false")),
            ("pull request lookup fails", "push", {f"repos/o/r/commits/{SHA}/pulls": None}, "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("run lookup fails on untested tree", "push", {**merged(tested=False), f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": None}, "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("run lookup fails on tested tree", "push", {**merged(), f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": None}, "false", "false", TREE, (), ("false", "false", "false", "false")),
            ("artifact lookup fails", "push", {**merged(), f"repos/o/r/actions/artifacts?name=ci-tree-{TREE}": None}, "false", "false", TREE, (), ("true", "false", "false", "false")),
            ("tested run lookup fails", "push", {**merged(), f"repos/o/r/actions/runs/{TESTED}": None}, "false", "false", TREE, (), ("true", "false", "false", "false")),
        ]:
            with self.subTest(name):
                got = self.plan(event, answers, full_ci, deps, tree, changed)
                self.assertEqual((got["core"], got["contracts"], got["vuln"], got["compile"]), want)


class CITreeTest(unittest.TestCase):
    """ci-tree.sh ignores what a release-sync commit writes, and nothing else."""

    def git(self, root, *args):
        return subprocess.run(["git", *args], cwd=root, check=True, capture_output=True, text=True).stdout.strip()

    def commit(self, root, files, message):
        for path, body in files.items():
            target = root / path
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(body)
        self.git(root, "add", "-A")
        self.git(root, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", message)
        return subprocess.run(["bash", str(TREE_SCRIPT), "HEAD"], cwd=root, check=True, capture_output=True, text=True).stdout.strip()

    def test_release_sync_keeps_the_tree(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.git(root, "init", "-q")

            def manifest(version, description="d"):
                return json.dumps({"name": "cc-context", "version": version, "description": description}, indent=2) + "\n"

            base = self.commit(root, {
                "plugin/.claude-plugin/plugin.json": manifest("1.0.0"),
                ".cursor-plugin/plugin.json": manifest("1.0.0"),
                "plugin/bin/ccx.binrun": '#!/bin/sh\n{"version": {"static": "1.0.0"}}\n',
                "main.go": "package main\n",
            }, "base")
            synced = self.commit(root, {
                "plugin/.claude-plugin/plugin.json": manifest("1.0.1"),
                ".cursor-plugin/plugin.json": manifest("1.0.1"),
                "plugin/bin/ccx.binrun": '#!/bin/sh\n{"version": {"static": "1.0.1"}}\n',
            }, "release sync")
            self.assertEqual(synced, base)
            described = self.commit(root, {"plugin/.claude-plugin/plugin.json": manifest("1.0.1", "new")}, "manifest edit")
            self.assertNotEqual(described, synced)
            coded = self.commit(root, {"main.go": "package main\n\nfunc main() {}\n"}, "code")
            self.assertNotEqual(coded, described)


if __name__ == "__main__":
    unittest.main(verbosity=2)
