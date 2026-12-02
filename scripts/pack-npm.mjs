import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const PLATFORMS = [
  { key: "darwin-arm64", os: "darwin", cpu: "arm64", bin: "pandause", extras: ["sg-macos"] },
  { key: "darwin-x64", os: "darwin", cpu: "x64", bin: "pandause", extras: ["sg-macos"] },
  { key: "linux-x64", os: "linux", cpu: "x64", bin: "pandause", extras: [] },
  { key: "linux-arm64", os: "linux", cpu: "arm64", bin: "pandause", extras: [] },
  { key: "win32-x64", os: "win32", cpu: "x64", bin: "pandause.exe", extras: [] },
];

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

fs.mkdirSync(outDir, { recursive: true });

const stagedPlatforms = [];
const missing = [];
for (const p of PLATFORMS) {
  const srcDir = path.join(distDir, p.key);
  const srcBin = path.join(srcDir, p.bin);
  if (!fs.existsSync(srcBin)) {
    missing.push(`${p.key}/${p.bin}`);
    for (const extra of p.extras) {
      if (!fs.existsSync(path.join(srcDir, extra))) missing.push(`${p.key}/${extra}`);
    }
    continue;
  }

  const pkgDir = path.join(outDir, p.key);
  const binDir = path.join(pkgDir, "bin");
  fs.rmSync(pkgDir, { recursive: true, force: true });
  fs.mkdirSync(binDir, { recursive: true });

  const destBin = path.join(binDir, p.bin);
  fs.copyFileSync(srcBin, destBin);
  if (p.os !== "win32") fs.chmodSync(destBin, 0o755);

  for (const extra of p.extras) {
    const srcExtra = path.join(srcDir, extra);
    if (!fs.existsSync(srcExtra)) {
      missing.push(`${p.key}/${extra}`);
      continue;
    }
    const destExtra = path.join(binDir, extra);
    fs.copyFileSync(srcExtra, destExtra);
    if (p.os !== "win32") fs.chmodSync(destExtra, 0o755);
  }

  copyIfExists(licensePath, path.join(pkgDir, "LICENSE"));
  writeJson(path.join(pkgDir, "package.json"), {
    name: `@pandause/${p.key}`,
    version: opts.version,
    description: `Pandause native binary for ${p.key}`,
    license: "MIT",
    os: [p.os],
    cpu: [p.cpu],
    repository: { type: "git", url: gitRepoUrl },
    files: ["bin"],
  });
  stagedPlatforms.push(pkgDir);
}

const rootOutDir = path.join(outDir, "pandause");
fs.rmSync(rootOutDir, { recursive: true, force: true });
fs.cpSync(path.join(repoRoot, "npm", "pandause"), rootOutDir, { recursive: true });
fs.chmodSync(path.join(rootOutDir, "bin", "cli.js"), 0o755);
copyIfExists(licensePath, path.join(rootOutDir, "LICENSE"));
copyIfExists(readmePath, path.join(rootOutDir, "README.md"));

const rootPkgPath = path.join(rootOutDir, "package.json");
const rootPkg = JSON.parse(fs.readFileSync(rootPkgPath, "utf8"));
rootPkg.version = opts.version;
rootPkg.mcpName = mcpName;
rootPkg.repository = { type: "git", url: gitRepoUrl };
rootPkg.optionalDependencies = Object.fromEntries(
  PLATFORMS.map((p) => [`@pandause/${p.key}`, opts.version]),
);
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
  if (missing.length > 0) throw new Error(`missing required binaries: ${missing.join(", ")}`);
  for (const dir of [...stagedPlatforms, rootOutDir]) {
    execFileSync("npm", ["publish", "--provenance", "--access", "public"], {
      cwd: dir,
      stdio: "inherit",
    });
  }
}
