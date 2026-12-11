import { spawnSync } from "node:child_process";
const result = spawnSync(
  "go",
  [
    "test",
    "-count=1",
    "-timeout",
    "8m",
    "-v",
    "./internal/core",
    "-run",
    "^TestConsoleChromium$",
  ],
  {
    stdio: "inherit",
    env: { ...process.env, NUCLEUS_CONSOLE_BROWSER_TEST: "1" },
  },
);
process.exitCode = result.status ?? 1;
