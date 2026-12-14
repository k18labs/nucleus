import { readFile, writeFile } from "node:fs/promises";
const packages = ["react", "react-dom", "scheduler", "lossless-json"];
const notices = [];
for (const name of packages) {
  const dir = new URL("../node_modules/" + name + "/", import.meta.url);
  const manifest = JSON.parse(
    await readFile(new URL("package.json", dir), "utf8"),
  );
  if (manifest.license !== "MIT")
    throw new Error("Review changed runtime license for " + name);
  const license = (
    await readFile(
      new URL(name === "lossless-json" ? "LICENSE.md" : "LICENSE", dir),
      "utf8",
    )
  )
    .replaceAll("\r\n", "\n")
    .trim();
  notices.push(name + " " + manifest.version + "\n\n" + license);
}
await writeFile(
  new URL("licenses.txt", import.meta.url),
  notices.join("\n\n") + "\n",
);
