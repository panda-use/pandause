import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

function parseArgs(argv) {
  const opts = {
    version: "",
    dist: "",
    out: "dist/npm",
    repo: process.env.GITHUB_REPOSITORY || "panda-use/pandause",
    publish: false,
    updateServerJson: false,
  };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === "--version") opts.version = (argv[++i] || "").replace(/^v/, "");
    else if (arg === "--dist") opts.dist = argv[++i] || "";
    else if (arg === "--out") opts.out = argv[++i] || "";
    else if (arg === "--repo") opts.repo = argv[++i] || "";
    else if (arg === "--publish") opts.publish = true;
    else if (arg === "--update-server-json") opts.updateServerJson = true;
    else throw new Error(`unknown argument: ${arg}`);
  }
  if (!opts.version) throw new Error("--version is required");
  if (!opts.dist) throw new Error("--dist is required");
  return opts;
}

function writeJson(filePath, data) {
  fs.writeFileSync(filePath, `${JSON.stringify(data, null, 2)}\n`);
}

function copyIfExists(src, dest) {
  if (fs.existsSync(src)) fs.copyFileSync(src, dest);
}

const opts = parseArgs(process.argv.slice(2));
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
copyIfExists(licensePath, path.join(rootOutDir, "LICENSE"));
if (fs.existsSync(readmePath)) {
  const rawBase = `https://raw.githubusercontent.com/${opts.repo}/v${opts.version}/assets/`;
  const readme = fs.readFileSync(readmePath, "utf8").replaceAll("](./assets/", `](${rawBase}`);
  fs.writeFileSync(path.join(rootOutDir, "README.md"), readme);
}

for (const platform of ["darwin-arm64", "darwin-x64", "linux-x64", "linux-arm64", "win32-x64"]) {
  const files = [platform === "win32-x64" ? "pandause.exe" : "pandause"];
  if (platform.startsWith("darwin-")) files.push("sg-macos");
  const targetDir = path.join(rootOutDir, "native", platform);
  fs.mkdirSync(targetDir, { recursive: true });
  for (const file of files) {
    const target = path.join(targetDir, file);
    fs.copyFileSync(path.join(distDir, platform, file), target);
    fs.chmodSync(target, 0o755);
  }
}

const rootPkgPath = path.join(rootOutDir, "package.json");
const rootPkg = JSON.parse(fs.readFileSync(rootPkgPath, "utf8"));
rootPkg.version = opts.version;
rootPkg.mcpName = mcpName;
rootPkg.repository = { type: "git", url: gitRepoUrl };
writeJson(rootPkgPath, rootPkg);

if (opts.updateServerJson) {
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
  execFileSync("npm", ["publish", "--provenance", "--access", "public"], {
    cwd: rootOutDir,
    stdio: "inherit",
  });
}
