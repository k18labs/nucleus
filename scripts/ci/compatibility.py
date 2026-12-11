"""Compare the public API and immutable migrations against a previous commit."""
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile


def git(*args):
    return subprocess.check_output(["git", *args])


def first_push_base(default_branch):
    # A first push of the default branch has no previously published tip.
    if default_branch and os.environ.get("GITHUB_REF") == "refs/heads/" + default_branch:
        print("First push of the default branch has no previous default-branch contract.")
        return None

    default_ref = "refs/remotes/origin/" + (default_branch or "HEAD")
    if subprocess.run(["git", "show-ref", "--verify", "--quiet", default_ref]).returncode:
        if (not git("for-each-ref", "--format=%(refname)", "refs/remotes/origin/").strip()
                and git("rev-parse", "--is-shallow-repository").strip() == b"false"
                and len(git("rev-list", "--max-count=2", "HEAD").splitlines()) == 1):
            print("Initial commit with no remote history has no prior contract.")
            return None
        sys.exit(f"Missing default branch ref {default_ref}. Fetch the default branch or supply a base SHA.")

    result = subprocess.run(["git", "merge-base", "--all", "HEAD", default_ref],
                            capture_output=True, text=True)
    bases = result.stdout.splitlines()
    if result.returncode or len(bases) != 1:
        sys.exit(f"No unique merge base with default branch {default_ref}. Supply a base SHA.")
    return bases[0]


base = sys.argv[1]
if not re.fullmatch(r"[0-9a-f]{40}", base):
    sys.exit("Expected a full base commit SHA")
if base == "0" * 40:
    base = first_push_base(sys.argv[2] if len(sys.argv) > 2 else "")
    if base is None:
        sys.exit(0)

paths = set(git("ls-tree", "-r", "--name-only", base).decode().splitlines())
migration_prefixes = (
    "internal/persistence/sqlite/migrations/",
    "internal/persistence/postgres/migrations/",
)
migrations = sorted(name for name in paths
                    if name.startswith(migration_prefixes) and name.endswith(".sql"))
proto_paths = sorted(name for name in paths if name.startswith("api/proto/") and name.endswith(".proto"))
spec = "api/openapi.yaml"
if not migrations and not proto_paths and spec not in paths:
    print(f"Baseline {base} has no prior contract or migration.")
    sys.exit(0)
for name in migrations:
    # Compare blobs, independent of checkout line-ending settings.
    current = subprocess.run(["git", "show", f"HEAD:{name}"], capture_output=True)
    if current.returncode or git("show", f"{base}:{name}") != current.stdout:
        sys.exit(f"Published migration changed: {name}. Add a new numbered migration.")
with tempfile.TemporaryDirectory() as directory:
    work = Path(directory)
    if spec in paths:
        previous = work / "previous.yaml"
        previous.write_bytes(git("show", f"{base}:{spec}"))
        subprocess.run(["oasdiff", "breaking", str(previous), spec, "--fail-on", "ERR"], check=True)
    if proto_paths:
        previous = work / "proto"
        for name in proto_paths:
            filename = previous / Path(name).relative_to("api/proto")
            filename.parent.mkdir(parents=True, exist_ok=True)
            filename.write_bytes(git("show", f"{base}:{name}"))
        subprocess.run(["buf", "breaking", "api/proto", "--against", str(previous),
                        "--config", '{"version":"v1","breaking":{"use":["FILE"]}}'], check=True)
print("Compatibility checks passed against", base)
