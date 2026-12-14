import { execFileSync } from "node:child_process";
import {
  mkdtemp,
  mkdir,
  readdir,
  copyFile,
  writeFile,
  rm,
  readFile,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const sdk = fileURLToPath(new URL("../", import.meta.url));
const root = await mkdtemp(join(tmpdir(), "nucleus-sdk-consumer-"));
function npm(args, cwd) {
  const cli = process.env.npm_execpath;
  if (!cli) throw new Error("Run npm run test:sdk-consumer.");
  execFileSync(process.execPath, [cli, ...args], { cwd, stdio: "inherit" });
}
try {
  npm(["pack", "--pack-destination", root], sdk);
  const [archive] = await readdir(root);
  const consumer = join(root, "consumer");
  await mkdir(consumer);
  // npm ci caches exact tarballs, but a cold CI cache has no registry
  // version index. Give the consumer the same integrity-locked inputs.
  const workspaceLock = JSON.parse(await readFile(join(sdk, "../../package-lock.json")));
  const sdkManifest = JSON.parse(await readFile(join(sdk, "package.json")));
  const archiveRef = "file:../" + archive;
  const ts = workspaceLock.packages["sdk/typescript/node_modules/typescript"] ??
    workspaceLock.packages["node_modules/typescript"];
  if (ts.version !== sdkManifest.devDependencies.typescript) throw new Error("Compiler pin differs");
  const manifest = { name: "nucleus-sdk-consumer-test", private: true, type: "module",
    dependencies: { [sdkManifest.name]: archiveRef, typescript: ts.version } };
  const packages = {
    "": { name: manifest.name, dependencies: manifest.dependencies },
    ["node_modules/" + sdkManifest.name]: { version: sdkManifest.version, resolved: archiveRef,
      dependencies: sdkManifest.dependencies },
    "node_modules/typescript": { version: ts.version, resolved: ts.resolved, integrity: ts.integrity, bin: ts.bin },
  };
  for (const [name, version] of Object.entries(sdkManifest.dependencies)) {
    const locked = workspaceLock.packages["sdk/typescript/node_modules/" + name] ??
      workspaceLock.packages["node_modules/" + name];
    if (locked?.version !== version) throw new Error("Missing locked SDK dependency: " + name);
    packages["node_modules/" + name] = locked;
  }
  await writeFile(join(consumer, "package.json"), JSON.stringify(manifest));
  await writeFile(join(consumer, "package-lock.json"), JSON.stringify({name: manifest.name, lockfileVersion: 3, packages}));
  await copyFile(join(sdk, "test", "consumer.ts"), join(consumer, "consumer.ts"));
  npm(["ci", "--offline", "--ignore-scripts", "--no-audit", "--no-fund"], consumer);
  const installed = join(consumer, "node_modules", "@k18labs", "nucleus");
  const pkg = JSON.parse(await readFile(join(installed, "package.json")));
  if (
    pkg.license !== "Apache-2.0" ||
    !(await readFile(join(installed, "LICENSE"), "utf8")).includes(
      "Apache License",
    )
  )
    throw new Error("Missing SDK license.");
  npm(["ls", "--all", "--omit=dev"], consumer);
  execFileSync(
    process.execPath,
    [
      join(consumer, "node_modules", "typescript", "bin", "tsc"),
      "--strict",
      "--module",
      "NodeNext",
      "--target",
      "es2022",
      "consumer.ts",
    ],
    { cwd: consumer, stdio: "inherit" },
  );
  execFileSync(process.execPath, ["consumer.js"], {
    cwd: consumer,
    stdio: "inherit",
  });
  console.log("Packed SDK consumer declarations and runtime imports passed.");
} finally {
  if (
    dirname(resolve(root)) !== resolve(tmpdir()) ||
    !basename(root).startsWith("nucleus-sdk-consumer-")
  )
    throw new Error("Unexpected consumer directory.");
  await rm(root, { recursive: true, force: true });
}
