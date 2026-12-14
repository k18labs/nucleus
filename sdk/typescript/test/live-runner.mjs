import { spawnSync } from "node:child_process";
const r = spawnSync(
  "go",
  [
    "test",
    "-count=1",
    "-timeout=2m",
    "-v",
    "./internal/core",
    "-run",
    "^TestTypeScriptSDKConsumers$",
  ],
  { stdio: "inherit", env: { ...process.env, NUCLEUS_SDK_LIVE_TEST: "1" } },
);
process.exitCode = r.status ?? 1;
