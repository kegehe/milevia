import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import { copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, statSync, utimesSync, writeFileSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { hostname, tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import { promisify } from "node:util";

const exec = promisify(execFile);
const desktop = "windows-x86_64";
const android = "android";
const exe = (version) => `Milevia_${version}_x64-setup.exe`;
const apk = (version) => `Milevia_${version}_android.apk`;
const date = "2026-11-11T06:00:00Z";
// 生产清单使用 HTTPS。仅在夹具请求本机服务器时将传输改回 HTTP。
function fixtureURL(url) {
  return String(url).replace("https://127.0.0.1:", "http://127.0.0.1:");
}
const fetch = (url, options) => globalThis.fetch(fixtureURL(url), options);

// 文件通过本机复制模拟 SCP，SSH 直接执行发布脚本生成的远端命令。
const transport = `
import assert from "node:assert/strict";
import childProcess from "node:child_process";
import fs from "node:fs";
import { copyFileSync, existsSync, mkdirSync, readFileSync, readdirSync, statSync, writeFileSync, rmSync } from "node:fs";
import { syncBuiltinESMExports } from "node:module";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const run = childProcess.execFileSync;
let failNextAssetDelete = Boolean(process.env.FIXTURE_GH_DELETE_FAIL_ONCE);
if (process.env.FIXTURE_INTERRUPT_DRAFT) {
  const rename = fs.renameSync;
  const draft = resolve(dirname(process.argv[1]), "..", "latest.json");
  fs.renameSync = (source, target) => {
    if (target === draft) process.kill(process.pid, "SIGKILL");
    return rename(source, target);
  };
}
childProcess.execFileSync = (command, args, options) => {
  if (command === "ssh") {
    assert.equal(args[0], "release-fixture");
    return run("sh", ["-c", args[1]], options);
  }
  if (command === "scp") {
    const target = args.at(-1);
    assert.ok(target.startsWith("release-fixture:" + process.env.FIXTURE_ROOT + "/"));
    const dir = target.slice("release-fixture:".length);
    if (process.env.FIXTURE_PREVIEW_RACE) {
      const script = join(dirname(process.argv[1]), "release-mobile.mjs");
      run(process.execPath, ["--import", fileURLToPath(import.meta.url), script, "9.0.0", "--no-build", "--allow-debug"], {
        encoding: "utf8",
      });
    }
    for (const file of args.slice(0, -1)) copyFileSync(file, join(dir, basename(file)));
    if (process.env.FIXTURE_CORRUPT_COPY) writeFileSync(join(dir, basename(args[0])), "truncated");
    if (process.env.FIXTURE_CONFLICT) {
      copyFileSync(process.env.FIXTURE_CONFLICT, join(process.env.FIXTURE_ROOT, "latest.json"));
    }
    return;
  }
  if (command === "git") return "https://github.com/fixture/milevia.git";
  if (command === "powershell.exe") {
    assert.ok(options.env.MILEVIA_VERIFY_INSTALLER.endsWith("-setup.exe"));
    return JSON.stringify({ ProductName: "Milevia", ProductVersion: process.argv[2] });
  }
  if (command === "aapt2") {
    assert.deepEqual(args.slice(0, 2), ["dump", "badging"]);
    const apk = JSON.parse(readFileSync(process.env.FIXTURE_APK_INFO, "utf8"));
    assert.equal(readFileSync(args[2], "utf8"), apk.bytes);
    return "package: name='" + apk.applicationId + "' versionCode='" + apk.versionCode + "' versionName='" + apk.versionName + "'";
  }
  if (command === "gh") {
    if (!process.env.FIXTURE_GITHUB) throw new Error("fixture GitHub is disabled");
    if (args[0] === "api") {
      const endpoint = args.at(-1);
      if (args.includes("--method") && args[args.indexOf("--method") + 1] === "DELETE") {
        if (failNextAssetDelete) {
          failNextAssetDelete = false;
          throw new Error("fixture transient GitHub delete failure");
        }
        const identity = endpoint.split("/").at(-1);
        const separator = identity.indexOf("__");
        const tag = identity.slice(0, separator);
        const name = identity.slice(separator + 2);
        rmSync(join(process.env.FIXTURE_ROOT, "github", tag, name), { force: true });
        return;
      }
      assert.ok(endpoint.endsWith("/releases?per_page=100"));
      const releaseRoot = join(process.env.FIXTURE_ROOT, "github");
      const releases = existsSync(releaseRoot)
        ? readdirSync(releaseRoot, { withFileTypes: true })
          .filter((entry) => entry.isDirectory())
          .map((entry) => {
            const directory = join(releaseRoot, entry.name);
            const files = readdirSync(directory, { withFileTypes: true }).filter((file) => file.isFile());
            return {
              tag_name: entry.name,
              published_at: statSync(directory).mtime.toISOString(),
              assets: files.map((file) => ({
                id: entry.name + "__" + file.name,
                name: file.name,
                created_at: statSync(join(directory, file.name)).mtime.toISOString(),
              })),
            };
          })
        : [];
      return JSON.stringify([releases]);
    }
    if (args[0] === "release") assert.deepEqual(args.slice(-2), ["--repo", "fixture/milevia"]);
    if (args[1] === "view" && process.env.FIXTURE_REPLACE_INSTALLER) {
      writeFileSync(process.env.FIXTURE_REPLACE_INSTALLER, "subsequent local build");
    }
    if (process.env.FIXTURE_GITHUB === "create-race") {
      const created = join(process.env.FIXTURE_ROOT, ".github-release-" + args[2]);
      if (args[1] === "view" && !existsSync(created)) throw new Error("release does not exist yet");
      if (args[1] === "create") {
        writeFileSync(created, "created by concurrent publisher");
        throw new Error("release already exists");
      }
    }
    if (args[1] === "upload") {
      assert.ok(!args.includes("--clobber"));
      const [tag, file] = args.slice(2, 4);
      const path = join(process.env.FIXTURE_ROOT, "github", tag, basename(file));
      if (existsSync(path)) throw new Error("GitHub would reject this duplicate");
      if (process.env.FIXTURE_GITHUB !== "private") {
        mkdirSync(dirname(path), { recursive: true });
        copyFileSync(file, path);
      }
    }
    return;
  }
  return run(command, args, options);
};
syncBuiltinESMExports();

const fixtureURL = ${fixtureURL.toString()};
const nativeFetch = globalThis.fetch;
const fetchOriginal = (url, options) => nativeFetch(fixtureURL(url), options);
globalThis.fetch = (url, options) => {
  const parsed = new URL(url);
  if (parsed.hostname === "github.com") {
    assert.ok(process.env.FIXTURE_GITHUB);
    return fetchOriginal(process.env.MILEVIA_DOWNLOAD_BASE + "/github/" + parsed.pathname.split("/").slice(-2).join("/"), options);
  }
  if (parsed.hostname === "fixture.github.io") {
    assert.equal(parsed.pathname, "/milevia/latest.json");
    return fetchOriginal(process.env.MILEVIA_DOWNLOAD_BASE + "/pages/latest.json", options);
  }
  assert.ok(parsed.href.startsWith(process.env.MILEVIA_DOWNLOAD_BASE + "/"));
  return fetchOriginal(url, options);
};
`;

async function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "milevia-release-test-"));
  const project = join(root, "project");
  const published = join(root, "published");
  const hidden = new Set();
  const changeOnDownload = new Map();
  const beforeResponse = new Map();
  const put = (dir, file, content) => {
    const path = join(dir, file);
    mkdirSync(dirname(path), { recursive: true });
    writeFileSync(path, typeof content === "string" ? content : JSON.stringify(content));
    return path;
  };
  const server = createServer(async (request, response) => {
    const path = new URL(request.url, "http://fixture").pathname;
    const file = decodeURIComponent(path.slice("/updates/".length));
    if (hidden.has(file)) return response.writeHead(200, { "content-type": "text/html" }).end("<html>SPA</html>");
    if (changeOnDownload.has(file)) {
      put(published, "latest.json", changeOnDownload.get(file));
      changeOnDownload.delete(file);
    }
    if (!/^(?:github\/v[\d.]+\/|pages\/)?[\w.-]+$/.test(file)) return response.writeHead(404).end();
    try {
      const content = await beforeResponse.get(file)?.() ?? readFileSync(join(published, file));
      if (request.headers.range === "bytes=0-0") {
        return response.writeHead(206, {
          "content-range": `bytes 0-0/${content.length}`,
          "content-type": "application/octet-stream",
        }).end(content.subarray(0, 1));
      }
      response.end(content);
    } catch (error) {
      if (error.code === "ENOENT") return response.writeHead(404).end();
      response.writeHead(500).end(String(error));
    }
  });
  await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
  t.after(() => {
    server.closeAllConnections();
    server.close();
    assert.equal(dirname(root), tmpdir());
    rmSync(root, { recursive: true, force: true });
  });
  const base = `https://127.0.0.1:${server.address().port}/updates`;
  const windowsAsset = (version) => ({
    signature: `exe-signature-${version}`,
    url: `${base}/%4D${exe(version).slice(1)}?published=1`,
  });
  const androidAsset = (version, versionCode) => ({
    version, versionCode, notes: "Android published", pub_date: date,
    signature: `apk-signature-${version}`, sha256: `apk-signature-${version}`, size: 12,
    url: `${base}/${apk(version)}?published=1`,
  });
  const online = {
    version: "1.2.0", notes: "Windows published", pub_date: date,
    platforms: { [desktop]: windowsAsset("1.2.0"), [android]: androidAsset("1.3.0", 7) },
  };
  const fallback = {
    version: "1.1.0", notes: "Older Windows on GitHub", pub_date: date,
    platforms: {
      [desktop]: { ...windowsAsset("1.1.0"), url: `https://github.com/fixture/milevia/releases/download/v1.1.0/${exe("1.1.0")}` },
    },
  };
  put(published, "latest.json", online);
  put(published, exe("1.2.0"), "published exe");
  put(published, apk("1.3.0"), "published apk");
  const fallbackPath = put(project, "latest.json", fallback);
  const preview = join(project, "release/updates/latest.json");
  for (const file of ["release.mjs", "release-mobile.mjs", "lib/update-manifest.mjs", "lib/release-artifacts.mjs", "lib/release-cleanup.mjs"]) {
    const dest = join(project, "scripts", file);
    mkdirSync(dirname(dest), { recursive: true });
    copyFileSync(new URL(file, import.meta.url), dest);
  }
  const tauri = "apps/desktop/src-tauri";
  put(project, `${tauri}/tauri.conf.json`, { productName: "Milevia", version: "1.2.0" });
  put(project, `${tauri}/Cargo.toml`, 'version = "1.2.0"\n');
  put(project, "apps/desktop/package.json", { version: "1.2.0" });
  put(project, "apps/control-server/internal/app/github-cli-release.json", { mirror: "https://keyanjia.info:8443/updates" });
  put(project, "apps/desktop/node_modules/@tauri-apps/cli/tauri.js",
    'require("node:fs").writeFileSync(process.argv[4] + ".sig", "fixture-signature");');
  const gradleFile = put(project, "apps/web/android/app/build.gradle",
    'applicationId "info.keyanjia.milevia"\nversionCode 7\nversionName "1.3.0"\n');
  const apkOutput = "apps/web/android/app/build/outputs/apk/debug";
  const apkInfo = put(root, "apk-info.json", {});
  const builtApk = (versionName, versionCode, options = {}) => {
    const bytes = options.bytes ?? "new apk fixture";
    put(project, `${apkOutput}/app-debug.apk`, bytes);
    put(root, "apk-info.json", {
      bytes, versionName, versionCode, applicationId: options.applicationId ?? "info.keyanjia.milevia",
    });
    put(project, `${apkOutput}/output-metadata.json`, {
      elements: [{ versionName, versionCode, ...options.metadata, outputFile: "app-debug.apk" }],
    });
  };
  const hook = put(root, "transport.mjs", transport);
  const env = {
    ...process.env,
    MILEVIA_DOWNLOAD_BASE: base,
    MILEVIA_DEPLOY_TARGET: `release-fixture:${published}/`,
    MILEVIA_PRIVKEY: put(root, "test.key", "fixture"),
    MILEVIA_PASSFILE: put(root, "test.pass", "fixture"),
    MILEVIA_ANDROID_KEYSTORE: "",
    ANDROID_HOME: "",
    ANDROID_SDK_ROOT: "",
    FIXTURE_ROOT: published,
    FIXTURE_GITHUB: "",
    FIXTURE_CONFLICT: "",
    FIXTURE_CORRUPT_COPY: "",
    FIXTURE_APK_INFO: apkInfo,
  };
  async function release(platform, version, options = [], extraEnv = {}) {
    if (platform === desktop) {
      put(project, `${tauri}/target/release/bundle/nsis/${exe(version)}`, extraEnv.FIXTURE_DESKTOP ?? "new exe fixture");
    }
    const script = platform === desktop ? "release.mjs" : "release-mobile.mjs";
    const flags = platform === desktop ? options : ["--allow-debug", ...options];
    return exec(process.execPath, ["--import", hook, join(project, "scripts", script), version, "--no-build", ...flags], {
      cwd: project, env: { ...env, ...extraEnv }, timeout: 45_000,
    });
  }
  const getManifest = async () => (await fetch(`${base}/latest.json`)).json();
  return { online, fallback, fallbackPath, preview, base, project, published, put, release, getManifest, builtApk, gradleFile, hidden, changeOnDownload, beforeResponse };
}

