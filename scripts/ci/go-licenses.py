"""Inventory modules linked by the Go CLI on the supported development targets."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import subprocess

parser = argparse.ArgumentParser()
parser.add_argument("--update", action="store_true", help="write the new inventory for review")
args = parser.parse_args()
modules = {}
for platform, arch in [("linux", "amd64"), ("linux", "arm64"), ("windows", "amd64")]:
    deps = subprocess.check_output(["go", "list", "-mod=readonly", "-deps", "-f",
        "{{with .Module}}{{.Path}}|{{.Version}}|{{.Dir}}{{end}}", "./cmd/nucleus"],
        text=True, env=dict(os.environ, GOOS=platform, GOARCH=arch, CGO_ENABLED="0"))
    for row in set(deps.splitlines()) - {""}:
        name, version, directory = row.split("|", 2)
        if version:
            modules[name] = (version, Path(directory))
review = {}
for name, (version, directory) in sorted(modules.items()):
    notices = {f.name: hashlib.sha256(f.read_bytes()).hexdigest() for f in directory.iterdir()
               if f.is_file() and f.name.upper().startswith(("LICENSE", "COPYING", "NOTICE"))}
    if not notices:
        raise SystemExit(f"No license text found for {name} {version}. Review the module.")
    review[name] = {"version": version, "notices": notices}
manifest = Path("docs/licenses/go-modules.json")
if args.update:
    manifest.parent.mkdir(parents=True, exist_ok=True)
    manifest.write_text(json.dumps(review, indent=2, sort_keys=True) + "\n", encoding="utf-8")
elif json.loads(manifest.read_text(encoding="utf-8")) != review:
    raise SystemExit("Go runtime modules or license files changed. Review their terms and update the inventory.")
print(f"Checked Go license inventory for {len(review)} linked modules.")
