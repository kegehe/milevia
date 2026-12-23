#!/usr/bin/env node
// Milevia 手机端发版脚本 —— 升 Android 版本号 + 出 APK + 更新清单里的 android 段。
//
// 与 release.mjs 分开的原因：那条流程绑定桌面端（会一并升 tauri/Cargo/desktop 三处
// 版本、并要求 tauri 签名），而手机端要的是完全不同的清单策略（见下面 §4）。
//
// 用法（在仓库根目录）：
//   node scripts/release-mobile.mjs 0.1.6 "修复了…"
//   node scripts/release-mobile.mjs --bump-only 0.1.6      # 只同步 Android 版本号
//   node scripts/release-mobile.mjs 0.1.6 "…" --no-build   # 复用已有 APK，只更新清单
//   node scripts/release-mobile.mjs 0.1.6 "…" --deploy     # 上传：自建更新源 + GitHub Release 资产
//   node scripts/release-mobile.mjs 0.1.6 "…" --allow-debug # 无正式签名时用 debug 签名（可配合 --deploy）
//
// 环境变量：
//   MILEVIA_DOWNLOAD_BASE  自建源清单里 APK 的下载基地址（默认自建服务器
//                          https://keyanjia.info:8443/updates）
//   MILEVIA_DEPLOY_TARGET  --deploy 的 scp 目标（如 root@host:/var/www/milevia/dist/updates/）
//   MILEVIA_ANDROID_KEYSTORE / _PASSWORD / _KEY_ALIAS / _KEY_PASSWORD
//                           Android 正式签名。也可放 apps/web/android/keystore.properties。
//                           缺失时回退 debug 签名（历史一直如此，见 docs/33），--deploy 照发，
//                           但必须显式加 --allow-debug 确认，避免误把 debug 包当真签名发布。
//
// 清单会写两份，下载地址分别指向两个能真正下到包的地方（见 scripts/lib/update-manifest.mjs）：
//   release/updates/latest.json → 自建源（传到服务器的 /updates/），国内快，主用路径
//   仓库根 latest.json           → GitHub Pages 备用源，地址指向 GitHub Release 资产
// 本地打包只生成自建源预览；正式发布从线上主清单合并，GitHub 上传成功后再更新备用清单。
//
// 注意：versionCode 必须单调递增，Android 只认它。versionName 是给人看的，因此允许
// 手机端与桌面端各自递增（桌面端 release.mjs 已不再改 Android 版本号）。

import { execFileSync } from "node:child_process";
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { androidStoreFile, readJavaProperties, verifyReleaseApk } from "./lib/release-artifacts.mjs";
import {
  assertAndroidDownloadURL,
  assertDownloadBase,
  fileSha256,
  hasWindowsDownload,
  publishRelease,
  readManifest,
  readRemoteManifest,
  setPlatform,
  toSelfHostedManifest,
  writeManifest,
} from "./lib/update-manifest.mjs";

const repoRoot = resolve(dirname(fileURLToPath(import.meta.url)), "..");
const webDir = join(repoRoot, "apps/web");
const androidDir = join(webDir, "android");
const releaseDir = join(repoRoot, "release");
const updatesDir = join(releaseDir, "updates");

const args = process.argv.slice(2);
const bumpOnly = args.includes("--bump-only");
const noBuild = args.includes("--no-build");
const deploy = args.includes("--deploy");
const deployTarget = process.env.MILEVIA_DEPLOY_TARGET;
const allowDebug = args.includes("--allow-debug");
const positional = args.filter((a) => !a.startsWith("--"));

if (positional.length < 1) {
  throw new Error(
    "缺少版本号参数。\n示例:\n  node scripts/release-mobile.mjs 0.1.6 \"修复了XX\"\n  node scripts/release-mobile.mjs --bump-only 0.1.6",
  );
}
const nextVersion = positional[0];
const notes = positional.slice(1).join(" ") || "Milevia 手机端新版本";
if (!/^\d+\.\d+\.\d+$/.test(nextVersion)) {
  throw new Error(`版本号必须形如 0.1.6（MAJOR.MINOR.PATCH），收到：${nextVersion}`);
}
if (!bumpOnly && deploy && !deployTarget) {
  throw new Error("--deploy 需要设置 MILEVIA_DEPLOY_TARGET（scp 目标目录，例如 root@host:/var/www/milevia/dist/updates/）");
}

/* ── 1. 升 Android 版本号 ────────────────────────────────── */
const gradleFile = join(androidDir, "app/build.gradle");
const gradleSource = readFileSync(gradleFile, "utf8");

