import importlib.util
import unittest
from pathlib import Path

MODULE_PATH = Path(__file__).with_name("release-version.py")
SPEC = importlib.util.spec_from_file_location("release_version", MODULE_PATH)
assert SPEC is not None and SPEC.loader is not None
release_version = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(release_version)


class ReleaseVersionTests(unittest.TestCase):
    def test_accepts_stable_semantic_tags(self):
        for value in ("v0.0.0", "v1.2.3", "v10.20.300"):
            with self.subTest(value=value):
                self.assertTrue(release_version.valid_release_tag(value))

    def test_rejects_non_stable_or_noncanonical_tags(self):
        values = (
            "1.2.3", "v01.2.3", "v1.02.3", "v1.2.03", "v1.2.3-rc.1",
            "v1.2.3+build.1", "v1.2", "v1.2.3/amd64", "v1.2.3\n",
        )
        for value in values:
            with self.subTest(value=value):
                self.assertFalse(release_version.valid_release_tag(value))


if __name__ == "__main__":
    unittest.main()
