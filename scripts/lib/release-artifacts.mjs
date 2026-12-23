import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { readFileSync, statSync } from "node:fs";
import { resolve } from "node:path";

// 对齐 Gradle 使用的 Properties.load(InputStream)，保留值末尾的空格。
export function readJavaProperties(file) {
  const values = new Map();
  const decode = (text) => text.replace(/\\(u[0-9a-fA-F]{4}|u|[\s\S])/g, (_, escaped) => {
    if (escaped === "u") throw new Error("Java 属性文件包含无效的 Unicode 转义");
    if (escaped.length === 5) return String.fromCharCode(parseInt(escaped.slice(1), 16));
    return { t: "\t", r: "\r", n: "\n", f: "\f" }[escaped] ?? escaped;
  });
  let logical = "";
  let continued = false;
  for (const raw of (readFileSync(file, "latin1") + "\n").split(/\r\n|\r|\n/)) {
    const line = raw.replace(/^[ \t\f]+/, "");
    if (!continued && (!line || /^[#!]/.test(line))) continue;
    const slashes = line.match(/\\+$/)?.[0].length ?? 0;
    continued = slashes % 2 === 1;
    logical += continued ? line.slice(0, -1) : line;
    if (continued) continue;

    // 扫过属性名中的转义字符，找到第一个未转义的分隔符。
    const key = logical.match(/^(?:\\[\s\S]|[^\\ \t\f=:])*/)[0];
    const value = logical.slice(key.length).replace(/^[ \t\f]*[=:]?[ \t\f]*/, "");
    values.set(decode(key), decode(value));
    logical = "";
  }
  return values;
}

// Gradle 的 file(...) 始终相对于 android/app，跟启动脚本时的工作目录无关。
export function androidStoreFile(androidDir, configured) {
  const file = resolve(androidDir, "app", configured);
  if (!statSync(file, { throwIfNoEntry: false })?.isFile()) {
    throw new Error(`Android 正式签名文件不存在：${file}`);
  }
  return file;
}

// apksigner 只输出公开证书摘要。用 keytool 导出指定别名的公开证书比对，
// 不把密码放在参数或报错中。只允许一个与配置一致的发布签名。
export function verifyReleaseApk(file, signing, signer, run = execFileSync) {
  let output, certificate;
  try {
    const args = ["verify", "--print-certs", file];
    output = signer.endsWith(".jar")
      ? run("java", ["-jar", signer, ...args], { encoding: "utf8" })
      : run(signer, args, { encoding: "utf8" });
    certificate = run("keytool", [
      "-exportcert", "-keystore", signing.storeFile, "-alias", signing.keyAlias, "-storepass:env", "MILEVIA_VERIFY_PASSWORD",
    ], { env: { ...process.env, MILEVIA_VERIFY_PASSWORD: signing.storePassword } });
  } catch {
    throw new Error("无法验证 APK 签名，请检查 Android SDK Build Tools、JDK 与正式签名配置。");
  }
  const fingerprints = [...output.matchAll(/^Signer #\d+ certificate SHA-256 digest:\s*([0-9a-f]{64})\s*$/gim)];
  if (fingerprints.length !== 1 || !certificate.length ||
      fingerprints[0][1].toLowerCase() !== createHash("sha256").update(certificate).digest("hex")) {
    throw new Error("APK 签名与正式发布证书不符，请使用对应的签名配置重新构建。");
  }
}

// NSIS 的产品信息来自 Windows 版本资源。路径通过环境变量传递，避免拼进命令。
export function verifyDesktopInstaller(file, product, version, run = execFileSync) {
  let info;
  try {
    info = JSON.parse(run("powershell.exe", ["-NoProfile", "-NonInteractive", "-Command",
      "[Console]::OutputEncoding=[Text.Encoding]::UTF8; [Diagnostics.FileVersionInfo]::GetVersionInfo($env:MILEVIA_VERIFY_INSTALLER) | Select-Object ProductName,ProductVersion | ConvertTo-Json -Compress",
    ], { encoding: "utf8", windowsHide: true, env: { ...process.env, MILEVIA_VERIFY_INSTALLER: file } }).trim());
  } catch {
    throw new Error("无法读取 NSIS 安装包的版本信息，请在 Windows 上核对安装包或重新构建。");
  }
  if (info?.ProductName !== product || ![version, `${version}.0`].includes(info.ProductVersion)) {
    throw new Error(`安装包内的产品或版本与 ${product} ${version} 不符，请重新构建。`);
  }
}
