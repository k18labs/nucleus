import { execFileSync } from "node:child_process";
import { readFileSync, readdirSync } from "node:fs";
import { join } from "node:path";

const npm = process.env.npm_execpath;
if (!npm) throw new Error("Run npm run check:licenses from the workspace root.");
const tree = JSON.parse(execFileSync(process.execPath, [
  npm, "ls", "--all", "--omit=dev", "--json", "--workspaces",
], { encoding: "utf8" }));
const normalize = text => text.replaceAll("\r\n", "\n").trim();

function checkDependencies(dependencies, notices) {
  for (const [name, pkg] of Object.entries(dependencies ?? {})) {
    const dir = join("node_modules", name);
    const installed = JSON.parse(readFileSync(join(dir, "package.json"), "utf8"));
    if (installed.version !== pkg.version || !notices.includes(name + " " + pkg.version)) {
      throw new Error("Review the bundled notices for " + name + " " + pkg.version);
    }
    const files = readdirSync(dir).filter(name => /^licen[sc]e(?:\.|$)/i.test(name));
    if (!files.some(file => notices.includes(normalize(readFileSync(join(dir, file), "utf8"))))) {
      throw new Error("Missing upstream license text for " + name);
    }
    checkDependencies(pkg.dependencies, notices);
  }
}

for (const [workspace, file] of [
  ["@k18labs/nucleus-console", "console/licenses.txt"],
  ["@k18labs/nucleus", "sdk/typescript/THIRD-PARTY-NOTICES.md"],
]) {
  checkDependencies(tree.dependencies[workspace].dependencies, normalize(readFileSync(file, "utf8")));
}
console.log("Console and SDK runtime dependencies match bundled license notices.");