async function assertDownloads(manifest, files) {
  for (const [platform, expected] of Object.entries(files)) {
    const url = manifest.platforms[platform].url;
    const range = await fetch(url, { headers: { Range: "bytes=0-0" } });
    assert.equal(range.status, 206);
    await range.body.cancel();
    const response = await fetch(url);
    assert.equal(await response.text(), expected);
  }
}

const linuxOnly = { skip: process.platform !== "linux" && "需要 Linux 的 flock 和 coreutils" };

test("桌面发布只镜像通过校验的官方 GitHub CLI 分发包", linuxOnly, async (t) => {
  const { base, online, getManifest, project, published, put, release, beforeResponse } = await fixture(t);
  const version = "2.108.0";
  const archive = `gh_${version}_windows_amd64.zip`;
  const contents = "verified CLI archive";
  const windowsAmd64 = {
    size: Buffer.byteLength(contents),
    sha256: createHash("sha256").update(contents).digest("hex"),
  };
  put(project, "apps/control-server/internal/app/github-cli-release.json", { version, mirror: base, windowsAmd64 });
  put(published, `github/v${version}/${archive}`, "another CLI archive ");
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "1" }), { stderr: /官方发布包校验失败/ });
  assert.deepEqual(await getManifest(), online);
  assert.equal((await fetch(`${base}/${archive}`)).status, 404);

  const origin = put(published, `github/v${version}/${archive}`, contents);
  beforeResponse.set(archive, () => {
    if (!existsSync(join(published, archive))) throw new Error("mirror gateway returned an error before the asset existed");
  });
  await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  assert.equal(await (await fetch(`${base}/${archive}`)).text(), contents);
  assert.equal((await getManifest()).version, "2.0.0");
  rmSync(origin);
  await release(desktop, "2.0.1", ["--deploy"]);
  assert.equal(await (await fetch(`${base}/${archive}`)).text(), contents);
});

