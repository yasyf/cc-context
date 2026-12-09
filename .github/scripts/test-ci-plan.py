import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
PLAN = ROOT / ".github/scripts/ci-plan.sh"
SHA = "a" * 40
HEAD = "b" * 40
RUN = "4242"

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


def merged(tree=True, run=True, contracts=True):
    return {
        f"repos/o/r/commits/{SHA}/pulls": f"7 {HEAD}",
        f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": RUN if run else "",
        f"repos/o/r/actions/runs/{RUN}/jobs": "true" if contracts else "false",
        f"repos/o/r/git/commits/{SHA}": "tree-merged",
        f"repos/o/r/git/commits/{HEAD}": "tree-merged" if tree else "tree-head",
    }


class CIPlanTest(unittest.TestCase):
    def plan(self, event, answers=None, full_ci="false"):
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
                FULL_CI=full_ci,
            )
            subprocess.run(["bash", str(PLAN)], env=env, check=True, capture_output=True)
            return dict(line.split("=", 1) for line in output.read_text().splitlines())

    def test_plans(self):
        for name, event, answers, full_ci, want in [
            ("pull request", "pull_request", None, "false", ("true", "false")),
            ("labelled pull request", "pull_request", None, "true", ("true", "true")),
            ("schedule", "schedule", None, "false", ("true", "true")),
            ("exact commit", "commit", None, "false", ("true", "true")),
            ("tested tree with contracts", "push", merged(), "false", ("false", "false")),
            ("tested tree without contracts", "push", merged(contracts=False), "false", ("false", "true")),
            ("merged behind main", "push", merged(tree=False), "false", ("true", "false")),
            ("merged behind main without contracts", "push", merged(tree=False, contracts=False), "false", ("true", "true")),
            ("head never passed", "push", merged(run=False), "false", ("true", "true")),
            ("direct push", "push", {f"repos/o/r/commits/{SHA}/pulls": ""}, "false", ("true", "true")),
            ("pull request lookup fails", "push", {f"repos/o/r/commits/{SHA}/pulls": None}, "false", ("true", "true")),
            ("run lookup fails", "push", {**merged(), f"repos/o/r/actions/workflows/ci.yml/runs?head_sha={HEAD}": None}, "false", ("true", "true")),
            ("jobs lookup fails", "push", {**merged(), f"repos/o/r/actions/runs/{RUN}/jobs": None}, "false", ("false", "true")),
            ("tree lookup fails", "push", {**merged(), f"repos/o/r/git/commits/{HEAD}": None}, "false", ("true", "false")),
        ]:
            with self.subTest(name):
                got = self.plan(event, answers, full_ci)
                self.assertEqual((got["core"], got["contracts"]), want)


if __name__ == "__main__":
    unittest.main(verbosity=2)
