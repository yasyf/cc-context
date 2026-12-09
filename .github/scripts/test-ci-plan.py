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

# The fake gh answers each endpoint with what the real `gh api --jq` would
# print, and fails an endpoint mapped to None.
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


def merged(tested=True, passed=True, run=True, contracts=True):
    return {
        f"repos/o/r/commits/{SHA}/pulls": f"7 {HEAD}",
        f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": RUN if run else "",
        f"repos/o/r/actions/runs/{RUN}/jobs": "true" if contracts else "false",
        f"repos/o/r/actions/artifacts?name=ci-tree-{TREE}": TESTED if tested else "",
        f"repos/o/r/actions/runs/{TESTED}": "success" if passed else "failure",
    }


class CIPlanTest(unittest.TestCase):
    def plan(self, event, answers=None, full_ci="false", deps="false", tree=TREE):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            gh = root / "gh"
            gh.write_text(FAKE_GH)
            gh.chmod(0o755)
            output = root / "output"
            output.touch()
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
            subprocess.run(["bash", str(PLAN)], env=env, check=True, capture_output=True)
            return dict(line.split("=", 1) for line in output.read_text().splitlines())

    def test_plans(self):
        for name, event, answers, full_ci, deps, tree, want in [
            ("pull request", "pull_request", None, "false", "false", TREE, ("true", "false", "false")),
            ("pull request changing go.mod", "pull_request", None, "false", "true", TREE, ("true", "false", "true")),
            ("labelled pull request", "pull_request", None, "true", "false", TREE, ("true", "true", "false")),
            ("schedule", "schedule", None, "false", "false", TREE, ("true", "true", "true")),
            ("exact commit", "commit", None, "false", "false", TREE, ("true", "true", "true")),
            ("tested tree with contracts", "push", merged(), "false", "false", TREE, ("false", "false", "false")),
            ("tested tree changing go.mod", "push", merged(), "false", "true", TREE, ("false", "false", "false")),
            ("tested tree without contracts", "push", merged(contracts=False), "false", "false", TREE, ("false", "true", "false")),
            ("untested tree", "push", merged(tested=False), "false", "false", TREE, ("true", "false", "false")),
            ("untested tree changing go.mod", "push", merged(tested=False), "false", "true", TREE, ("true", "false", "true")),
            ("tree's run failed", "push", merged(passed=False), "false", "false", TREE, ("true", "false", "false")),
            ("untested tree without contracts", "push", merged(tested=False, contracts=False), "false", "false", TREE, ("true", "true", "false")),
            ("head never passed but tree did", "push", merged(run=False), "false", "false", TREE, ("false", "true", "false")),
            ("head never passed", "push", merged(run=False, tested=False), "false", "false", TREE, ("true", "true", "false")),
            ("no tree", "push", merged(), "false", "false", "", ("true", "false", "false")),
            ("direct push", "push", {f"repos/o/r/commits/{SHA}/pulls": ""}, "false", "false", TREE, ("true", "true", "false")),
            ("direct push changing go.mod", "push", {f"repos/o/r/commits/{SHA}/pulls": ""}, "false", "true", TREE, ("true", "true", "true")),
            ("pull request lookup fails", "push", {f"repos/o/r/commits/{SHA}/pulls": None}, "false", "false", TREE, ("true", "true", "false")),
            ("run lookup fails", "push", {**merged(), f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": None}, "false", "false", TREE, ("false", "true", "false")),
            ("jobs lookup fails", "push", {**merged(), f"repos/o/r/actions/runs/{RUN}/jobs": None}, "false", "false", TREE, ("false", "true", "false")),
            ("artifact lookup fails", "push", {**merged(), f"repos/o/r/actions/artifacts?name=ci-tree-{TREE}": None}, "false", "false", TREE, ("true", "false", "false")),
            ("tested run lookup fails", "push", {**merged(), f"repos/o/r/actions/runs/{TESTED}": None}, "false", "false", TREE, ("true", "false", "false")),
        ]:
            with self.subTest(name):
                got = self.plan(event, answers, full_ci, deps, tree)
                self.assertEqual((got["core"], got["contracts"], got["vuln"]), want)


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