test("桌面用 HTTP 地址试打包时保留 Android 的 HTTPS 下载地址", linuxOnly, async (t) => {
  const { base, online, preview, project, put, release } = await fixture(t);
  put(project, "latest.json", online);
  const desktopBase = fixtureURL(base);
  await release(desktop, "2.0.0", [], { MILEVIA_DOWNLOAD_BASE: desktopBase });
  const manifest = JSON.parse(readFileSync(preview));
  assert.equal(manifest.platforms[desktop].url, `${desktopBase}/${exe("2.0.0")}`);
  assert.deepEqual(manifest.platforms[android], online.platforms[android]);
});

test("两次单平台发布以线上清单为基线，即使本地预览有另一平台未发布或较旧的版本", linuxOnly, async (t) => {
  const { online, fallback, fallbackPath, preview, base, release, getManifest, builtApk } = await fixture(t);
  builtApk("9.1.0", 8);
  await release(android, "9.1.0");
  assert.equal(JSON.parse(readFileSync(preview)).platforms[android].version, "9.1.0");
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);

  await release(desktop, "2.0.0", ["--deploy"]);
  const afterDesktop = await getManifest();
  assert.equal(afterDesktop.version, "2.0.0");
  assert.deepEqual(afterDesktop.platforms[android], online.platforms[android]);
  await assertDownloads(afterDesktop, { [desktop]: "new exe fixture", [android]: "published apk" });
  assert.equal((await fetch(`${base}/${exe("1.2.0")}`)).status, 404);

  await release(desktop, "1.0.0");
  assert.equal(JSON.parse(readFileSync(preview)).version, "1.0.0");
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
  builtApk("3.0.0", 9);
  await release(android, "3.0.0", ["--deploy"]);
  const afterAndroid = await getManifest();
  assert.equal(afterAndroid.platforms[android].version, "3.0.0");
  assert.equal(afterAndroid.platforms[android].versionCode, 9);
  assert.deepEqual({ ...afterAndroid, platforms: { ...afterAndroid.platforms, [android]: online.platforms[android] } }, afterDesktop);
  await assertDownloads(afterAndroid, { [desktop]: "new exe fixture", [android]: "new apk fixture" });
  assert.equal((await fetch(`${base}/${apk("1.3.0")}`)).status, 404);
});

