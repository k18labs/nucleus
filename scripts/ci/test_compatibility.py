"""Exercise compatibility checks with real local and remote Git refs."""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

CHECK = Path(__file__).with_name("compatibility.py").resolve()
MIGRATIONS = Path("internal/persistence/sqlite/migrations")
POSTGRES_BASELINE = Path("internal/persistence/postgres/migrations/0020_baseline.sql")
ZERO = "0" * 40


class FirstPushTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        root = Path(directory.name)
        self.repo = root / "work"
        self.env = dict(os.environ, GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1")
        subprocess.run(["git", "init", "-q", "--bare", "-b", "trunk", str(root / "origin")],
                       env=self.env, check=True)
        subprocess.run(["git", "clone", "-q", str(root / "origin"), str(self.repo)],
                       env=self.env, check=True, capture_output=True)
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.invalid")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.repo, env=self.env,
                                       text=True, stderr=subprocess.PIPE).strip()

    def commit(self, filename, contents):
        path = self.repo / filename
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(contents, encoding="utf-8")
        self.git("add", "--", str(filename))
        self.git("commit", "-qm", "Update " + path.name)

    def check(self, branch="feature", default="trunk", before=ZERO):
        return subprocess.run([sys.executable, CHECK, before, default], cwd=self.repo,
                              env=dict(self.env, GITHUB_REF="refs/heads/" + branch),
                              capture_output=True, text=True)

    def feature(self, changed):
        first = MIGRATIONS / "0001.sql"
        self.commit(first, "SELECT 1;\n")
        self.git("push", "-qu", "origin", "trunk")
        branch_point = self.git("rev-parse", "HEAD")
        self.git("branch", "feature")
        # A change made only on the default branch must not enter the baseline.
        self.commit(MIGRATIONS / "0002.sql", "SELECT 2;\n")
        self.git("push", "-q", "origin", "trunk")
        self.git("switch", "-q", "feature")
        self.commit(first if changed else "README.md", "SELECT 3;\n" if changed else "Overview\n")
        self.commit("docs/notes.md", "Usage\n")
        self.git("push", "-qu", "origin", "feature")
        return branch_point

    def test_multi_commit_first_push_rejects_changed_migration(self):
        self.feature(changed=True)
        result = self.check()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Published migration changed", result.stderr)

    def test_clean_first_push_uses_branch_point(self):
        branch_point = self.feature(changed=False)
        result = self.check()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(branch_point, result.stdout)

    def test_missing_default_ref_fails_for_existing_history(self):
        self.feature(changed=True)
        result = self.check(default="absent")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("default branch", result.stderr)

    def test_first_push_with_no_contract_at_branch_point(self):
        self.commit("README.md", "Development\n")
        self.git("push", "-qu", "origin", "trunk")
        first = self.git("rev-parse", "HEAD")
        self.git("switch", "-qc", "feature")
        self.commit(MIGRATIONS / "0001.sql", "SELECT 1;\n")
        result = self.check()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"Baseline {first} has no prior contract", result.stdout)

    def test_nonzero_push_before_always_uses_previous_tip(self):
        branch_point = self.feature(changed=True)
        result = self.check(default="absent", before=branch_point)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Published migration changed", result.stderr)

    def test_changed_published_postgres_migration_fails(self):
        self.commit(POSTGRES_BASELINE, "SELECT 1;\n")
        before = self.git("rev-parse", "HEAD")
        self.commit(POSTGRES_BASELINE, "SELECT 2;\n")
        result = self.check(before=before)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(f"Published migration changed: {POSTGRES_BASELINE.as_posix()}", result.stderr)

    def test_deleted_published_postgres_migration_fails(self):
        self.commit(POSTGRES_BASELINE, "SELECT 1;\n")
        before = self.git("rev-parse", "HEAD")
        self.git("rm", "--", POSTGRES_BASELINE.as_posix())
        self.git("commit", "-qm", "Delete baseline")
        result = self.check(before=before)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn(f"Published migration changed: {POSTGRES_BASELINE.as_posix()}", result.stderr)

    def test_new_postgres_migration_passes(self):
        self.commit(POSTGRES_BASELINE, "SELECT 1;\n")
        before = self.git("rev-parse", "HEAD")
        self.commit(POSTGRES_BASELINE.with_name("0021.sql"), "SELECT 2;\n")
        result = self.check(before=before)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn(f"Compatibility checks passed against {before}", result.stdout)

    def test_new_default_branch_has_no_previous_contract(self):
        self.commit(MIGRATIONS / "0001.sql", "SELECT 1;\n")
        self.commit("README.md", "Development\n")
        self.git("push", "-qu", "origin", "trunk")
        result = self.check(branch="trunk")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("no previous default-branch contract", result.stdout)

    def test_first_commit_without_any_remote_history(self):
        self.commit("README.md", "Development\n")
        result = self.check(default="")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn("no prior contract", result.stdout)


if __name__ == "__main__":
    unittest.main()
