// 更新清单的读写与分发 —— 桌面端 release.mjs 与手机端 release-mobile.mjs 共用。
//
// 这里的硬约束只有一条：**每张清单里的下载地址，必须指向"拿到这张清单的那台客户端
// 真能下到的地方"。**
//
//   - 自建源那张（keyanjia.info:8443/updates/latest.json）：地址指向自建服务器，
//     国内下载快，是主用路径。
//   - GitHub Pages 那张（kegehe.github.io/milevia/latest.json）：地址指向 GitHub
//     Release 资产。它存在的唯一理由是"自建源整个挂了"时，App 还能查到、还能下到。
//
// 备用清单只提供 GitHub 已发布的资产。两个源可能提供不同的版本。
//
// 顶层的 version/notes/pub_date 属于桌面端（桌面端更新器只读它）；platforms.android
// 属于手机端。两个脚本各自只写自己那部分，另一部分原样保留。

import { execFileSync } from "node:child_process";
import { createHash, randomUUID } from "node:crypto";
import {
  copyFileSync, existsSync, mkdtempSync, readFileSync, readdirSync, renameSync, rmdirSync, rmSync, writeFileSync,
} from "node:fs";
import { hostname } from "node:os";
import { basename, join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { isDeepStrictEqual } from "node:util";
import {
  GITHUB_RELEASE_MINIMUM_AGE_MS,
  GITHUB_RELEASE_VERSIONS_TO_KEEP,
  pruneLocalReleaseArtifacts,
  planGithubReleaseAssetPrune,
} from "./release-cleanup.mjs";

export const windowsPlatform = "windows-x86_64";
const windowsInstallerTargets = [`${windowsPlatform}-nsis`, `${windowsPlatform}-msi`];

export function hasWindowsDownload(manifest) {
  return Boolean(manifest.platforms[windowsPlatform] || manifest.platforms[`${windowsPlatform}-nsis`]);
}

/** 读第一份存在的清单；一份都没有则返回 null。 */
export function readManifest(candidates) {
  for (const file of candidates) {
    if (!existsSync(file)) continue;
    try {
      return { file, manifest: JSON.parse(readFileSync(file, "utf8")) };
    } catch (error) {
      throw new Error(`${file} 不是合法 JSON：${error.message}`);
    }
  }
  return null;
}

/** 读取线上主清单及其文件摘要，供发布时检查基线是否已被其他进程更新。 */
export async function readRemoteManifest(downloadBase, options) {
  return fetchManifest(`${downloadBase}/latest.json`, options);
}

async function fetchManifest(url, { allowMissing = false } = {}) {
  const response = await fetch(url, { cache: "no-store", signal: AbortSignal.timeout(15_000) });
  if (!response.ok) {
    await response.body?.cancel();
    if (allowMissing && response.status === 404) return null;
    throw new Error(`无法读取更新清单 ${url}（HTTP ${response.status}）`);
  }
  const content = Buffer.from(await response.arrayBuffer());
  let manifest;
  try {
    manifest = JSON.parse(content.toString("utf8"));
  } catch {
    throw new Error(`更新清单 ${url} 不是合法 JSON，请检查更新源及 SPA 回退规则`);
  }
  assertTauriCompatible(manifest, url);
  return { manifest, digest: sha256(content) };
}

/** 就地把某个平台段替换/新增，其它段原样保留。 */
export function setPlatform(manifest, key, entry) {
  if (!manifest.platforms || typeof manifest.platforms !== "object") manifest.platforms = {};
  if (key === windowsPlatform) {
    // Tauri 优先匹配安装器专用条目。切换 Windows 版本时由新通用条目接管。
    for (const target of windowsInstallerTargets) delete manifest.platforms[target];
  }
  manifest.platforms[key] = entry;
  return manifest;
}

function isPublicationDate(value) {
  const match = typeof value === "string" && value.match(
    /^(\d{4}-\d{2}-\d{2})[Tt ]((?:[01]\d|2[0-3]):[0-5]\d):([0-5]\d|60)(?:\.\d+)?([Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)$/,
  );
  if (!match || match[0] !== value) return false;
  const [, day, clock, second, offset] = match;
  const calendarDay = new Date(`${day}T00:00:00Z`);
  if (Number.isNaN(calendarDay.getTime()) || calendarDay.toISOString().slice(0, 10) !== day) return false;
  if (second !== "60") return true;
  // Tauri 接受 UTC 月末的闰秒，即正常的最后一秒加一秒后进入下个月。
  const nextSecond = new Date(Date.parse(`${day}T${clock}:59${offset}`) + 1000);
  return nextSecond.getUTCDate() === 1 && nextSecond.getUTCHours() === 0 && nextSecond.getUTCMinutes() === 0;
}

/**
 * 校验清单里每个平台段都满足 Tauri 更新器的结构要求，不满足就抛错。
 *
 * 为什么必须在写入前拦住：Tauri 的 `ReleaseManifestPlatform` 是
 * `{ url: Url, signature: String }`（signature 不是 Option），而 `platforms` 是
 * `HashMap<String, ReleaseManifestPlatform>` —— **任何一段缺 signature 都会让整份清单
 * 反序列化失败**，而且这个失败发生在**版本比较之前**：哪怕版本相同、根本不该更新，
 * 客户端的「检查更新」也会直接报 `missing field 'signature'`。
 *
 * 手机端的 android 段不是 Tauri 的 target、永远读不到这个字段，但结构上必须给一个，
 * 否则会连累桌面端。2026-09-11 就是因为往 platforms 里塞了不含 signature 的 android 段，
 * 导致已安装的桌面端全部报更新失败。这里做成写入入口的硬校验，杜绝重犯。
 */
function assertTauriCompatible(manifest, file) {
  const version = typeof manifest?.version === "string"
    ? manifest.version.match(/^v*(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*))?(?:\+[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*)?$/)
    : null;
  if (!version || version[0] !== manifest.version ||
      version.slice(1, 4).some((part) => BigInt(part) > 18446744073709551615n) ||
      version[4]?.split(".").some((part) => /^0\d+$/.test(part))) {
    throw new Error(`${file}: version 不是有效的语义化版本号`);
  }
  if (manifest.notes != null && typeof manifest.notes !== "string") {
    throw new Error(`${file}: notes 必须是字符串`);
  }
  if (manifest.pub_date != null && !isPublicationDate(manifest.pub_date)) {
    throw new Error(`${file}: pub_date 不是有效的 RFC 3339 日期`);
  }
  const platforms = manifest?.platforms;
  if (!platforms || typeof platforms !== "object" || Array.isArray(platforms)) {
    throw new Error(`${file}: 缺少有效的 platforms 对象`);
  }
  for (const [key, entry] of Object.entries(platforms)) {
    if (!entry || typeof entry !== "object") {
      throw new Error(`${file}: platforms.${key} 不是对象`);
    }
    for (const field of ["url", "signature"]) {
      if (typeof entry[field] !== "string" || entry[field] === "") {
        throw new Error(
          `${file}: platforms.${key} 缺少可用的 "${field}"。\n` +
            "  Tauri 更新器要求 platforms 里每一段都是 { url, signature }，缺了会让整份清单反序列化失败，\n" +
            "  客户端会直接报 “missing field `signature`”（且与版本号无关）。\n" +
            "  即使是 Tauri 用不到的段（如 android），也必须给 signature —— 可放该文件的 sha256 作为占位。",
        );
      }
    }
    if (!/^https?:\/\//.test(entry.url) || !URL.canParse(entry.url)) {
      throw new Error(`${file}: platforms.${key}.url 不是 http(s) 地址：${entry.url}`);
    }
  }
}

export function assertAndroidDownloadURL(url) {
  if (!/^https:\/\/\S+$/i.test(url) || !URL.canParse(url)) {
    throw new Error("Android 下载地址必须是绝对 HTTPS 地址，请检查 MILEVIA_DOWNLOAD_BASE。");
  }
}

export function assertDownloadBase(base) {
  if (!/^https?:\/\/\S+$/.test(base) || !URL.canParse(base) || /[?#]/.test(base)) {
    throw new Error("MILEVIA_DOWNLOAD_BASE 必须是 HTTP(S) 目录地址，不能包含查询串或片段。");
  }
}

/** 写清单：统一两空格缩进 + 末尾换行，避免每次发布都产生无意义的 diff。 */
export function writeManifest(file, manifest, temporary = `${file}.${randomUUID()}.tmp`) {
  assertTauriCompatible(manifest, file);
  if (manifest.platforms.android) assertAndroidDownloadURL(manifest.platforms.android.url);
  try {
    writeFileSync(temporary, formatManifest(manifest), "utf8");
    renameSync(temporary, file);
  } finally {
    rmSync(temporary, { force: true });
  }
}

function formatManifest(manifest) {
  return JSON.stringify(manifest, null, 2) + "\n";
}

/** 取 url 末段作为文件名（去掉 query/fragment）。 */
function fileNameOf(url) {
  if (typeof url !== "string") return "";
  const clean = url.split("?")[0].split("#")[0];
  return clean.substring(clean.lastIndexOf("/") + 1);
}

function diskFileNameOf(url) {
  const name = fileNameOf(url);
  try {
    return decodeURIComponent(name);
  } catch {
    return name;
  }
}

function manifestDownloads(manifest) {
  return Object.values(manifest.platforms).map(({ url }) => url);
}

function platformRelease(manifest, key) {
  if (key === "android") return manifest.platforms.android;
  const { version, notes, pub_date, platforms } = manifest;
  return { version, notes, pub_date, entries: [key, ...windowsInstallerTargets].map((target) => platforms[target]) };
}

/**
 * 某平台对应的 Release 标签：android 跟自己的版本号走，其余跟顶层版本号走。
 * 手机端与桌面端版本号从 0.1.6 起各自递增，所以必须按平台分别取。
 */
function releaseTagFor(manifest, key) {
  const version = key === "android" ? manifest.platforms?.android?.version : manifest.version;
  return typeof version === "string" && version ? `v${version.replace(/^v+/, "")}` : null;
}

/**
 * 从 git remote 推出 GitHub Release 与 Pages 地址。
 * 支持 https://github.com/o/r.git 与 git@github.com:o/r.git 两种写法；推断不出来返回 null。
 */
function githubSource(repoRoot) {
  let remote = "";
  try {
    remote = execFileSync("git", ["remote", "get-url", "origin"], { cwd: repoRoot, encoding: "utf8" }).trim();
  } catch {
    return null;
  }
  const match = remote.match(/github\.com[/:]([^/]+)\/([^/]+?)(?:\.git)?$/);
  if (!match) return null;
  const [, owner, repo] = match;
  const pagesHost = `${owner.toLowerCase()}.github.io`;
  const pagesPath = repo.toLowerCase() === pagesHost ? "" : `/${repo}`;
  return {
    repo: `${owner}/${repo}`,
    assets: `https://github.com/${owner}/${repo}/releases/download`,
    pages: `https://${pagesHost}${pagesPath}/latest.json`,
  };
}

/**
 * 生成本地自建源预览，保留 Android 下载地址的 HTTPS 要求。
 */
export function toSelfHostedManifest(manifest, base) {
  const platforms = {};
  for (const [key, entry] of Object.entries(manifest.platforms ?? {})) {
    const fileName = fileNameOf(entry?.url);
    const canRebase = fileName && (key !== "android" || base.startsWith("https://"));
    platforms[key] = canRebase ? { ...entry, url: `${base}/${fileName}` } : { ...entry };
  }
  return { ...manifest, platforms };
}

async function fetchInstaller(url, { probe = false } = {}) {
  const response = await fetch(url, {
    cache: "no-store",
    headers: probe ? { Range: "bytes=0-0" } : undefined,
    // 探针只取 1 字节；完整下载要算 SHA-256。40MB 安装包在本机实测约 400KB/s，
    // 90s 的上限会被正常发布打穿（下载超时后失败清理会把已上传的包撤回）。
    signal: AbortSignal.timeout(probe ? 15_000 : 600_000),
  });
  if (response.status === 404) {
    await response.body?.cancel();
    return null;
  }
  const type = response.headers.get("content-type") ?? "";
  if ((response.status === 200 || (probe && response.status === 206)) && response.body &&
      !/^(?:text\/|application\/(?:json|xml|xhtml\+xml))/i.test(type)) return response.body;

  await response.body?.cancel();
  throw new Error(`无法确认安装包可下载：${url}（HTTP ${response.status}，${type || "无 Content-Type"}）`);
}

async function isDownloadAvailable(url) {
  const body = await fetchInstaller(url, { probe: true });
  if (!body) return false;
  const reader = body.getReader();
  try {
    const chunk = await reader.read();
    if (chunk.value?.length) return true;
  } finally {
    await reader.cancel();
  }
  throw new Error(`无法确认安装包可下载：${url}（包内容为空）`);
}

async function downloadSha256(url) {
  const body = await fetchInstaller(url);
  if (!body) return null;
  const hash = createHash("sha256");
  let size = 0;
  for await (const chunk of body) {
    size += chunk.byteLength;
    hash.update(chunk);
  }
  if (!size) throw new Error(`无法确认安装包可下载：${url}（包内容为空）`);
  return hash.digest("hex");
}

async function stageGitHubCLIMirror(release, snapshot) {
  const { version, mirror, windowsAmd64: { size, sha256: expected } } = release;
  if (!/^\d+\.\d+\.\d+$/.test(version) || !/^[0-9a-f]{64}$/.test(expected) ||
      !Number.isSafeInteger(size) || size <= 0 || size > 32 * 1024 * 1024) {
    throw new Error("GitHub CLI 发布配置无效");
  }
  const name = `gh_${version}_windows_amd64.zip`;
  const url = `${mirror}/${name}`;
  // A failed probe only rules out reuse. The staged upload still gets a
  // mandatory readback before the desktop manifest is published.
  const existingDigest = await downloadSha256(url).catch(() => null);
  if (existingDigest === expected) return null;

  const body = await fetchInstaller(`https://github.com/cli/cli/releases/download/v${version}/${name}`);
  if (!body) throw new Error("GitHub CLI 官方发布包不存在");
  const chunks = [];
  let received = 0;
  for await (const chunk of body) {
    received += chunk.byteLength;
    if (received > size) throw new Error("GitHub CLI 官方发布包大小不符");
    chunks.push(chunk);
  }
  const content = Buffer.concat(chunks, received);
  if (received !== size || sha256(content) !== expected) throw new Error("GitHub CLI 官方发布包校验失败");
  const file = join(snapshot, name);
  writeFileSync(file, content, { flag: "wx" });
  return { name, url, file, digest: expected };
}

function installerDigest(entry) {
  const value = typeof entry.sha256 === "string" ? entry.sha256.trim() : "";
  return /^[0-9a-f]{64}$/i.test(value) ? value.toLowerCase() : null;
}

async function downloadIssue(entry) {
  const { url } = entry;
  const expected = installerDigest(entry);
  if (expected) {
    const actual = await downloadSha256(url);
    if (actual && actual !== expected) return `安装包内容与清单 SHA-256 不一致：${url}`;
    if (actual) return null;
  } else if (await isDownloadAvailable(url)) {
    return null;
  }
  return `安装包下载返回 HTTP 404：${url}`;
}

function githubEntry(manifest, key, base) {
  const entry = manifest?.platforms?.[key];
  const tag = manifest && releaseTagFor(manifest, key);
  const file = fileNameOf(entry?.url);
  if (!tag || !file) return null;
  return { ...entry, url: `${base}/${tag}/${file}` };
}

function newerPlatform(candidate, current, key) {
  if (!current?.platforms?.[key]) return true;
  if (key === "android") {
    return Number(candidate.platforms.android.versionCode) > Number(current.platforms.android.versionCode);
  }
  const order = compareDesktopVersionNumbers(candidate.version, current.version);
  if (order !== 0) return order > 0;
  const prerelease = (version) => version.split("+", 1)[0].includes("-");
  return !prerelease(candidate.version) && prerelease(current.version);
}

/** 比较桌面版本的数字部分。命令行只发布正式版本，同一数字版本可覆盖预发行版。 */
export function compareDesktopVersionNumbers(candidate, current) {
  const [next, previous] = [candidate, current].map((version) =>
    version.replace(/^v+/, "").split(/[+-]/, 1)[0].split(".").map(BigInt));
  const index = next.findIndex((part, i) => part !== previous[i]);
  if (index === -1) return 0;
  return next[index] > previous[index] ? 1 : -1;
}

function readDraftContent(path) {
  try {
    return readFileSync(path, "utf8");
  } catch (error) {
    if (error.code === "ENOENT") return null;
    throw error;
  }
}

function recoverDraftLock(path, lockPath) {
  try {
    const entries = readdirSync(lockPath);
    if (entries.length) {
      if (entries.length !== 1 || !/^owner-[0-9a-f-]{36}$/.test(entries[0])) return false;
      const ownerPath = join(lockPath, entries[0]);
      const owner = JSON.parse(readFileSync(ownerPath, "utf8"));
      if (!Number.isSafeInteger(owner?.pid) || owner.pid <= 0 ||
          owner.host !== hostname() || owner.platform !== process.platform) return false;
      try {
        process.kill(owner.pid, 0);
        return false;
      } catch (error) {
        if (error.code !== "ESRCH") return false;
      }
      // 按唯一所有者文件回收。若其他进程已接管，新的所有者文件会阻止 rmdir。
      rmSync(ownerPath);
      const nonce = entries[0].slice("owner-".length);
      rmSync(`${path}.${nonce}.tmp`, { force: true });
    }
    rmdirSync(lockPath);
    return true;
  } catch (error) {
    if (error.code === "ENOENT") return true;
    if (["EEXIST", "ENOTEMPTY", "EPERM"].includes(error.code) || error instanceof SyntaxError) return false;
    throw error;
  }
}

/** 只在草稿未变时替换它。带所有者的目录以原子重命名取得锁。 */
async function replaceDraft(path, lockPath, baseline, manifest) {
  const candidate = mkdtempSync(`${lockPath}-`);
  const nonce = randomUUID();
  const ownerPath = join(candidate, `owner-${nonce}`);
  let acquired = false;
  try {
    writeFileSync(ownerPath, JSON.stringify({ pid: process.pid, host: hostname(), platform: process.platform }));
    for (let retry = 0; !acquired; retry++) {
      try {
        renameSync(candidate, lockPath);
        acquired = true;
      } catch (error) {
        if (!["EEXIST", "ENOTEMPTY", "EPERM"].includes(error.code)) throw error;
        if (retry === 50) throw new Error(`等待备用清单写锁超时：${lockPath}`);
        if (!recoverDraftLock(path, lockPath)) await delay(20);
      }
    }
    if (readDraftContent(path) !== baseline) return false;
    writeManifest(path, manifest, `${path}.${nonce}.tmp`);
    return true;
  } finally {
    if (acquired) renameSync(lockPath, candidate);
    rmSync(ownerPath, { force: true });
    rmdirSync(candidate);
  }
}

async function buildFallbackManifest({ manifest, pages, draft, source, key, ownEntry }) {
  if (pages && key === windowsPlatform && hasWindowsDownload(pages) &&
      compareDesktopVersionNumbers(manifest.version, pages.version) < 0) {
    throw new Error(`本次版本 ${manifest.version} 低于 Pages 桌面版本 ${pages.version}`);
  }
  if (pages?.platforms.android && key === "android" &&
      Number(manifest.platforms.android.versionCode) < Number(pages.platforms.android.versionCode)) {
    throw new Error(`本次 versionCode 低于 Pages Android 版本 ${pages.platforms.android.versionCode}`);
  }
  const fallback = { ...(pages ?? manifest), platforms: { [key]: ownEntry } };
  if (key === windowsPlatform) {
    const { version, notes, pub_date } = manifest;
    Object.assign(fallback, { version, notes, pub_date });
  }
  let windowsMetadata;
  for (const other of new Set([...Object.keys(pages?.platforms ?? {}), ...Object.keys(manifest.platforms)])) {
    if (other === key || (key === windowsPlatform && windowsInstallerTargets.includes(other))) continue;
    const keepWindowsVersion = key === "android" && (other === windowsPlatform || windowsInstallerTargets.includes(other));
    const published = pages?.platforms[other];
    const current = githubEntry(manifest, other, source.assets);
    // 保留同一工作区上次已上传到主源和 GitHub、尚未同步到 Pages 的版本。
    const pending = current && isDeepStrictEqual(draft?.platforms?.[other], current) && newerPlatform(manifest, pages, other);
    const candidates = [{ entry: published, metadata: pages }, { entry: current, metadata: manifest }];
    if (pending) candidates.reverse();
    for (const { entry, metadata } of candidates) {
      if (!entry) continue;
      if (keepWindowsVersion && windowsMetadata && metadata.version !== windowsMetadata.version) continue;
      if (metadata === manifest) {
        // 从主源换成 GitHub URL 时必须确认资产仍然匹配主源的签名或校验值。
        const githubDigest = await downloadSha256(entry.url);
        if (!githubDigest) continue;
        const primary = manifest.platforms[other];
        const primaryDigest = installerDigest(primary) ?? await downloadSha256(primary.url);
        if (githubDigest !== primaryDigest) {
          console.warn(`〔警告〕GitHub 安装包内容与主源不一致，跳过 ${entry.url}。`);
          continue;
        }
      } else {
        const issue = await downloadIssue(entry);
        if (issue) {
          console.warn(`〔警告〕${issue}`);
          continue;
        }
      }
      fallback.platforms[other] = entry;
      if (keepWindowsVersion && !windowsMetadata) {
        windowsMetadata = metadata;
        const { version, notes, pub_date } = metadata;
        Object.assign(fallback, { version, notes, pub_date });
      }
      break;
    }
  }
  if (!hasWindowsDownload(fallback)) {
    throw new Error("没有可下载的 Windows 备用安装包，桌面更新器要求保留 Windows 下载条目");
  }
  return fallback;
}

/** 本次资产可公开下载后，以线上 Pages 为基线生成备用清单。 */
async function publishFallbackManifest({ repoRoot, downloadBase, manifest, key, title, notes, file, fileDigest }) {
  const source = githubSource(repoRoot);
  if (!source) return;
  const path = join(repoRoot, "latest.json");
  const lockPath = join(repoRoot, "release", ".pages-latest-lock");
  try {
    const ownEntry = githubEntry(manifest, key, source.assets);
    if (!await publishGithubRelease({
      repoRoot, repo: source.repo, tag: releaseTagFor(manifest, key), title, notes, file, fileDigest, url: ownEntry.url,
    })) return;

    for (let attempt = 0; attempt < 3; attempt++) {
      const baseline = readDraftContent(path);
      let draft;
      if (baseline !== null) {
        try {
          draft = JSON.parse(baseline);
        } catch (error) {
          console.warn(`〔警告〕忽略损坏的本地备用清单：${error.message}`);
        }
      }
      const [latest, pages] = await Promise.all([
        readRemoteManifest(downloadBase),
        fetchManifest(source.pages, { allowMissing: true }),
      ]);
      if (!isDeepStrictEqual(platformRelease(latest.manifest, key), platformRelease(manifest, key))) {
        throw new Error("本平台主源清单已更新，请基于当前发布同步备用清单");
      }
      let fallback;
      try {
        fallback = await buildFallbackManifest({ manifest: latest.manifest, pages: pages?.manifest, draft, source, key, ownEntry });
      } catch (error) {
        if (readDraftContent(path) !== baseline) continue;
        throw error;
      }
      if (await replaceDraft(path, lockPath, baseline, fallback)) {
        console.log(`已生成 Pages 备用清单：${path}`);
        try {
          await pruneGithubReleaseAssets({
            repoRoot,
            repo: source.repo,
            downloadBase,
            source,
            fallback,
          });
        } catch (error) {
          console.warn(`〔警告〕GitHub 历史安装包清理失败，发布不受影响：${error.message}`);
        }
        return;
      }
    }
    throw new Error("本地备用清单在合并期间持续被修改，请重试");
  } catch (error) {
    console.warn(`〔警告〕备用清单更新失败，保留现有清单：${error.message}`);
  }
}

/**
 * 上传 GitHub Release 资产并确认可公开下载。已上传的同名资产只在内容一致时复用。
 *
 * 失败只警告不中断，此时沿用现有备用清单。gh 未安装或未登录同样按失败处理。
 */
async function publishGithubRelease({ repoRoot, repo, tag, title, notes, file, fileDigest, url }) {
  const gh = (args, stdio) => execFileSync("gh", [...args, "--repo", repo], { cwd: repoRoot, stdio });
  try {
    execFileSync("gh", ["auth", "status"], { cwd: repoRoot, stdio: "ignore" });
  } catch {
    console.warn("〔警告〕gh 未安装或未登录，跳过 GitHub Release；保留现有备用清单。");
    return false;
  }
  if (fileSha256(file) !== fileDigest) throw new Error("本地安装包已变化，请重试发布");
  try {
    gh(["release", "view", tag], "ignore");
  } catch {
    try {
      gh(["release", "create", tag, "--title", title, "--notes", notes], "inherit");
    } catch (creationError) {
      // 两端可以共用标签，另一发布可能刚在 view 与 create 之间创建了 Release。
      try {
        gh(["release", "view", tag], "ignore");
      } catch {
        throw creationError;
      }
    }
  }
  let uploadError;
  try {
    gh(["release", "upload", tag, file], "inherit");
  } catch (error) {
    uploadError = error;
  }
  const githubDigest = await downloadSha256(url);
  if (!githubDigest) throw uploadError ?? new Error(`GitHub 资产暂不可公开下载：${url}`);
  if (githubDigest !== fileDigest) {
    throw new Error(`GitHub Release ${tag} 的下载内容与本地安装包不一致：${url}`);
  }
  console.log(`${uploadError ? "复用" : "已上传到"} GitHub Release ${tag}：${basename(file)}`);
  return true;
}

async function pruneGithubReleaseAssets({ repoRoot, repo, downloadBase, source, fallback }) {
  const [latest, pages] = await Promise.all([
    readRemoteManifest(downloadBase),
    fetchManifest(source.pages, { allowMissing: true }),
  ]);
  const workspace = readManifest([join(repoRoot, "latest.json")])?.manifest;
  const protectedUrls = [latest.manifest, pages?.manifest, fallback, workspace]
    .filter(Boolean)
    .flatMap(manifestDownloads);
  const response = execFileSync(
    "gh",
    ["api", "--paginate", "--slurp", `repos/${repo}/releases?per_page=100`],
    { cwd: repoRoot, encoding: "utf8" },
  );
  const releasePages = JSON.parse(response);
  if (!Array.isArray(releasePages)) throw new Error("GitHub Releases 列表响应格式无效");
  const releases = releasePages.flat();
  const candidates = planGithubReleaseAssetPrune(releases, {
    repo,
    protectedUrls,
    keepVersions: GITHUB_RELEASE_VERSIONS_TO_KEEP,
    minimumAgeMs: GITHUB_RELEASE_MINIMUM_AGE_MS,
  });
  let removed = 0;
  const failed = [];
  for (const candidate of candidates) {
    let deleted = false;
    for (let attempt = 0; attempt < 3 && !deleted; attempt++) {
      try {
        execFileSync(
          "gh",
          ["api", "--method", "DELETE", `repos/${repo}/releases/assets/${candidate.id}`],
          { cwd: repoRoot, stdio: "ignore" },
        );
        deleted = true;
      } catch (error) {
        if (attempt < 2) await delay(1000 * (attempt + 1));
        else failed.push(`${candidate.tagName}/${candidate.name}: ${error.message}`);
      }
    }
    if (deleted) removed++;
  }
  console.log(
    removed > 0
      ? `GitHub 历史安装包清理完成，删除 ${removed} 个过期资产。`
      : "GitHub 历史安装包检查完成，没有可清理的过期资产。",
  );
  for (const failure of failed) {
    console.warn(`〔警告〕GitHub 旧资产清理重试后仍失败：${failure}`);
  }
}

function sha256(content) {
  return createHash("sha256").update(content).digest("hex");
}

export function fileSha256(file) {
  return sha256(readFileSync(file));
}

function shellQuote(value) {
  return "'" + value.replaceAll("'", "'\\''") + "'";
}

function remoteDigest(path) {
  return `$(sha256sum ${path} | cut -d ' ' -f 1)`;
}

async function verifyDownloads(entries, verified) {
  await Promise.all(entries.map(async (entry) => {
    const identity = JSON.stringify([entry.url, installerDigest(entry)]);
    if (verified.has(identity)) return;
    const issue = await downloadIssue(entry);
    if (issue) throw new Error(issue);
    verified.add(identity);
  }));
}

/** 安装包就位并通过下载校验后，在锁内比对基线并原子替换主清单。 */
async function deployUpdate({ target, downloadBase, baseline, manifest, manifestPath, key, file, fileDigest, prune, mirrorAsset }) {
  const sep = target.lastIndexOf(":");
  if (sep <= 0 || sep === target.length - 1) {
    throw new Error(`MILEVIA_DEPLOY_TARGET 格式应为 user@host:/path，收到：${target}`);
  }
  const host = target.slice(0, sep);
  const dir = target.slice(sep + 1).replace(/\/+$/, "") || "/";
  const baselineDigest = baseline?.digest ?? null;
  const stage = `.milevia-release-${baselineDigest ?? "initial"}-${randomUUID()}`;
  const ssh = (...commands) => {
    const script = ["set -eu", `cd ${shellQuote(dir)}`, ...commands].join("\n");
    execFileSync("ssh", [host, script], { stdio: "inherit" });
  };
  const manifestConflict = 75;
  const withManifestLock = (digest, ...commands) => {
    const unchanged = digest === null
      ? "[ ! -e latest.json ] && [ ! -L latest.json ]"
      : `test "${remoteDigest("latest.json")}" = '${digest}'`;
    ssh(
      "exec 9>.milevia-release.lock",
      "flock 9",
      `{ ${unchanged}; } || { echo '主源清单已变化。' >&2; exit ${manifestConflict}; }`,
      ...commands,
    );
  };
  const fileName = basename(file);
  const finalFile = shellQuote(`./${fileName}`);
  const stagedFile = shellQuote(`${stage}/${fileName}`);
  const stagedManifest = shellQuote(`${stage}/latest.json`);
  const stagedMirror = mirrorAsset ? shellQuote(`${stage}/${mirrorAsset.name}`) : null;
  const mirrorFile = mirrorAsset ? shellQuote(`./${mirrorAsset.name}`) : null;
  const pendingFile = (digest, shellName) => `.milevia-release-${digest ?? "initial"}-*/${shellName}`;
  const nextDigest = sha256(formatManifest(manifest));
  const replacingPublishedFile = baseline && manifestDownloads(baseline.manifest).some((url) => diskFileNameOf(url) === fileName);
  const checkFile = (path) =>
    `test "${remoteDigest(path)}" = '${fileDigest}' || { echo '安装包校验值不一致，请重试发布。' >&2; exit 1; }`;
  const verified = new Set();
  let filePrepared = false;
  let manifestPublished = false;
  const checkEmptySource = `for existing in ./*.[eE][xX][eE] ./*.[mM][sS][iI] ./*.[aA][pP][kK]; do
  if [ ! -e "$existing" ] && [ ! -L "$existing" ]; then continue; fi
  if [ "$existing" = ${finalFile} ] && [ "${remoteDigest('"$existing"')}" = '${fileDigest}' ]; then continue; fi
  echo '主源缺少清单，但目录已有安装包，请先恢复已发布的清单。' >&2
  exit 1
done`;
  const checkInitialSource = baseline ? [] : [checkEmptySource];
  ssh(`mkdir -m 700 -- ${stage}`);
  try {
    console.log(`正在上传安装包与清单至 ${target} …`);
    const upload = mirrorAsset ? [file, manifestPath, mirrorAsset.file] : [file, manifestPath];
    execFileSync("scp", [...upload, `${host}:${dir}/${stage}/`], { stdio: "inherit" });
    withManifestLock(
      baselineDigest,
      ...checkInitialSource,
      `test "${remoteDigest(stagedManifest)}" = '${nextDigest}' || { echo '待发布清单已变化，请重试发布。' >&2; exit 1; }`,
      checkFile(stagedFile),
      ...(mirrorAsset ? [
        `test "${remoteDigest(stagedMirror)}" = '${mirrorAsset.digest}' || { echo 'GitHub CLI 镜像校验失败。' >&2; exit 1; }`,
        `chmod 644 -- ${stagedMirror}`,
        `mv -fT -- ${stagedMirror} ${mirrorFile}`,
      ] : []),
      `chmod 644 -- ${stagedFile} ${stagedManifest}`,
      replacingPublishedFile || !baseline
        ? `if [ -e ${finalFile} ]; then
  test "${remoteDigest(finalFile)}" = '${fileDigest}' || { echo '当前清单已引用同名的不同安装包，请使用新版本号。' >&2; exit 1; }
else
  mv -fT -- ${stagedFile} ${finalFile}
fi`
        : `mv -fT -- ${stagedFile} ${finalFile}`,
      // 记录此安装包仍在发布中，与读取到同一份主清单的发布共享这一保护。
      `touch -- ${stagedFile}`,
    );
    filePrepared = true;
    const ownEntry = manifest.platforms[key];
    const downloadUrl = ownEntry.url;
    const otherEntries = Object.values(manifest.platforms).filter((entry) => entry !== ownEntry);
    const [, publicDigest] = await Promise.all([verifyDownloads(otherEntries, verified), downloadSha256(downloadUrl)]);
    if (!publicDigest) throw new Error(`安装包下载返回 HTTP 404：${downloadUrl}`);
    if (publicDigest !== fileDigest) {
      throw new Error(`主源下载内容与上传安装包不一致：${downloadUrl}`);
    }
    if (mirrorAsset && await downloadSha256(mirrorAsset.url) !== mirrorAsset.digest) {
      throw new Error(`主源 GitHub CLI 镜像回读校验失败：${mirrorAsset.url}`);
    }
    verified.add(JSON.stringify([downloadUrl, installerDigest(ownEntry)]));
    withManifestLock(
      baselineDigest,
      ...checkInitialSource,
      checkFile(finalFile),
      `mv -fT -- ${stagedManifest} latest.json`,
    );
    manifestPublished = true;
  } finally {
    try {
      if (filePrepared && !manifestPublished && !replacingPublishedFile) {
        const latest = await readRemoteManifest(downloadBase, { allowMissing: !baseline });
        if (!latest || !manifestDownloads(latest.manifest).some((url) => diskFileNameOf(url) === fileName)) {
          const digest = latest?.digest ?? null;
          withManifestLock(
            digest,
            `for candidate in ${pendingFile(digest, shellQuote(fileName))}; do
  if [ "$candidate" != ${stagedFile} ] && [ -f "$candidate" ]; then exit 0; fi
done`,
            `if [ "${remoteDigest(finalFile)}" = '${fileDigest}' ]; then rm -f -- ${finalFile}; fi`,
          );
        }
      }
    } catch {
      console.warn(`〔警告〕请在回读主源后确认 ${fileName} 是否仍需要保留。`);
    }
    try {
      ssh(`rm -f -- ${stagedFile} ${stagedManifest}${stagedMirror ? ` ${stagedMirror}` : ""}`, `rmdir -- ${stage}`);
    } catch {
      console.warn(`〔警告〕暂存目录 ${host}:${dir}/${stage} 清理失败。`);
    }
  }

  for (let retry = 0; ; retry++) {
    const remote = await readRemoteManifest(downloadBase);
    if (!isDeepStrictEqual(platformRelease(remote.manifest, key), platformRelease(manifest, key))) {
      throw new Error(`主源清单 ${downloadBase}/latest.json 中的本平台发布与预期不一致，请检查缓存或并发发布。`);
    }
    const liveDownloads = manifestDownloads(remote.manifest);
    await verifyDownloads(Object.values(remote.manifest.platforms), verified);

    const keep = new Set([fileName, ...liveDownloads.map(diskFileNameOf)]);
    const keepCases = [...keep].map(shellQuote).join("|");
    try {
      // 只清理当前平台。清单引用和基于同一份清单的待发布包均受保护。
      withManifestLock(remote.digest, ...prune.map((glob) => `for old in ${glob}; do
  case "$old" in ${keepCases}) continue ;; esac
  for candidate in ${pendingFile(remote.digest, '"$old"')}; do
    if [ -f "$candidate" ]; then continue 2; fi
  done
  rm -f -- "$old"
done`));
    } catch (error) {
      if (error.status !== manifestConflict || retry === 2) throw error;
      continue;
    }
    console.log(`校验通过：${downloadBase}/latest.json 及清单中的安装包均可下载。`);
    return remote.manifest;
  }
}

/** 主源与 GitHub 共用本次发布的副本，本地预览和后续构建可独立更新。 */
export async function publishRelease({ repoRoot, downloadBase, target, baseline, manifest, key, file, fileDigest, prune, title, notes, githubCLI }) {
  const snapshot = mkdtempSync(join(repoRoot, "release", ".publish-"));
  const stagedFile = join(snapshot, basename(file));
  const manifestPath = join(snapshot, "latest.json");
  let mirrorAsset;
  try {
    copyFileSync(file, stagedFile);
    if (fileSha256(stagedFile) !== fileDigest) throw new Error("安装包在生成发布副本时发生变化，请重试发布。");
    writeManifest(manifestPath, manifest);
    if (githubCLI) mirrorAsset = await stageGitHubCLIMirror(githubCLI, snapshot);
    const published = await deployUpdate({
      target, downloadBase, baseline, manifest, manifestPath, key, file: stagedFile, fileDigest, prune, mirrorAsset,
    });
    await publishFallbackManifest({
      repoRoot, downloadBase, manifest: published, key, title, notes, file: stagedFile, fileDigest,
    });
    try {
      const removed = pruneLocalReleaseArtifacts({
        repoRoot,
        platform: key,
        protectedNames: manifestDownloads(published).map(diskFileNameOf),
      });
      if (removed.length > 0) {
        console.log(`本机历史安装包清理完成，删除 ${removed.length} 个过期文件。`);
      }
    } catch (error) {
      console.warn(`〔警告〕本机历史安装包清理失败，发布不受影响：${error.message}`);
    }
  } finally {
    try {
      rmSync(manifestPath, { force: true });
      rmSync(stagedFile, { force: true });
      if (mirrorAsset) rmSync(mirrorAsset.file, { force: true });
      rmdirSync(snapshot);
    } catch (error) {
      console.warn(`〔警告〕本地发布副本清理失败：${snapshot}（${error.message}）`);
    }
  }
}