test("主源清单错误或上传期间被修改时，发布中止且线上安装包保持完整", linuxOnly, async (t) => {
  const { base, getManifest, online, published, put, release, changeOnDownload } = await fixture(t);
  put(published, "latest.json", "<html>SPA fallback</html>");
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /不是合法 JSON/ });
  assert.equal(await (await fetch(`${base}/latest.json`)).text(), "<html>SPA fallback</html>");
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);

  put(published, "latest.json", online);
  const changed = { ...online, notes: "另一个发布已更新" };
  const change = put(dirname(published), "concurrent.json", changed);
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"], { FIXTURE_CONFLICT: change }), {
    stderr: /主源清单已变化/,
  });
  assert.deepEqual(await getManifest(), changed);
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);

  put(published, "latest.json", online);
  changeOnDownload.set(exe("2.0.0"), changed);
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /主源清单已变化/ });
  assert.deepEqual(await getManifest(), changed);
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);
  await assertDownloads(changed, { [desktop]: "published exe", [android]: "published apk" });
});

test("备用源按实际资产保留桌面版本，同一个标签的 APK 不证明 EXE 已发布", linuxOnly, async (t) => {
  const { fallback, fallbackPath, online, published, put, release, builtApk } = await fixture(t);
  const pages = {
    ...fallback, version: "1.1.5", notes: "Online Pages",
    platforms: {
      [desktop]: {
        signature: "online-pages-signature",
        url: `https://github.com/fixture/milevia/releases/download/v1.1.5/${exe("1.1.5")}`,
      },
    },
  };
  put(published, "pages/latest.json", pages);
  put(published, `github/v1.1.0/${exe("1.1.0")}`, "older GitHub exe");
  put(published, `github/v1.1.5/${exe("1.1.5")}`, "online GitHub exe");
  builtApk(online.version, 8);
  await release(android, online.version, ["--deploy"], { FIXTURE_GITHUB: "1" });
  const manifest = JSON.parse(readFileSync(fallbackPath));
  assert.equal(manifest.version, pages.version);
  assert.equal(manifest.notes, pages.notes);
  assert.deepEqual(manifest.platforms[desktop], pages.platforms[desktop]);
  assert.equal(manifest.platforms[android].url, `https://github.com/fixture/milevia/releases/download/v1.2.0/${apk("1.2.0")}`);

  // GitHub 已上传的资产可用于重试，同版本发布无需覆盖它。
  await release(android, online.version, ["--deploy"], { FIXTURE_GITHUB: "1" });
  assert.equal(JSON.parse(readFileSync(fallbackPath)).platforms[android].url, manifest.platforms[android].url);
});

test("安装包校验失败时保留原清单，同名安装包只允许复用相同内容", linuxOnly, async (t) => {
  const { online, base, getManifest, project, release, hidden } = await fixture(t);
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"], { FIXTURE_CORRUPT_COPY: "1" }), {
    stderr: /安装包校验值不一致/,
  });
  assert.ok(!readdirSync(join(project, "release")).some((name) => name.startsWith(".publish-")));
  hidden.add(exe("2.0.0"));
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /无法确认安装包可下载/ });
  hidden.delete(exe("2.0.0"));
  assert.deepEqual(await getManifest(), online);
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);

  await assert.rejects(release(desktop, online.version, ["--deploy"]), { stderr: /同名的不同安装包/ });
  assert.deepEqual(await getManifest(), online);
  await assertDownloads(online, { [desktop]: "published exe", [android]: "published apk" });
  await release(desktop, online.version, ["--deploy"], { FIXTURE_DESKTOP: "published exe" });
  await assertDownloads(await getManifest(), { [desktop]: "published exe", [android]: "published apk" });
});

test("Android 复用 APK 时校验实际构建版本，并以线上 versionCode 为下限", linuxOnly, async (t) => {
  const { online, published, put, release, getManifest, builtApk } = await fixture(t);
  const newerOnline = { ...online, platforms: { ...online.platforms, [android]: { ...online.platforms[android], versionCode: 30 } } };
  put(published, "latest.json", newerOnline);
  builtApk("1.4.0", 8);
  await assert.rejects(release(android, "1.4.0", ["--deploy"]), { stderr: /versionCode 31/ });
  assert.deepEqual(await getManifest(), newerOnline);
  builtApk("1.4.0", 31);
  await release(android, "1.4.0", ["--deploy"]);
  assert.equal((await getManifest()).platforms[android].versionCode, 31);
});

test("GitHub 资产无法公开下载时保留 Pages 清单草稿", linuxOnly, async (t) => {
  const { fallback, fallbackPath, release, getManifest, beforeResponse } = await fixture(t);
  const result = await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "private" });
  assert.match(result.stderr, /GitHub 资产暂不可公开下载/);
  assert.equal((await getManifest()).version, "2.0.0");
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);

  beforeResponse.set(`github/v2.0.0/${exe("2.0.0")}`, () => Buffer.from("wrong public GitHub bytes"));
  const wrongAsset = await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  assert.match(wrongAsset.stderr, /下载内容与本地安装包不一致/);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
});

test("Pages 尚未同步时，下一次单端发布保留上一端已上传的备用更新", linuxOnly, async (t) => {
  const { fallback, fallbackPath, published, put, release, builtApk } = await fixture(t);
  put(published, "pages/latest.json", { ...fallback, version: `v${fallback.version}` });
  put(published, `github/v1.1.0/${exe("1.1.0")}`, "older GitHub exe");
  const github = { FIXTURE_GITHUB: "1" };
  await release(desktop, "2.0.0", ["--deploy"], github);
  const desktopDraft = JSON.parse(readFileSync(fallbackPath));
  assert.equal(desktopDraft.version, "2.0.0");

  builtApk("1.4.0", 8);
  await release(android, "1.4.0", ["--deploy"], github);
  const androidDraft = JSON.parse(readFileSync(fallbackPath));
  assert.equal(androidDraft.version, desktopDraft.version);
  assert.equal(androidDraft.pub_date, desktopDraft.pub_date);
  assert.deepEqual(androidDraft.platforms[desktop], desktopDraft.platforms[desktop]);
  assert.equal(androidDraft.platforms[android].version, "1.4.0");
});