function findAapt2() {
  const config = join(androidDir, "local.properties");
  const localSdk = existsSync(config) ? readJavaProperties(config).get("sdk.dir") : null;
  const name = process.platform === "win32" ? "aapt2.exe" : "aapt2";
  const roots = [localSdk && resolve(androidDir, localSdk), process.env.ANDROID_HOME, process.env.ANDROID_SDK_ROOT];
  for (const root of roots.filter(Boolean)) {
    const buildTools = join(root, "build-tools");
    if (!existsSync(buildTools)) continue;
    const versions = readdirSync(buildTools).sort((a, b) => b.localeCompare(a, "en", { numeric: true }));
    for (const version of versions) {
      const executable = join(buildTools, version, name);
      if (existsSync(executable)) return executable;
    }
  }
  return "aapt2";
}

function inspectApk(file) {
  if (!existsSync(file)) throw new Error(`未找到 Android 安装包：${file}，请先构建对应的 APK。`);
  const digest = fileSha256(file);
  let badging;
  try {
    badging = execFileSync(findAapt2(), ["dump", "badging", file], { encoding: "utf8" });
  } catch (error) {
    if (error.code === "ENOENT") {
      throw new Error("找不到 aapt2。请安装 Android SDK Build Tools，并在 ANDROID_HOME 或 android/local.properties 中配置 SDK 路径。");
    }
    throw new Error(`无法读取 APK 内的版本信息：${file}（${error.stderr?.trim() || error.message}）`);
  }
  const line = badging.split(/\r?\n/).find((text) => text.startsWith("package: "));
  return {
    applicationId: line?.match(/\bname='([^']+)'/)?.[1],
    versionName: line?.match(/\bversionName='([^']+)'/)?.[1],
    versionCode: Number(line?.match(/\bversionCode='(\d+)'/)?.[1]),
    digest,
  };
}

function isVersionCode(value) {
  return Number.isInteger(value) && value > 0 && value <= 2_147_483_647;
}

function resolveReleaseSigning() {
  const propertiesFile = join(androidDir, "keystore.properties");
  const requiredKeys = ["storeFile", "storePassword", "keyAlias", "keyPassword"];
  if (existsSync(propertiesFile)) {
    const values = readJavaProperties(propertiesFile);
    const missing = requiredKeys.filter((key) => !values.get(key));
    if (missing.length > 0) {
      throw new Error(`Android 正式签名配置不完整，${propertiesFile} 缺少：${missing.join(", ")}`);
    }
    return {
      storeFile: androidStoreFile(androidDir, values.get("storeFile")),
      storePassword: values.get("storePassword"),
      keyAlias: values.get("keyAlias"),
    };
  }

  const envKeys = {
    storeFile: "MILEVIA_ANDROID_KEYSTORE",
    storePassword: "MILEVIA_ANDROID_KEYSTORE_PASSWORD",
    keyAlias: "MILEVIA_ANDROID_KEY_ALIAS",
    keyPassword: "MILEVIA_ANDROID_KEY_PASSWORD",
  };
  const configured = Boolean(process.env[envKeys.storeFile]?.trim());
  if (!configured) return false;
  const missing = Object.values(envKeys).filter((key) => !process.env[key]?.trim());
  if (missing.length > 0) {
    throw new Error(`Android 正式签名环境变量不完整，缺少：${missing.join(", ")}`);
  }
  return {
    storeFile: androidStoreFile(androidDir, process.env[envKeys.storeFile]),
    storePassword: process.env[envKeys.storePassword],
    keyAlias: process.env[envKeys.keyAlias],
  };
}

