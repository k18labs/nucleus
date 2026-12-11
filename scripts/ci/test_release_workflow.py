"""Guard the privileged release workflow with local structural contract tests."""

from pathlib import Path
import hashlib
import os
import re
import tempfile
import unittest

import yaml


WORKFLOW = Path(__file__).parents[2] / ".github" / "workflows" / "release-linux.yml"
RELEASE_GUIDE = Path(__file__).parents[2] / "docs" / "operator" / "release-artifacts.md"


class ReleaseWorkflowTests(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        cls.document = yaml.safe_load(WORKFLOW.read_text(encoding="utf-8"))

    def test_tag_trigger_is_gated_by_stable_semver_job(self):
        trigger = self.document["on"] if "on" in self.document else self.document[True]
        self.assertEqual(trigger["push"]["tags"], ["v*"])
        jobs = self.document["jobs"]
        self.assertEqual(jobs["build-release"]["needs"], "validate-tag")
        gate = jobs["validate-tag"]
        self.assertNotIn("permissions", gate)
        self.assertNotIn("services", gate)
        self.assertTrue(gate["steps"][0]["uses"].startswith("actions/checkout@"))
        self.assertFalse(gate["steps"][0]["with"].get("persist-credentials", True))
        self.assertEqual(gate["steps"][1]["run"], 'python3 scripts/ci/release-version.py "$TAG"')
        self.assertEqual(gate["steps"][2]["name"], "Require successful CI for the tagged commit")
        ci_gate = gate["steps"][2]
        self.assertEqual(ci_gate["env"]["TAG_COMMIT"], "${{ github.sha }}")
        self.assertEqual(ci_gate["env"]["DEFAULT_BRANCH"], "${{ github.event.repository.default_branch }}")
        self.assertIn("gh api --paginate", ci_gate["run"])
        self.assertIn("actions/workflows/ci.yml/runs?head_sha=${TAG_COMMIT}&status=completed&per_page=100", ci_gate["run"])
        self.assertIn('.name == "Standalone checks"', ci_gate["run"])
        self.assertIn(".event == \"push\"", ci_gate["run"])
        self.assertIn("--arg branch \"$DEFAULT_BRANCH\"", ci_gate["run"])
        self.assertIn(".head_branch == $branch", ci_gate["run"])
        self.assertIn("any(.conclusion == \"success\")", ci_gate["run"])
        self.assertTrue((Path(__file__).parents[2] / ".github" / "workflows" / "ci.yml").is_file())
        self.assertEqual(
            yaml.safe_load((Path(__file__).parents[2] / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8"))["name"],
            "Standalone checks",
        )
        build_steps = jobs["build-release"]["steps"]
        verification = next(step for step in build_steps if step.get("name") == "Verify release tag")
        self.assertEqual(verification["env"]["DEFAULT_BRANCH"], "${{ github.event.repository.default_branch }}")
        self.assertIn('git fetch --no-tags origin "$DEFAULT_BRANCH"', verification["run"])
        self.assertIn('git merge-base --is-ancestor HEAD "origin/$DEFAULT_BRANCH"', verification["run"])

    def test_actions_are_pinned_to_full_commit_shas(self):
        for line_number, line in enumerate(WORKFLOW.read_text(encoding="utf-8").splitlines(), 1):
            if "uses:" not in line:
                continue
            with self.subTest(line=line_number):
                self.assertRegex(line, r"uses:\s+[^@\s]+@[0-9a-f]{40}\s+#\s+v\d")

    def test_release_guide_identity_accepts_only_stable_semver_tags(self):
        guide = RELEASE_GUIDE.read_text(encoding="utf-8")
        identities = re.findall(r"--certificate-identity-regexp '([^']+)'", guide)
        expected = (r"^https://github.com/k18labs/nucleus/.github/workflows/release-linux.yml"
                    r"@refs/tags/v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$")
        self.assertEqual(identities, [expected, expected])
        for identity in identities:
            expression = re.compile(identity)
            self.assertIsNotNone(expression.fullmatch(
                "https://github.com/k18labs/nucleus/.github/workflows/release-linux.yml"
                "@refs/tags/v1.2.3"))
            for rejected in ("v01.2.3", "v1.02.3", "v1.2.03", "v1.2.3-rc.1", "v1.2.3+build"):
                with self.subTest(identity=identity, rejected=rejected):
                    self.assertIsNone(expression.fullmatch(
                        "https://github.com/k18labs/nucleus/.github/workflows/release-linux.yml"
                        f"@refs/tags/{rejected}"))

    def test_build_and_publish_permissions_are_separated(self):
        jobs = self.document["jobs"]
        self.assertEqual(self.document["permissions"], {"contents": "read", "actions": "read"})
        self.assertNotIn("permissions", jobs["build-release"])
        self.assertEqual(jobs["publish-release"]["needs"], ["validate-tag", "build-release"])
        self.assertEqual(jobs["publish-release"]["permissions"], {
            "contents": "write",
            "id-token": "write",
            "attestations": "write",
        })
        build_steps = jobs["build-release"]["steps"]
        publish_steps = jobs["publish-release"]["steps"]
        self.assertTrue(any(step.get("uses", "").startswith("actions/upload-artifact@")
                            for step in build_steps))
        self.assertTrue(any(step.get("uses", "").startswith("actions/download-artifact@")
                            for step in publish_steps))
        self.assertFalse(any(step.get("uses", "").startswith("actions/checkout@")
                             for step in publish_steps))
        sign_index = next(index for index, step in enumerate(publish_steps)
                          if "Sign release payloads" in step.get("name", ""))
        self.assertEqual(
            [step.get("name") for step in publish_steps[:sign_index] if "run" in step],
            ["Verify release tag", "Verify release payloads"],
        )
        self.assertLess(
            next(index for index, step in enumerate(publish_steps)
                 if step.get("name") == "Verify release payloads"),
            next(index for index, step in enumerate(publish_steps)
                 if step.get("name") == "Install cosign"),
        )
        payload_check = next(step["run"] for step in publish_steps
                             if step.get("name") == "Verify release payloads")
        self.assertIn("diff -u \"$expected\" \"$actual\"", payload_check)
        self.assertIn("diff -u \"$expected\" \"$actual_sums\"", payload_check)
        self.assertIn("find dist -mindepth 1 ! -type f", payload_check)
        self.assertIn("find dist -mindepth 1 -type l", payload_check)
        self.assertIn("grep -Ev '^[0-9a-f]{64}  [A-Za-z0-9._-]+$'", payload_check)
        self.assertIn('test "$(wc -l < dist/SHA256SUMS)" -eq 7', payload_check)
        self.assertLess(payload_check.index("diff -u \"$expected\" \"$actual_sums\""),
                        payload_check.index("sha256sum --check SHA256SUMS"))
        self.assertIn("sha256sum --check SHA256SUMS", payload_check)
        self.assertFalse(any("cosign" in step.get("uses", "") or "actions/attest@" in step.get("uses", "")
                             for step in build_steps))
        self.assertTrue(any("cosign" in step.get("uses", "") for step in publish_steps))
        self.assertTrue(any("actions/attest@" in step.get("uses", "") for step in publish_steps))
        self.assertTrue(any("gh release create" in step.get("run", "")
                            for step in publish_steps))

    def test_ci_workflow_scopes_environment_dependent_gates(self):
        ci_path = Path(__file__).parents[2] / ".github" / "workflows" / "ci.yml"
        ci = yaml.safe_load(ci_path.read_text(encoding="utf-8"))
        jobs = ci["jobs"]
        self.assertEqual(jobs["contracts-and-clients"]["env"]["PYTHONDONTWRITEBYTECODE"], "1")
        contracts_steps = jobs["contracts-and-clients"]["steps"]
        dependency_index = next(index for index, step in enumerate(contracts_steps)
                                if step.get("name") == "Install pinned Python workflow-test dependency")
        test_index = next(index for index, step in enumerate(contracts_steps)
                          if "test_release_version.py" in step.get("run", ""))
        self.assertLess(dependency_index, test_index)
        self.assertIn("--require-hashes", contracts_steps[dependency_index]["run"])
        self.assertTrue((Path(__file__).parents[2] / "scripts" / "ci" / "requirements-contracts.txt").is_file())

        postgres = jobs["postgres-conformance"]["steps"][-1]["run"]
        self.assertIn("TestPersistenceContract", postgres)
        self.assertIn("TestQueueFencingRetriesAndDeadLetters", postgres)
        self.assertIn("-run 'TestPersistenceContract|", postgres)
        self.assertNotIn("-run 'TestPostgres", postgres)

        conformance_gate = (Path(__file__).parents[2] / "scripts" / "ci" / "postgres-conformance.jq").read_text(encoding="utf-8")
        self.assertIn("TestWorkerCgroupConfiguresAndRemovesLimit", conformance_gate)
        self.assertIn("TestFreshInstallGRPC", conformance_gate)
        self.assertIn("test(\"^TestRustFS\")", conformance_gate)

        windows = jobs["go-windows"]["steps"]
        formatter = next(step for step in windows if step.get("name") == "Check Go formatting")
        self.assertIn("git diff --name-only", formatter["run"])
        checkout = next(step for step in windows if step.get("uses", "").startswith("actions/checkout@"))
        self.assertEqual(checkout["with"]["fetch-depth"], 0)
        self.assertTrue(windows.index(windows[0]) < windows.index(formatter))

        go_steps = jobs["go"]["steps"]
        generic_tests = next(step.get("run", "") for step in go_steps
                             if "go test -count=1" in step.get("run", ""))
        self.assertIn("-skip '^TestWorkerCgroupConfiguresAndRemovesLimit$'", generic_tests)
        race_tests = next(step.get("run", "") for step in go_steps
                          if "go test -race -count=1" in step.get("run", ""))
        self.assertIn("-skip '^TestWorkerCgroupConfiguresAndRemovesLimit$'", race_tests)

        generated_check = next(step["run"] for step in jobs["contracts-and-clients"]["steps"]
                               if step.get("name") == "Check tracked generated files and bundled licenses")
        self.assertIn("git ls-files --others --exclude-standard", generated_check)
        self.assertIn("git diff --stat", generated_check)
        self.assertIn("Changed tracked paths:", generated_check)
        self.assertIn("Untracked paths:", generated_check)
        generation = next(step["run"] for step in jobs["contracts-and-clients"]["steps"]
                          if step.get("name") == "Regenerate contracts and embedded console")
        self.assertIn("bash scripts/ci/generate.sh", generation)
        self.assertIn("git status --short", generation)
        self.assertIn("git ls-files --others --exclude-standard", generation)

        worker_steps = jobs["function-worker-linux-native"]["steps"]
        baseline = next(step for step in worker_steps
                        if step.get("name") == "Verify native architecture and run unprivileged worker checks")
        self.assertIn("-skip", baseline["run"])
        self.assertIn("./internal/functionworker", baseline["run"])
        skip_pattern = baseline["run"].split("-skip ", 1)[1].split("'", 2)[1]
        for runtime_test in ("TestWorkerHandshakeRequiresSandboxAttestation",
                             "TestWorkerRejectsOversizedFrameBeforeWASMParsing",
                             "TestWorkerRejectsNonceMismatch"):
            self.assertIn(runtime_test.removeprefix("Test"), skip_pattern)
        delegated = next(step for step in worker_steps
                         if step.get("name") == "Run delegated worker cgroup integration suite when configured")
        self.assertIn("vars.NUCLEUS_TEST_CGROUP_ROOT", delegated["if"])
        self.assertIn("TestWorkerCgroupKernelPlacement", delegated["run"])

    def test_release_payload_checksum_manifest_detects_mutation(self):
        payload = b"release payload fixture"
        digest = hashlib.sha256(payload).hexdigest()
        with tempfile.TemporaryDirectory() as directory:
            asset = Path(directory) / "nucleus_fixture.tar.gz"
            asset.write_bytes(payload)
            manifest = Path(directory) / "SHA256SUMS"
            manifest.write_text(f"{digest}  {asset.name}\n", encoding="utf-8")
            self.assertEqual(hashlib.sha256(asset.read_bytes()).hexdigest(), digest)
            asset.write_bytes(b"mutated payload")
            self.assertNotEqual(hashlib.sha256(asset.read_bytes()).hexdigest(), digest)

    def test_delegated_cgroup_job_runs_all_worker_launch_integrations(self):
        workflow = yaml.safe_load((Path(__file__).parents[2] / ".github" / "workflows" / "ci.yml").read_text(encoding="utf-8"))
        jobs = workflow["jobs"]
        job = jobs["function-worker-linux-native"]
        step = next(step for step in job["steps"]
                    if step.get("name") == "Run delegated worker cgroup integration suite when configured")
        command = step["run"]
        for test_name in (
            "TestWorkerCgroupKernelPlacement",
            "TestIsolatedWorkerWithDelegatedCgroup",
            "TestIsolatedWorkerMemoryLimitUnderDelegatedCgroup",
            "TestIsolatedWorkerRoundTripAndTimeout",
            "TestIsolatedWorkerBoundsInfiniteStartFunction",
            "TestLauncherReturnsWhenWorkerCrashes",
            "TestLauncherKillsWorkerThatHangsAfterSuccessFrame",
            "TestIsolatedWorkerParentCancellation",
            "TestLauncherCancellationDuringStartupAndFraming",
            "TestLauncherEnforcesPerProcessWorkerCapacity",
            "TestLauncherReleasesCapacityAfterCancelledWorkers",
            "TestLauncherDoesNotStartForPreCancelledContext",
            "TestWorkerDiesWhenParentProcessDies",
        ):
            with self.subTest(test_name=test_name):
                self.assertIn(test_name, command)

    def test_publisher_verifier_rejects_path_entries_before_hashing(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            dist = root / "dist"
            dist.mkdir()
            tag = "v1.2.3"
            names = [
                f"nucleus_{tag}_linux_amd64.tar.gz",
                f"nucleus_{tag}_linux_arm64.tar.gz",
                f"nucleus_{tag}_linux_amd64.docker.tar",
                f"nucleus_{tag}_linux_arm64.docker.tar",
                f"nucleus-{tag}-linux-amd64.spdx.json",
                f"nucleus-{tag}-linux-arm64.spdx.json",
                "nucleus-source.spdx.json",
            ]
            for name in names:
                (dist / name).write_bytes(name.encode())
            lines = [f"{hashlib.sha256((dist / name).read_bytes()).hexdigest()}  {name}" for name in names]
            manifest = dist / "SHA256SUMS"
            manifest.write_text("\n".join(lines) + "\n", encoding="utf-8")
            expected = set(names)

            def verify():
                entries = list(dist.iterdir())
                if any(entry.is_symlink() or not entry.is_file() for entry in entries):
                    return False, "nonregular or symlink entry"
                if {entry.name for entry in entries} != expected | {"SHA256SUMS"}:
                    return False, "unexpected release files"
                text = manifest.read_text(encoding="utf-8")
                parsed = []
                for line in text.splitlines():
                    match = re.fullmatch(r"([0-9a-f]{64})  ([A-Za-z0-9._-]+)", line)
                    if not match:
                        return False, "invalid line"
                    parsed.append(match.groups())
                if len(parsed) != len(expected) or {name for _, name in parsed} != expected:
                    return False, "missing or duplicate checksum rows"
                for digest, name in parsed:
                    if hashlib.sha256((dist / name).read_bytes()).hexdigest() != digest:
                        return False, "checksum mismatch"
                return True, ""

            valid, error = verify()
            self.assertTrue(valid, error)
            manifest.write_text("0" * 64 + "  ../outside\n" + "\n".join(lines[1:]) + "\n",
                                 encoding="utf-8")
            traversal, error = verify()
            self.assertFalse(traversal)
            self.assertIn("invalid line", error)
            manifest.write_text("\n".join(lines) + "\n", encoding="utf-8")

            for malformed in ("\n".join(lines[:-1]) + "\n", "\n".join(lines + [lines[0]]) + "\n"):
                manifest.write_text(malformed, encoding="utf-8")
                result, _ = verify()
                self.assertFalse(result)

            manifest.write_text("\n".join(lines) + "\n", encoding="utf-8")
            (dist / "nested").mkdir()
            nested, _ = verify()
            self.assertFalse(nested)
            (dist / "nested").rmdir()
            (dist / "unexpected-link").symlink_to(dist / names[0])
            symlink, _ = verify()
            self.assertFalse(symlink)
            (dist / "unexpected-link").unlink()

            (dist / names[0]).write_bytes(b"tampered")
            tampered, _ = verify()
            self.assertFalse(tampered)


if __name__ == "__main__":
    unittest.main()