test("桌面首次发布可以初始化空更新源，清单缺失时保留已有安装包", linuxOnly, async (t) => {
  const { base, getManifest, published, put, release, hidden } = await fixture(t);
  rmSync(join(published, "latest.json"));
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /请先恢复已发布的清单/ });
  assert.equal((await fetch(`${base}/latest.json`)).status, 404);
  assert.equal(await (await fetch(`${base}/${apk("1.3.0")}`)).text(), "published apk");
  rmSync(join(published, exe("1.2.0")));
  rmSync(join(published, apk("1.3.0")));

  hidden.add(exe("2.0.0"));
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /无法确认安装包可下载/ });
  hidden.delete(exe("2.0.0"));
  assert.equal((await fetch(`${base}/latest.json`)).status, 404);
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);

  await release(desktop, "2.0.0", ["--deploy"]);
  const after = await getManifest();
  assert.deepEqual(Object.keys(after.platforms), [desktop]);
  await assertDownloads(after, { [desktop]: "new exe fixture" });

  // 模拟首次上传中断，已落盘且内容一致的安装包可供同版本重试。
  rmSync(join(published, "latest.json"));
  await release(desktop, "2.0.0", ["--deploy"]);
  await assertDownloads(await getManifest(), { [desktop]: "new exe fixture" });
});

test("Android 发布会拒绝桌面客户端无法解析的清单", linuxOnly, async (t) => {
  const { online, getManifest, published, put, release, builtApk } = await fixture(t);
  builtApk("1.4.0", 8);
  for (const [field, value] of [["version", "1.02.0"], ["notes", 12], ["pub_date", "2026-02-30T06:00:00Z"]]) {
    const malformed = { ...online, [field]: value };
    put(published, "latest.json", malformed);
    await assert.rejects(release(android, "1.4.0", ["--deploy"]), { stderr: new RegExp(`${field} .*`) });
    assert.deepEqual(await getManifest(), malformed);
  }
  put(published, "latest.json", { ...online, platforms: { [android]: online.platforms[android] } });
  await assert.rejects(release(android, "1.4.0", ["--deploy"]), { stderr: /主源清单缺少 Windows 下载条目/ });

  const compatibleDate = "2017-01-01 00:59:60+01:00";
  put(published, "latest.json", { ...online, version: "v1.2.0+build.1", pub_date: compatibleDate });
  await release(android, "1.4.0", ["--deploy"]);
  assert.equal((await getManifest()).pub_date, compatibleDate);
});

test("Windows 发布会替换 Tauri 优先匹配的旧安装器条目", linuxOnly, async (t) => {
  const { online, fallback, fallbackPath, getManifest, published, put, release } = await fixture(t);
  const nsis = `${desktop}-nsis`;
  put(published, "latest.json", { ...online, platforms: { ...online.platforms, [nsis]: online.platforms[desktop] } });
  put(published, "pages/latest.json", { ...fallback, platforms: { ...fallback.platforms, [nsis]: fallback.platforms[desktop] } });
  put(published, `github/v1.1.0/${exe("1.1.0")}`, "older GitHub exe");
  await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  const manifest = await getManifest();
  assert.equal(manifest.platforms[nsis], undefined);
  assert.deepEqual(manifest.platforms[android], online.platforms[android]);
  assert.equal(JSON.parse(readFileSync(fallbackPath)).platforms[nsis], undefined);
});

test("Android 发布保留已上线的 Windows 安装器专用条目及对应版本", linuxOnly, async (t) => {
  const { online, fallback, fallbackPath, published, put, release, builtApk } = await fixture(t);
  const nsis = `${desktop}-nsis`;
  const pages = { ...fallback, platforms: { [nsis]: fallback.platforms[desktop] } };
  put(published, "pages/latest.json", pages);
  put(published, `github/v1.1.0/${exe("1.1.0")}`, "older GitHub exe");
  put(published, `github/v${online.version}/${exe(online.version)}`, "newer GitHub exe");
  builtApk("1.4.0", 8);
  await release(android, "1.4.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  const after = JSON.parse(readFileSync(fallbackPath));
  assert.equal(after.version, pages.version);
  assert.deepEqual(after.platforms[nsis], pages.platforms[nsis]);
  assert.equal(after.platforms[desktop], undefined);
});

test("Windows 资产不可用时，Android 发布不生成桌面客户端无法使用的 Pages 清单", linuxOnly, async (t) => {
  const { fallback, fallbackPath, getManifest, published, put, release, builtApk } = await fixture(t);
  put(published, "pages/latest.json", fallback);
  builtApk("1.4.0", 8);
  const result = await release(android, "1.4.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  assert.match(result.stderr, /桌面更新器要求保留 Windows 下载条目/);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
  assert.equal((await getManifest()).platforms[android].version, "1.4.0");
});

test("另一端在回读期间发布时，保留两个版本并按最新清单清理", linuxOnly, async (t) => {
  const { base, getManifest, published, release, builtApk, beforeResponse } = await fixture(t);
  builtApk("1.4.0", 8);
  beforeResponse.set("latest.json", async () => {
    const content = readFileSync(join(published, "latest.json"));
    if (JSON.parse(content).version !== "2.0.0") return;
    beforeResponse.delete("latest.json");
    await release(android, "1.4.0", ["--deploy"]);
    // 第一次回读模拟返回刚被替换的缓存，远端锁会要求重新核对。
    return content;
  });
  await release(desktop, "2.0.0", ["--deploy"]);
  const after = await getManifest();
  assert.equal(after.version, "2.0.0");
  assert.equal(after.platforms[android].version, "1.4.0");
  await assertDownloads(after, { [desktop]: "new exe fixture", [android]: "new apk fixture" });
  assert.equal((await fetch(`${base}/${exe("1.2.0")}`)).status, 404);
  assert.equal((await fetch(`${base}/${apk("1.3.0")}`)).status, 404);
});

test("清理旧安装包时保留下一次发布已就位的同平台安装包", linuxOnly, async (t) => {
  const { base, getManifest, published, release, beforeResponse } = await fixture(t);
  const candidateReady = Promise.withResolvers();
  const finishCandidate = Promise.withResolvers();
  let nextRelease;
  beforeResponse.set(exe("3.0.0"), async () => {
    beforeResponse.delete(exe("3.0.0"));
    candidateReady.resolve();
    await finishCandidate.promise;
  });
  beforeResponse.set("latest.json", async () => {
    if (JSON.parse(readFileSync(join(published, "latest.json"))).version !== "2.0.0") return;
    beforeResponse.delete("latest.json");
    nextRelease = release(desktop, "3.0.0", ["--deploy"], { FIXTURE_DESKTOP: "subsequent exe" });
    nextRelease.catch(candidateReady.reject);
    await candidateReady.promise;
  });
  try {
    await release(desktop, "2.0.0", ["--deploy"]);
    assert.equal((await getManifest()).version, "2.0.0");
    assert.equal(await (await fetch(`${base}/${exe("3.0.0")}`)).text(), "subsequent exe");
  } finally {
    finishCandidate.resolve();
    await nextRelease;
  }
  const after = await getManifest();
  assert.equal(after.version, "3.0.0");
  await assertDownloads(after, { [desktop]: "subsequent exe", [android]: "published apk" });
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);
});

test("主源下载地址返回同名旧内容时保留原清单和安装包", linuxOnly, async (t) => {
  const { base, beforeResponse, getManifest, online, release } = await fixture(t);
  beforeResponse.set(exe("2.0.0"), () => Buffer.from("stale CDN content"));
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /主源下载内容与上传安装包不一致/ });
  beforeResponse.delete(exe("2.0.0"));
  assert.deepEqual(await getManifest(), online);
  await assertDownloads(online, { [desktop]: "published exe", [android]: "published apk" });
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);
});

