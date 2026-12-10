from graphlib import TopologicalSorter
import json
from pathlib import Path
import subprocess
import unittest

EXPECTED_GROUP = "${{ github.workflow }}-${{ github.event_name }}-${{ inputs.commit || github.event.pull_request.number || github.ref }}"
EXPECTED_CANCEL = "${{ inputs.commit == '' && (github.event_name == 'pull_request' || github.event_name == 'push') }}"
EXPECTED_DYNAMIC_PROFILES = 3


def load_workflow(name):
    return json.loads(subprocess.check_output(["ruby", "-rjson", "-ryaml", "-e", "puts JSON.generate(YAML.load_file(ARGV[0]))", str(Path(".github/workflows") / name)], text=True))


class NativeReleaseGateTest(unittest.TestCase):
    def setUp(self):
        self.release = load_workflow("release.yml")
        self.ci = load_workflow("ci.yml")

    def test_exact_commit_and_native_failure_dependencies(self):
        jobs = self.release["jobs"]
        descriptor = jobs["descriptor"]
        self.assertEqual(descriptor["needs"], "release")
        self.assertEqual(descriptor["outputs"], {"commit": "${{ steps.commit.outputs.sha }}"})
        commit_steps = [step for step in descriptor["steps"] if step.get("id") == "commit"]
        self.assertEqual(len(commit_steps), 1)
        self.assertIn('echo "sha=$(git rev-parse HEAD)" >> "$GITHUB_OUTPUT"', commit_steps[0]["run"])
        guides = jobs["post-release-guides"]
        self.assertEqual(guides["needs"], "descriptor")
        self.assertEqual(guides["with"], {"commit": "${{ needs.descriptor.outputs.commit }}", "parallel_commits": True})
        for key in ["if", "continue-on-error", "concurrency", "steps"]:
            self.assertNotIn(key, guides)
        agreement = jobs["descriptor-agreement"]
        self.assertEqual(agreement["needs"], "descriptor")
        self.assertEqual(agreement["steps"][0]["with"], {"ref": "${{ needs.descriptor.outputs.commit }}"})
        self.assertIn('test "$manifest" = "$pinned"', agreement["steps"][1]["run"])
        self.assertNotIn("concurrency", self.release)
        graph = {name: ([job["needs"]] if isinstance(job.get("needs"), str) else job.get("needs", [])) for name, job in jobs.items()}
        for parents in graph.values():
            self.assertTrue(set(parents) <= jobs.keys())
        self.assertEqual(set(TopologicalSorter(graph).static_order()), jobs.keys())

    def test_permissions_and_single_validation_calls(self):
        jobs = self.release["jobs"]
        guides = jobs["post-release-guides"]
        self.assertFalse(any(job.get("uses") == "./.github/workflows/ci.yml" for job in jobs.values()))
        self.assertEqual(jobs["descriptor-agreement"]["permissions"], {"contents": "read"})
        self.assertRegex(guides["uses"], r"^yasyf/cc-guides/\.github/workflows/guides\.yml@[0-9a-f]{40}$")
        self.assertEqual(guides["permissions"], {"contents": "write"})
        self.assertEqual(guides["secrets"], "inherit")
        self.assertEqual(jobs["descriptor"]["permissions"], {"contents": "write"})
        self.assertEqual(sum(job.get("uses") == guides["uses"] for job in jobs.values()), 1)

    def test_read_only_pr_native_call_fixture_matches_release(self):
        fixture = load_workflow("native-release-contract.yml")
        jobs = fixture["jobs"]
        self.assertEqual(set(jobs), {"source", "native-guides"})
        self.assertEqual(fixture["permissions"], {"contents": "read"})
        self.assertNotIn("concurrency", fixture)
        self.assertEqual(jobs["source"]["outputs"], {"commit": "${{ steps.commit.outputs.sha }}"})
        self.assertEqual(jobs["source"]["steps"][0]["with"], {"ref": "${{ github.event.pull_request.head.sha }}"})
        expected = dict(self.release["jobs"]["post-release-guides"])
        expected["needs"] = "source"
        expected["with"] = dict(expected["with"], commit="${{ needs.source.outputs.commit }}")
        self.assertEqual(jobs["native-guides"], expected)
        source = Path(".github/workflows/native-release-contract.yml").read_text()
        self.assertIn("  pull_request:", source)
        self.assertNotIn("workflow_dispatch", source)
        self.assertNotIn("  push:", source)

    def test_polling_and_redispatch_removed(self):
        source = Path(".github/workflows/release.yml").read_text()
        for command in ["gh run watch", "gh run view", "workflow_run_id", "/dispatches", "wait_for_run"]:
            self.assertNotIn(command, source)
        self.assertFalse(Path(".github/scripts/test-release-observer.py").exists())

    def test_exact_commit_profile_and_cancellation(self):
        self.assertEqual(self.ci["permissions"], {"contents": "read"})
        self.assertEqual(self.ci["concurrency"]["group"], EXPECTED_GROUP)
        self.assertEqual(self.ci["concurrency"]["cancel-in-progress"], EXPECTED_CANCEL)
        profiles = []
        for job in self.ci["jobs"].values():
            if "strategy" in job and "os" in job["strategy"]["matrix"]:
                os = job["strategy"]["matrix"]["os"]
                if isinstance(os, str):
                    profiles.append(os)
        self.assertEqual(len(profiles), EXPECTED_DYNAMIC_PROFILES)
        for profile in profiles:
            self.assertIn("needs.plan.outputs.macos == 'true'", profile)
            self.assertNotIn("github.event_name == 'workflow_dispatch'", profile)

    def test_weekly_schedule_and_one_full_suite_per_merge(self):
        # YAML 1.1 reads the bare `on:` key as true, which JSON spells "true".
        triggers = self.ci["true"]
        self.assertEqual(triggers["schedule"], [{"cron": "17 9 * * 1"}])
        jobs = self.ci["jobs"]
        for name, job in jobs.items():
            self.assertIn("timeout-minutes", job, name)
            if name == "plan":
                continue
            needs = [job["needs"]] if isinstance(job.get("needs"), str) else job.get("needs", [])
            self.assertIn("plan", needs, name)
            self.assertIn("needs.plan.outputs.", job["if"], name)
        self.assertEqual(jobs["contracts"]["if"], "needs.plan.outputs.contracts == 'true'")
        shards = jobs["test"]["strategy"]["matrix"]["shard"]
        self.assertEqual(shards, list(range(int(self.ci["env"]["CLI_SHARDS"]))))


if __name__ == "__main__":
    unittest.main(verbosity=2)
