#!/usr/bin/env node
"use strict";

const { spawn } = require("node:child_process");

const platforms = {
  "darwin-arm64": "@pandause/darwin-arm64",
  "darwin-x64": "@pandause/darwin-x64",
  "linux-x64": "@pandause/linux-x64",
  "linux-arm64": "@pandause/linux-arm64",
  "win32-x64": "@pandause/win32-x64",
};

const key = `${process.platform}-${process.arch}`;
const pkg = platforms[key];
if (!pkg) {
  process.stderr.write(`pandause: unsupported platform ${key}\n`);
  process.exit(1);
}

const ext = process.platform === "win32" ? ".exe" : "";
let binPath;
try {
  binPath = require.resolve(`${pkg}/bin/pandause${ext}`);
} catch {
  process.stderr.write(`pandause: missing binary package ${pkg}; reinstall without --omit=optional\n`);
  process.exit(1);
}

const child = spawn(binPath, process.argv.slice(2), { stdio: "inherit" });

for (const sig of ["SIGINT", "SIGTERM"]) {
  process.on(sig, () => child.kill(sig));
}

child.on("error", (err) => {
  process.stderr.write(`pandause: failed to start ${binPath}: ${err.message}\n`);
  process.exit(1);
});

child.on("exit", (code, signal) => {
  if (signal) {
    process.removeAllListeners(signal);
    process.kill(process.pid, signal);
    return;
  }
  process.exit(code ?? 1);
});
