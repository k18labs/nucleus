import { spawnSync } from "node:child_process";
import { mkdir, writeFile } from "node:fs/promises";
import { fileURLToPath } from "node:url";
import { join, resolve } from "node:path";
import openapiTS, { astToString } from "openapi-typescript";

const root = fileURLToPath(new URL("../../../", import.meta.url));
const out = join(root, "sdk", "typescript", "src", "generated");
const protoc = process.env.PROTOC || "protoc";
function run(args) {
  const result = spawnSync(protoc, args, { encoding: "utf8" });
  if (result.error) throw result.error;
  if (result.status !== 0) throw new Error(result.stderr || "protoc failed");
  return result.stdout.trim();
}
if (run(["--version"]) !== "libprotoc 36.2")
  throw new Error("Set PROTOC to protoc 36.2.");
await mkdir(out, { recursive: true });
const plugin =
  process.env.TS_PROTO_PLUGIN ||
  resolve(
    root,
    "node_modules",
    ".bin",
    "protoc-gen-ts_proto" +
      (process.platform === "win32" ? ".cmd" : ""),
  );
const protoRoot = join(root, "api", "proto");
run([
  "-I" + protoRoot,
  "--plugin=protoc-gen-ts_proto=" + plugin,
  "--ts_proto_out=" + out,
  "--ts_proto_opt=onlyTypes=true,forceLong=bigint,useDate=false,esModuleInterop=true,outputServices=none,importSuffix=.js",
  join(protoRoot, "nucleus", "v1", "database.proto"),
]);
const api = await openapiTS(
  new URL("../../../api/openapi.yaml", import.meta.url),
);
await writeFile(
  join(out, "openapi.ts"),
  "// Generated from api/openapi.yaml. Run npm run generate:sdk.\n" +
    astToString(api),
);