test("备用清单只复用与主源内容一致的同名 GitHub 资产", linuxOnly, async (t) => {
  const { fallback, fallbackPath, getManifest, online, published, put, release } = await fixture(t);
  const androidVersion = online.platforms[android].version;
  const androidGitHubFile = `github/v${androidVersion}/${apk(androidVersion)}`;
  const sha256 = createHash("sha256").update("published apk").digest("hex");
  online.platforms[android].sha256 = sha256;
  online.platforms[android].signature = sha256;
  put(published, "latest.json", online);
  put(published, "pages/latest.json", fallback);
  put(published, androidGitHubFile, "same name, different bytes");
  const flags = { FIXTURE_GITHUB: "1" };
  const result = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(result.stderr, /GitHub 安装包内容与主源不一致/);
  assert.equal(JSON.parse(readFileSync(fallbackPath)).platforms[android], undefined);
  assert.deepEqual((await getManifest()).platforms[android], online.platforms[android]);

  put(published, androidGitHubFile, "published apk");
  await release(desktop, "2.0.0", ["--deploy"], flags);
  const after = JSON.parse(readFileSync(fallbackPath));
  assert.deepEqual(after.platforms[android], {
    ...online.platforms[android],
    url: `https://github.com/fixture/milevia/releases/download/v${androidVersion}/${apk(androidVersion)}`,
  });
});

test("旧 Windows 清单没有 SHA-256 时比较两个下载地址的实际内容", linuxOnly, async (t) => {
  const { fallback, fallbackPath, online, published, put, release, builtApk } = await fixture(t);
  const tag = `v${online.version}`;
  const windowsGitHubFile = `github/${tag}/${exe(online.version)}`;
  put(published, "latest.json", { ...online, version: tag });
  put(published, windowsGitHubFile, "different Windows bytes");
  builtApk("1.4.0", 8);
  const flags = { FIXTURE_GITHUB: "1" };
  const result = await release(android, "1.4.0", ["--deploy"], flags);
  assert.match(result.stderr, /GitHub 安装包内容与主源不一致/);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);

  put(published, windowsGitHubFile, "published exe");
  await release(android, "1.4.0", ["--deploy"], flags);
  const after = JSON.parse(readFileSync(fallbackPath));
  assert.equal(after.version, tag);
  assert.deepEqual(after.platforms[desktop], {
    ...online.platforms[desktop],
    url: `https://github.com/fixture/milevia/releases/download/${tag}/%4D${exe(online.version).slice(1)}`,
  });
});

test("旧工作区提交较低桌面版本时保留线上新版及两端下载", linuxOnly, async (t) => {
  const { online, base, getManifest, published, put, release } = await fixture(t);
  const newest = { ...online, version: "v10.0.0-rc.1+build.2" };
  put(published, "latest.json", newest);
  await assert.rejects(release(desktop, "9.0.0", ["--deploy"]), { stderr: /低于线上桌面版本/ });
  assert.deepEqual(await getManifest(), newest);
  await assertDownloads(newest, { [desktop]: "published exe", [android]: "published apk" });
  assert.equal((await fetch(`${base}/${exe("9.0.0")}`)).status, 404);
});

test("Android 不使用失配的 APK，即使旁边的 Gradle 元数据正确", linuxOnly, async (t) => {
  const { online, getManifest, gradleFile, release, builtApk } = await fixture(t);
  const initialGradle = readFileSync(gradleFile, "utf8");
  builtApk("1.3.0", 7, { bytes: "older apk fixture", metadata: { versionName: "1.4.0", versionCode: 8 } });
  await assert.rejects(release(android, "1.4.0", ["--deploy"]), { stderr: /APK 内的版本信息/ });
  assert.equal(readFileSync(gradleFile, "utf8"), initialGradle);
  assert.deepEqual(await getManifest(), online);

  builtApk("1.4.0", 8, { applicationId: "other.app" });
  await assert.rejects(release(android, "1.4.0", ["--deploy"]), { stderr: /APK 内的版本信息/ });
  assert.equal(readFileSync(gradleFile, "utf8"), initialGradle);

  builtApk("1.4.0", 10, { metadata: { versionCode: 8 } });
  await release(android, "1.4.0", ["--deploy"]);
  assert.equal((await getManifest()).platforms[android].versionCode, 10);
  assert.match(readFileSync(gradleFile, "utf8"), /versionCode 10/);
});

