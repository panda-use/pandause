#!/usr/bin/env node
"use strict";

const { spawn } = require("node:child_process");

const path = require("node:path");
const platform = `${process.platform}-${process.arch}`;
const executable = process.platform === "win32" ? "pandause.exe" : "pandause";
const binPath = path.join(__dirname, "..", "native", platform, executable);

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
