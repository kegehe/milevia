import assert from "node:assert/strict";
import { existsSync, mkdirSync, mkdtempSync, rmSync, utimesSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { test } from "node:test";
import {
  planGithubReleaseAssetPrune,
  pruneLocalReleaseArtifacts,
} from "./lib/release-cleanup.mjs";

function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), "milevia-release-cleanup-test-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

function addFile(root, relativePath, modifiedAt) {
  const path = join(root, relativePath);
  mkdirSync(dirname(path), { recursive: true });
  writeFileSync(path, "fixture");
  if (modifiedAt !== undefined) {
    const date = new Date(modifiedAt);
    utimesSync(path, date, date);
  }
  return path;
}

test("本机清理只删旧安装包，保留最近两版、清单引用和构建缓存", (t) => {
  const root = fixture(t);
  const bundle = "apps/desktop/src-tauri/target/release/bundle/nsis";
  const cache = addFile(root, "apps/desktop/src-tauri/target/release/deps/cache.rlib");
  const protectedInstaller = addFile(root, "release/Milevia_0.9.0_x64-setup.exe", Date.now() - 60 * 86400_000);
  const oldInstaller = addFile(root, "release/Milevia_0.1.0_x64-setup.exe", Date.now() - 30 * 86400_000);
  addFile(root, "release/Milevia_0.1.0_x64-setup.exe.sig", Date.now() - 30 * 86400_000);
  const oldMsi = addFile(root, "apps/desktop/src-tauri/target/release/bundle/msi/Milevia_0.1.0_x64_en-US.msi", Date.now() - 30 * 86400_000);
  const priorInstaller = addFile(root, `release/updates/Milevia_0.1.1_x64-setup.exe`, Date.now() - 20 * 86400_000);
  addFile(root, `${bundle}/Milevia_0.1.2_x64-setup.exe`, Date.now() - 10 * 86400_000);

  const removed = pruneLocalReleaseArtifacts({
    repoRoot: root,
    platform: "windows-x86_64",
    protectedNames: ["Milevia_0.9.0_x64-setup.exe"],
  });

  assert.ok(removed.includes(oldInstaller));
  assert.ok(removed.includes(oldMsi));
  assert.ok(!removed.includes(priorInstaller));
  assert.ok(!removed.includes(protectedInstaller));
  assert.ok(!removed.includes(cache));
  assert.equal(existsSync(oldInstaller), false);
  assert.equal(existsSync(`${oldInstaller}.sig`), false);
  assert.equal(existsSync(protectedInstaller), true);
  assert.deepEqual(pruneLocalReleaseArtifacts({
    repoRoot: root,
    platform: "windows-x86_64",
    protectedNames: ["Milevia_0.9.0_x64-setup.exe"],
  }), []);
});

test("本机 Android 清理按 APK 版本独立执行", (t) => {
  const root = fixture(t);
  const oldApk = addFile(root, "release/Milevia_0.1.0_android.apk", Date.now() - 30 * 86400_000);
  const recentApk = addFile(root, "release/Milevia_0.1.1_android.apk", Date.now() - 20 * 86400_000);
  const currentApk = addFile(root, "release/updates/Milevia_0.1.2_android.apk", Date.now() - 10 * 86400_000);
  const desktopInstaller = addFile(root, "release/Milevia_0.1.0_x64-setup.exe", Date.now() - 30 * 86400_000);

  const removed = pruneLocalReleaseArtifacts({ repoRoot: root, platform: "android" });

  assert.deepEqual(removed, [oldApk]);
  assert.equal(existsSync(recentApk), true);
  assert.equal(existsSync(currentApk), true);
  assert.equal(existsSync(desktopInstaller), true);
});

test("GitHub 清理分别保留每个平台最近五版和线上清单引用", () => {
  const now = Date.now();
  const releases = Array.from({ length: 8 }, (_, index) => {
    const version = `0.1.${index + 1}`;
    const createdAt = new Date(now - (30 - index) * 86400_000).toISOString();
    return {
      tag_name: `v${version}`,
      published_at: createdAt,
      assets: [
        { id: index * 2 + 1, name: `Milevia_${version}_x64-setup.exe`, created_at: createdAt },
        { id: index * 2 + 2, name: `Milevia_${version}_android.apk`, created_at: createdAt },
      ],
    };
  });
  releases[2].assets[0].created_at = new Date(now - 2 * 86400_000).toISOString();
  releases.push({
    tag_name: "v9.0.0-draft",
    isDraft: true,
    published_at: new Date(now - 90 * 86400_000).toISOString(),
    assets: [{ id: 99, name: "Milevia_9.0.0_x64-setup.exe", created_at: new Date(now - 90 * 86400_000).toISOString() }],
  });
  const protectedUrls = [
    "https://github.com/kegehe/milevia/releases/download/v0.1.1/Milevia_0.1.1_android.apk",
    "https://github.com/kegehe/milevia/releases/download/v0.1.2/Milevia_0.1.2_x64-setup.exe",
  ];

  const candidates = planGithubReleaseAssetPrune(releases, {
    repo: "kegehe/milevia",
    protectedUrls,
    now,
  });
  const identities = candidates.map(({ tagName, name }) => `${tagName}/${name}`);

  assert.ok(!identities.includes("v0.1.1/Milevia_0.1.1_android.apk"));
  assert.ok(identities.includes("v0.1.1/Milevia_0.1.1_x64-setup.exe"));
  assert.ok(!identities.includes("v0.1.2/Milevia_0.1.2_x64-setup.exe"));
  assert.ok(!identities.includes("v0.1.3/Milevia_0.1.3_x64-setup.exe"));
  assert.ok(identities.includes("v0.1.3/Milevia_0.1.3_android.apk"));
  assert.ok(!identities.includes("v9.0.0-draft/Milevia_9.0.0_x64-setup.exe"));
  assert.ok(!identities.some((identity) => identity.startsWith("v0.1.4/")));
  assert.ok(!identities.some((identity) => identity.startsWith("v0.1.8/")));
});