test("主源发布较早的版本时保留 Pages 已上线的更高版本", linuxOnly, async (t) => {
  const { fallback, fallbackPath, online, getManifest, published, put, release, builtApk } = await fixture(t);
  const pages = {
    ...fallback,
    version: "v3.0.0",
    platforms: {
      ...fallback.platforms,
      [android]: { ...online.platforms[android], version: "4.0.0", versionCode: 30 },
    },
  };
  put(published, "pages/latest.json", pages);
  const flags = { FIXTURE_GITHUB: "1" };
  const windows = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(windows.stderr, /低于 Pages 桌面版本/);
  builtApk("1.4.0", 8);
  const mobile = await release(android, "1.4.0", ["--deploy"], flags);
  assert.match(mobile.stderr, /低于 Pages Android 版本/);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
  const primary = await getManifest();
  assert.equal(primary.version, "2.0.0");
  assert.equal(primary.platforms[android].versionCode, 8);
});

test("并发生成 Pages 清单时保留另一端刚写入的待提交条目", linuxOnly, async (t) => {
  const { fallback, fallbackPath, online, published, put, release, builtApk, beforeResponse } = await fixture(t);
  const assets = "https://github.com/fixture/milevia/releases/download";
  const previousAndroid = "1.2.1";
  put(published, "pages/latest.json", {
    ...fallback,
    platforms: {
      ...fallback.platforms,
      [android]: {
        ...online.platforms[android],
        version: previousAndroid,
        versionCode: 6,
        url: `${assets}/v${previousAndroid}/${apk(previousAndroid)}`,
      },
    },
  });
  const previousAsset = `github/v${previousAndroid}/${apk(previousAndroid)}`;
  put(published, previousAsset, "previous GitHub APK");
  put(published, `github/v1.1.0/${exe("1.1.0")}`, "previous GitHub EXE");
  builtApk("1.4.0", 8);
  const flags = { FIXTURE_GITHUB: "1" };
  let androidResult;
  beforeResponse.set(previousAsset, async () => {
    beforeResponse.delete(previousAsset);
    androidResult = await release(android, "1.4.0", ["--deploy"], flags);
  });

  const desktopResult = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(androidResult?.stdout ?? "", /已生成 Pages 备用清单/);
  assert.match(desktopResult.stdout, /已生成 Pages 备用清单/);
  const draft = JSON.parse(readFileSync(fallbackPath));
  assert.equal(draft.version, "2.0.0");
  assert.equal(draft.platforms[desktop].url, `${assets}/v2.0.0/${exe("2.0.0")}`);
  assert.equal(draft.platforms[android].version, "1.4.0");
  assert.equal(draft.platforms[android].url, `${assets}/v1.4.0/${apk("1.4.0")}`);
});

test("较新的同平台发布已经完成时，旧发布不会写回备用清单", linuxOnly, async (t) => {
  const { fallbackPath, getManifest, release, beforeResponse } = await fixture(t);
  const flags = { FIXTURE_GITHUB: "1" };
  const earlierAsset = `github/v2.0.0/${exe("2.0.0")}`;
  beforeResponse.set(earlierAsset, async () => {
    beforeResponse.delete(earlierAsset);
    await release(desktop, "3.0.0", ["--deploy"], flags);
  });
  const earlier = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(earlier.stderr, /本平台主源清单已更新/);
  assert.equal((await getManifest()).version, "3.0.0");
  const draft = JSON.parse(readFileSync(fallbackPath));
  assert.equal(draft.version, "3.0.0");
  assert.match(draft.platforms[desktop].url, /\/v3\.0\.0\//);
});

test("另一端刚创建同标签的 GitHub Release 时继续上传本端安装包", linuxOnly, async (t) => {
  const { fallbackPath, release } = await fixture(t);
  const result = await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "create-race" });
  assert.match(result.stdout, /已生成 Pages 备用清单/);
  assert.equal(JSON.parse(readFileSync(fallbackPath)).version, "2.0.0");
});

test("SCP 上传期间另一端试打包时使用本次发布自己的清单", linuxOnly, async (t) => {
  const { online, preview, getManifest, release, builtApk } = await fixture(t);
  builtApk("9.0.0", 8);
  await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_PREVIEW_RACE: "1" });
  assert.equal(JSON.parse(readFileSync(preview)).platforms[android].version, "9.0.0");
  const after = await getManifest();
  assert.equal(after.version, "2.0.0");
  assert.deepEqual(after.platforms[android], online.platforms[android]);
  await assertDownloads(after, { [desktop]: "new exe fixture", [android]: "published apk" });
});

test("GitHub 清理只删超出保留期且未被线上 Pages 引用的资产", linuxOnly, async (t) => {
  const { published, release, put } = await fixture(t);
  const referencedVersion = "1.0.1";
  put(published, "pages/latest.json", {
    version: referencedVersion,
    notes: "Pages 仍引用的旧 Windows 包",
    pub_date: date,
    platforms: {
      [desktop]: {
        signature: "old Windows signature",
        url: `https://github.com/fixture/milevia/releases/download/v${referencedVersion}/${exe(referencedVersion)}`,
      },
    },
  });
  const oldTime = Date.now() - 30 * 86400_000;
  let referencedAsset;
  let expiredAsset;
  for (let index = 0; index < 8; index++) {
    const version = `1.0.${index}`;
    const path = put(published, `github/v${version}/${exe(version)}`, `old release ${version}`);
    utimesSync(path, new Date(oldTime + index * 1000), new Date(oldTime + index * 1000));
    const releaseDir = join(published, `github/v${version}`);
    utimesSync(releaseDir, new Date(oldTime + index * 1000), new Date(oldTime + index * 1000));
    if (version === referencedVersion) referencedAsset = path;
    if (index === 0) expiredAsset = path;
  }

  const result = await release(desktop, "2.0.0", ["--deploy"], {
    FIXTURE_GITHUB: "1",
    FIXTURE_GH_DELETE_FAIL_ONCE: "1",
  });

  assert.match(result.stdout, /GitHub 历史安装包清理完成/);
  assert.equal(existsSync(referencedAsset), true);
  assert.equal(existsSync(expiredAsset), false);
  assert.equal(existsSync(join(published, "github/v2.0.0", exe("2.0.0"))), true);
});