const signing = bumpOnly ? null : resolveReleaseSigning();
const hasKeystore = Boolean(signing);
// 手机端历史上一直用 debug 签名发布（见 docs/33：切正式 keystore 是需卸载重装的独立决定），
// 所以 --deploy 也允许走 debug 签名，但要求显式加 --allow-debug —— 避免误把 debug 包当真签名发出去。
if (!bumpOnly && !hasKeystore && !allowDebug) {
  throw new Error("未配置 Android 正式签名。正式发包请配置 keystore.properties 或环境变量；确认用 debug 签名（历史默认）请显式加 --allow-debug。");
}
// 锚定行首，避免把注释里出现的 versionCode 之类文本当成真值（桌面脚本已踩过这个坑）。
const codeMatch = gradleSource.match(/^[ \t]*versionCode\s+(\d+)/m);
const nameMatch = gradleSource.match(/^[ \t]*versionName\s+"([^"]+)"/m);
if (!codeMatch || !nameMatch) {
  throw new Error(`无法从 ${gradleFile} 解析 versionCode / versionName，请确认 app/build.gradle 格式未变。`);
}
const currentCode = Number(codeMatch[1]);
const currentName = nameMatch[1];
const applicationId = gradleSource.match(/^[ \t]*applicationId\s*(?:=\s*)?["']([^"']+)["']/m)?.[1];
if (!isVersionCode(currentCode) || (!bumpOnly && !applicationId)) {
  throw new Error(`${gradleFile} 缺少有效的 versionCode 或 applicationId`);
}
const downloadBase = (process.env.MILEVIA_DOWNLOAD_BASE || "https://keyanjia.info:8443/updates").replace(/\/+$/, "");
if (!bumpOnly) {
  assertDownloadBase(downloadBase);
  assertAndroidDownloadURL(downloadBase);
}
const remote = deploy && !bumpOnly ? await readRemoteManifest(downloadBase) : null;
if (remote && !hasWindowsDownload(remote.manifest)) {
  throw new Error("主源清单缺少 Windows 下载条目，请先恢复或发布桌面更新。");
}
const onlineAndroid = remote?.manifest.platforms.android;
const onlineCode = onlineAndroid ? Number(onlineAndroid.versionCode) : 0;
if (onlineAndroid && !isVersionCode(onlineCode)) {
  throw new Error("主源清单的 Android versionCode 无效，请先恢复原清单。");
}
// 同一版本重跑沿用已发布的编号，新版本的编号须高于线上。
const localCode = currentName === nextVersion ? currentCode : currentCode + 1;
const samePublishedVersion = onlineAndroid?.version === nextVersion;

const buildType = hasKeystore ? "release" : "debug";
const gradleTask = hasKeystore ? "assembleRelease" : "assembleDebug";
const outputDir = join(androidDir, "app/build/outputs/apk", buildType);
const builtApkName = `app-${buildType}.apk`;
const builtApk = join(outputDir, builtApkName);
const reusedApk = noBuild && !bumpOnly ? inspectApk(builtApk) : null;
if (reusedApk) {
  if (signing) {
    const jar = join(dirname(findAapt2()), "lib", "apksigner.jar");
    verifyReleaseApk(builtApk, signing, existsSync(jar) ? jar : "apksigner");
  }
  const minimum = remote ? onlineCode + 1 : localCode;
  if (reusedApk.applicationId !== applicationId || reusedApk.versionName !== nextVersion ||
      !isVersionCode(reusedApk.versionCode) ||
      (samePublishedVersion ? reusedApk.versionCode !== onlineCode : reusedApk.versionCode < minimum)) {
    const expected = samePublishedVersion ? `versionCode ${onlineCode}` : `至少 versionCode ${minimum}`;
    throw new Error(`APK 内的版本信息与 ${applicationId} ${nextVersion}（${expected}）不符，请去掉 --no-build 重新构建。`);
  }
}
const nextCode = reusedApk?.versionCode ?? (samePublishedVersion ? onlineCode : Math.max(localCode, onlineCode + 1));
if (!isVersionCode(nextCode)) throw new Error(`无法生成有效的 Android versionCode：${nextCode}`);

