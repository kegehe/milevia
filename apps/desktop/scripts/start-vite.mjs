import { spawn } from "node:child_process";
import { readFileSync } from "node:fs";
import { resolve } from "node:path";

const { build } = JSON.parse(readFileSync(new URL("../src-tauri/tauri.conf.json", import.meta.url), "utf8"));
const { hostname, port } = new URL(build.devUrl);
const web = resolve(import.meta.dirname, "../../web");
// Include the checkout path in the listener's command line so it can be
// identified after the Tauri process has exited.
const vite = spawn(process.execPath, [
  resolve(web, "node_modules/vite/bin/vite.js"),
  "--config", resolve(web, "vite.config.ts"),
  "--host", hostname, "--port", port, "--strictPort",
], { stdio: "inherit" });

for (const signal of ["SIGINT", "SIGTERM"]) {
  process.on(signal, () => vite.kill(signal));
}
vite.once("error", (error) => {
  console.error(error.message);
  process.exitCode = 1;
});
vite.once("exit", (code) => { process.exitCode = code ?? 1; });
