import { spawnSync } from "node:child_process";

const modules = ["apps/control-server", "apps/cloud-control", "apps/agent"];
const result = spawnSync("gofmt", ["-l", ...modules], { encoding: "utf8" });

if (result.error) {
  console.error("无法运行 gofmt，请确认 Go 工具链已加入 PATH。");
  process.exitCode = 1;
} else if (result.status !== 0) {
  console.error(result.stderr.trim() || "gofmt 检查失败。");
  process.exitCode = 1;
} else if (result.stdout.trim()) {
  console.error("以下 Go 文件需要用 gofmt -w 格式化。");
  console.error(result.stdout.trim());
  process.exitCode = 1;
}
