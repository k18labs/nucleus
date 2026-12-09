"""Compare the public API and immutable migrations against a previous commit."""
from pathlib import Path
import re
import subprocess
import sys
import tempfile

base = sys.argv[1]
if not re.fullmatch(r"[0-9a-f]{40}", base):
    sys.exit("Expected a full base commit SHA")
if base == "0" * 40:
    # A new branch has no previous ref. Use the parent when this is not the first commit.
    parent = subprocess.run(["git", "rev-parse", "--verify", "HEAD^"], capture_output=True, text=True)
    if parent.returncode:
        print("First commit has no earlier public contract.")
        sys.exit(0)
    base = parent.stdout.strip()

def git(*args):
    return subprocess.check_output(["git", *args])

paths = set(git("ls-tree", "-r", "--name-only", base).decode().splitlines())
prefix = "internal/persistence/sqlite/migrations/"
for name in sorted(paths):
    if name.startswith(prefix) and name.endswith(".sql"):
        # Compare blobs, independent of checkout line-ending settings.
        if git("show", f"{base}:{name}") != git("show", f"HEAD:{name}"):
            sys.exit(f"Published migration changed: {name}. Add a new numbered migration.")
with tempfile.TemporaryDirectory() as directory:
    work = Path(directory)
    spec = "api/openapi.yaml"
    if spec in paths:
        previous = work / "previous.yaml"
        previous.write_bytes(git("show", f"{base}:{spec}"))
        subprocess.run(["oasdiff", "breaking", str(previous), spec, "--fail-on", "ERR"], check=True)
    proto_paths = [name for name in paths if name.startswith("api/proto/") and name.endswith(".proto")]
    if proto_paths:
        previous = work / "proto"
        for name in sorted(proto_paths):
            filename = previous / Path(name).relative_to("api/proto")
            filename.parent.mkdir(parents=True, exist_ok=True)
            filename.write_bytes(git("show", f"{base}:{name}"))
        subprocess.run(["buf", "breaking", "api/proto", "--against", str(previous),
                        "--config", '{"version":"v1","breaking":{"use":["FILE"]}}'], check=True)
print("Compatibility checks passed against", base)