writeFileSync(
  gradleFile,
  gradleSource
    .replace(/^([ \t]*versionCode\s+)\d+/m, `$1${nextCode}`)
    .replace(/^([ \t]*versionName\s+")[^"]+(")/m, `$1${nextVersion}$2`),
  "utf8",
);
console.log(`已同步 Android 版本号：versionCode ${currentCode} → ${nextCode}，versionName ${currentName} → ${nextVersion}`);

if (bumpOnly) {
  console.log("--bump-only：到此为止，未构建、未改清单。");
  process.exit(0);
}

/* ── 2. 构建 APK ─────────────────────────────────────────── */
if (!hasKeystore) {
  console.warn(
    "〔警告〕未找到 Android 正式签名配置（apps/web/android/keystore.properties 或 MILEVIA_ANDROID_KEYSTORE）：\n" +
      "         本次产出 debug 签名包。它只能覆盖安装同一台机器、同一个 debug keystore 打出的包；\n" +
      "         换机器或系统重装后，安装会因签名不一致失败，必须先卸载（手机上需重新配对）。",
  );
}
const apkFileName = `Milevia_${nextVersion}_android.apk`;
const apkPath = join(releaseDir, apkFileName);

if (!noBuild) {
  // 直接用 node 跑各工具的入口，不经过 pnpm 的 shell shim：这里要的是稳定的
  // "web 产物 + 原生工程同步 + gradle 出包"三步，任何一步失败都应该立刻停下。
  const tscBin = join(webDir, "node_modules/typescript/bin/tsc");
  const viteBin = join(webDir, "node_modules/vite/bin/vite.js");
  const capBin = join(webDir, "node_modules/@capacitor/cli/bin/capacitor");
  for (const [name, path] of [["typescript", tscBin], ["vite", viteBin], ["@capacitor/cli", capBin]]) {
    if (!existsSync(path)) throw new Error(`找不到 ${name} 的可执行入口：${path}\n请先在 apps/web 下安装依赖。`);
  }

  console.log("① 构建 Web 产物（tsc -b && vite build）…");
  execFileSync(process.execPath, [tscBin, "-b"], { cwd: webDir, stdio: "inherit" });
  execFileSync(process.execPath, [viteBin, "build"], { cwd: webDir, stdio: "inherit" });

  console.log("② 同步到原生工程（cap sync android）…");
  execFileSync(process.execPath, [capBin, "sync", "android"], { cwd: webDir, stdio: "inherit" });

  console.log(`③ 构建 APK（${gradleTask}）…`);
  execFileSync(process.platform === "win32" ? "gradlew.bat" : "./gradlew", [gradleTask], {
    cwd: androidDir,
    env: signing ? { ...process.env, MILEVIA_ANDROID_KEYSTORE: signing.storeFile } : process.env,
    stdio: "inherit",
    shell: process.platform === "win32",
  });
}

const packageInfo = reusedApk ?? inspectApk(builtApk);
if (packageInfo.applicationId !== applicationId || packageInfo.versionName !== nextVersion || packageInfo.versionCode !== nextCode) {
  throw new Error(`APK 内的版本信息与构建目标 ${applicationId} ${nextVersion}（versionCode ${nextCode}）不符。`);
}
mkdirSync(releaseDir, { recursive: true });
copyFileSync(builtApk, apkPath);
const apkSize = statSync(apkPath).size;
const apkSha256 = fileSha256(apkPath);
if (apkSha256 !== packageInfo.digest) throw new Error("APK 在版本校验后发生变化，请重新发布。");
console.log(`Android 安装包（${buildType} 签名）：${apkPath}`);
console.log(`  大小 ${apkSize} 字节 · sha256 ${apkSha256}`);

/* ── 3. 更新清单里的 android 段 ───────────────────────────── */
// 清单与桌面端共用。顶层的 version/notes/pub_date 以及 windows-x86_64 段属于桌面端，
// 这里【只替换 platforms.android】。若顺手把顶层 version 改成手机端版本号，桌面端会
// 认为有新版本可升、而它的下载地址仍指向旧的 .exe —— 一次手机发版就会把桌面端的更新
// 提示弄坏，所以必须原样保留。
const selfHostedManifestPath = join(updatesDir, "latest.json");
const local = deploy ? null : readManifest([selfHostedManifestPath, join(repoRoot, "latest.json")])?.manifest;
if (!remote && !local) {
  throw new Error(
    `找不到现有更新清单（找过 ${selfHostedManifestPath} 与 ${join(repoRoot, "latest.json")}）。\n` +
      "  请先用桌面端发版脚本生成一份，本脚本只在它之上合并 android 段，不会凭空造清单。",
  );
}
const manifest = remote
  ? { ...remote.manifest, platforms: { ...remote.manifest.platforms } }
  : toSelfHostedManifest(local, downloadBase);
const platform = "android";
setPlatform(manifest, platform, {
  version: nextVersion,
  versionCode: nextCode,
  notes,
  pub_date: new Date().toISOString(),
  url: `${downloadBase}/${apkFileName}`,
  size: apkSize,
  sha256: apkSha256,
  // Tauri 更新器把 platforms 读成 HashMap<String, { url, signature }>，signature 不是可选项 ——
  // 任何一段缺它都会让【整份清单】反序列化失败，报 "missing field `signature`"，而且这发生在
  // 版本比较之前：哪怕版本相同、根本不该更新，桌面端的检查更新也会直接报错。
  // android 不是 Tauri 的 target、这个字段永远不会被读取，但不给就会连累桌面端。
  // 这里放 APK 的 sha256（真实校验值），而不是伪造一个 minisign 签名。
  signature: apkSha256,
});

mkdirSync(updatesDir, { recursive: true });
writeManifest(selfHostedManifestPath, manifest);
copyFileSync(apkPath, join(updatesDir, apkFileName));
console.log(`已更新清单（仅替换 platforms.android，桌面端字段未动）：${selfHostedManifestPath}`);

/* ── 4. 发布：自建源 + GitHub Release 资产 ────────────────── */
if (deploy) {
  await publishRelease({
    repoRoot,
    target: deployTarget,
    downloadBase,
    baseline: remote,
    manifest,
    key: platform,
    title: `Milevia v${nextVersion}（Android）`,
    notes,
    file: apkPath,
    fileDigest: apkSha256,
    prune: ["Milevia_*_android.apk"],
  });
} else {
  console.log("\n本地打包完成。正式发布请设置 MILEVIA_DEPLOY_TARGET，再加 --deploy 重跑；已有安装包可用 --no-build。");
}