test("GitHub 上传使用主源已经校验的安装包，即使原构建产物被替换", linuxOnly, async (t) => {
  const { fallbackPath, project, published, getManifest, release } = await fixture(t);
  const asset = exe("2.0.0");
  const installer = join(project, "apps/desktop/src-tauri/target/release/bundle/nsis", asset);
  const result = await release(desktop, "2.0.0", ["--deploy"], {
    FIXTURE_GITHUB: "1", FIXTURE_REPLACE_INSTALLER: installer,
  });
  assert.match(result.stdout, /已生成 Pages 备用清单/);
  assert.equal(readFileSync(installer, "utf8"), "subsequent local build");
  assert.equal(readFileSync(join(published, "github/v2.0.0", asset), "utf8"), "new exe fixture");
  assert.equal(JSON.parse(readFileSync(fallbackPath)).version, "2.0.0");
  assert.ok(!readdirSync(join(project, "release")).some((name) => name.startsWith(".publish-")));
  await assertDownloads(await getManifest(), { [desktop]: "new exe fixture", [android]: "published apk" });
});

test("写草稿时强制中断后，同版本重试能重新生成 Pages 草稿", linuxOnly, async (t) => {
  const { fallback, fallbackPath, getManifest, project, release } = await fixture(t);
  const flags = { FIXTURE_GITHUB: "1" };
  await assert.rejects(release(desktop, "2.0.0", ["--deploy"], { ...flags, FIXTURE_INTERRUPT_DRAFT: "1" }), {
    signal: "SIGKILL",
  });
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
  assert.equal((await getManifest()).version, "2.0.0");

  const retry = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(retry.stdout, /已生成 Pages 备用清单/);
  assert.equal(JSON.parse(readFileSync(fallbackPath)).version, "2.0.0");
  assert.ok(!readdirSync(join(project, "release")).some((name) => name.startsWith(".pages-latest-lock")));
  assert.ok(!readdirSync(project).some((name) => /^latest\.json\..+\.tmp$/.test(name)));
});

test("Pages 写锁仍有活跃所有者时保留现有草稿", linuxOnly, async (t) => {
  const { fallback, fallbackPath, getManifest, project, put, release } = await fixture(t);
  const owner = { pid: process.pid, host: hostname(), platform: process.platform };
  const ownerPath = put(project, "release/.pages-latest-lock/owner-11111111-1111-1111-1111-111111111111", owner);
  const result = await release(desktop, "2.0.0", ["--deploy"], { FIXTURE_GITHUB: "1" });
  assert.match(result.stderr, /等待备用清单写锁超时/);
  assert.deepEqual(JSON.parse(readFileSync(ownerPath)), owner);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)), fallback);
  assert.equal((await getManifest()).version, "2.0.0");
});

test("桌面发布时保留的主源 APK 也必须匹配其清单校验值", linuxOnly, async (t) => {
  const { online, base, published, put, getManifest, release } = await fixture(t);
  const retainedApk = online.platforms[android];
  retainedApk.sha256 = createHash("sha256").update("published apk").digest("hex");
  retainedApk.signature = retainedApk.sha256;
  put(published, "latest.json", online);
  put(published, apk(retainedApk.version), "wrong APK served successfully");

  await assert.rejects(release(desktop, "2.0.0", ["--deploy"]), { stderr: /安装包内容与清单 SHA-256 不一致/ });
  assert.deepEqual(await getManifest(), online);
  assert.equal((await fetch(`${base}/${exe("2.0.0")}`)).status, 404);
  assert.equal(await (await fetch(online.platforms[desktop].url)).text(), "published exe");

  put(published, apk(retainedApk.version), "published apk");
  await release(desktop, "2.0.0", ["--deploy"]);
  const after = await getManifest();
  assert.deepEqual(after.platforms[android], retainedApk);
  await assertDownloads(after, { [desktop]: "new exe fixture", [android]: "published apk" });
});

test("备用清单优先保留已发布且校验通过的 APK，内容失配时使用匹配的资产", linuxOnly, async (t) => {
  const { online, fallback, fallbackPath, published, put, release } = await fixture(t);
  const entry = online.platforms[android];
  entry.sha256 = createHash("sha256").update("published apk").digest("hex");
  entry.signature = entry.sha256;
  put(published, "latest.json", online);
  const assets = "https://github.com/fixture/milevia/releases/download";
  const oldVersion = "1.2.1";
  const olderDigest = createHash("sha256").update("older GitHub APK").digest("hex");
  const older = {
    ...entry, version: oldVersion, versionCode: 6, sha256: olderDigest, signature: olderDigest,
    url: `${assets}/v${oldVersion}/${apk(oldVersion)}`,
  };
  const oldAsset = `github/v${oldVersion}/${apk(oldVersion)}`;
  put(published, "pages/latest.json", { ...fallback, platforms: { ...fallback.platforms, [android]: older } });
  put(published, oldAsset, "older GitHub APK");
  put(published, `github/v${entry.version}/${apk(entry.version)}`, "published apk");
  const flags = { FIXTURE_GITHUB: "1" };
  await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)).platforms[android], older);

  put(published, oldAsset, "wrong APK served successfully");
  const result = await release(desktop, "2.0.0", ["--deploy"], flags);
  assert.match(result.stderr, /安装包内容与清单 SHA-256 不一致/);
  assert.deepEqual(JSON.parse(readFileSync(fallbackPath)).platforms[android], {
    ...entry, url: `${assets}/v${entry.version}/${apk(entry.version)}`,
  });
});
