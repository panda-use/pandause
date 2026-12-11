import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { parseArgs } from "node:util";

const repoRoot = path.resolve(import.meta.dirname, "..");
const { values: opts } = parseArgs({
  options: {
    version: { type: "string" },
    dist: { type: "string" },
    out: { type: "string", default: "dist/npm" },
    repo: { type: "string", default: process.env.GITHUB_REPOSITORY || "panda-use/pandause" },
    publish: { type: "boolean" },
    "update-server-json": { type: "boolean" },
  },
});
if (!opts.dist || !opts.version) throw new Error("--dist and --version are required");
opts.version = opts.version.replace(/^v/, "");

function writeJson(filePath, data) {
  fs.writeFileSync(filePath, `${JSON.stringify(data, null, 2)}\n`);
}

function publish(cwd, tag) {
  execFileSync("npm", ["publish", "--provenance", "--access", "public", "--tag", tag], { cwd, stdio: "inherit" });
}

const [owner, repoName] = opts.repo.split("/");
if (!owner || !repoName) throw new Error(`invalid --repo: ${opts.repo}`);

const repoUrl = `https://github.com/${opts.repo}`;
const gitRepoUrl = `git+${repoUrl}.git`;
const mcpName = `io.github.${owner.toLowerCase()}/${repoName.toLowerCase()}`;
const distDir = path.resolve(opts.dist);
const outDir = path.resolve(opts.out);
const licensePath = path.join(repoRoot, "LICENSE");
const readmePath = path.join(repoRoot, "README.md");

const rootOutDir = path.join(outDir, "pandause");
fs.rmSync(rootOutDir, { recursive: true, force: true });
fs.cpSync(path.join(repoRoot, "npm", "pandause"), rootOutDir, { recursive: true });
fs.chmodSync(path.join(rootOutDir, "bin", "cli.js"), 0o755);
fs.copyFileSync(licensePath, path.join(rootOutDir, "LICENSE"));
if (fs.existsSync(readmePath)) {
  const rawBase = `https://raw.githubusercontent.com/${opts.repo}/v${opts.version}/assets/`;
  const readme = fs.readFileSync(readmePath, "utf8").replaceAll("](./assets/", `](${rawBase}`);
  fs.writeFileSync(path.join(rootOutDir, "README.md"), readme);
}

const rootPkgPath = path.join(rootOutDir, "package.json");
const rootPkg = JSON.parse(fs.readFileSync(rootPkgPath, "utf8"));
rootPkg.version = opts.version;
rootPkg.mcpName = mcpName;
rootPkg.repository = { type: "git", url: gitRepoUrl };
rootPkg.optionalDependencies = {};

const platforms = ["darwin-arm64", "darwin-x64", "linux-x64", "linux-arm64", "win32-x64"];
for (const platform of platforms) {
  const [os, cpu] = platform.split("-");
  const files = [platform === "win32-x64" ? "pandause.exe" : "pandause"];
  if (platform.startsWith("darwin-")) files.push("sg-macos");
  const targetDir = path.join(outDir, platform);
  fs.mkdirSync(targetDir, { recursive: true });
  const version = `${opts.version}-${platform}`;
  rootPkg.optionalDependencies[`@pandause/native-${platform}`] = `npm:${rootPkg.name}@${version}`;
  const { name, repository, license } = rootPkg;
  writeJson(path.join(targetDir, "package.json"), { name, version, repository, license, os: [os], cpu: [cpu], files });
  fs.copyFileSync(licensePath, path.join(targetDir, "LICENSE"));
  for (const file of files) {
    const target = path.join(targetDir, file);
    fs.copyFileSync(path.join(distDir, platform, file), target);
    fs.chmodSync(target, 0o755);
  }
}

writeJson(rootPkgPath, rootPkg);

if (opts["update-server-json"]) {
  const serverJsonPath = path.join(repoRoot, "server.json");
  const serverJson = JSON.parse(fs.readFileSync(serverJsonPath, "utf8"));
  serverJson.name = mcpName;
  serverJson.version = opts.version;
  serverJson.repository = { url: repoUrl, source: "github" };
  for (const pkg of serverJson.packages || []) {
    if (pkg.registryType === "npm") pkg.version = opts.version;
  }
  writeJson(serverJsonPath, serverJson);
}

if (opts.publish) {
  for (const platform of platforms) publish(path.join(outDir, platform), platform);
  publish(rootOutDir, "latest");
}
