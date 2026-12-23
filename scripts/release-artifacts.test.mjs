import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { androidStoreFile, readJavaProperties, verifyDesktopInstaller, verifyReleaseApk } from "./lib/release-artifacts.mjs";
import { assertAndroidDownloadURL, assertDownloadBase } from "./lib/update-manifest.mjs";

test("Android 发布预检按 Java 属性语法读取签名配置", (t) => {
  const root = mkdtempSync(join(tmpdir(), "milevia-java-properties-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const file = join(root, "fixture.properties");
  writeFileSync(file, [
    "  # comment\\",
    "storeFile ./fixture.jks",
    "keyAlias=release\\",
    "  fixture",
    "storePassword = fixture\\u0020 ",
    "key\\u0050assword : café",
    "sdk.dir=C\\:\\\\Android\\\\sdk",
  ].join("\r\n"), "latin1");
  assert.deepEqual(Object.fromEntries(readJavaProperties(file)), {
    storeFile: "./fixture.jks",
    keyAlias: "releasefixture",
    storePassword: "fixture  ",
    keyPassword: "café",
    "sdk.dir": "C:\\Android\\sdk",
  });
});

test("Android 签名文件的相对路径与 Gradle app 目录一致", (t) => {
  const root = mkdtempSync(join(tmpdir(), "milevia-store-path-"));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const android = join(root, "android");
  const app = join(android, "app");
  mkdirSync(app, { recursive: true });
  writeFileSync(join(root, "sample"), "fixture");
  assert.throws(() => androidStoreFile(android, "sample"), /文件不存在/);
  writeFileSync(join(app, "sample"), "fixture");
  assert.equal(androidStoreFile(android, "sample"), join(app, "sample"));
  assert.equal(androidStoreFile(android, join(root, "sample")), join(root, "sample"));
});

test("Android 下载地址只接受绝对 HTTPS", () => {
  assert.doesNotThrow(() => assertAndroidDownloadURL("https://example.org/updates"));
  for (const url of ["http://example.org/updates", "/updates", "https://", "https://example.org/a b"]) {
    assert.throws(() => assertAndroidDownloadURL(url), /HTTPS/);
  }
});

test("发布目录不能把安装包文件名拼进查询串或片段", () => {
  assert.doesNotThrow(() => assertDownloadBase("https://example.org/updates"));
  assert.doesNotThrow(() => assertDownloadBase("http://127.0.0.1:8080/updates"));
  assert.doesNotThrow(() => assertAndroidDownloadURL("https://example.org/updates/app.apk?version=1"));
  for (const suffix of ["?key=value", "#downloads", "?", "#"]) {
    assert.throws(() => assertDownloadBase("https://example.org/updates" + suffix), /目录地址/);
  }
});

test("APK 复用时需要唯一的正式发布证书", () => {
  const config = { storeFile: "fixture", storePassword: "fixture-password", keyAlias: "main" };
  const signer = (name) => `Signer #1 certificate SHA-256 digest: ${createHash("sha256").update(name).digest("hex")}\n`;
  const verify = (output, name = "release") => verifyReleaseApk("test.apk", config, "apksigner.jar", (cmd, args, options) => {
    if (cmd === "java") {
      assert.deepEqual(args, ["-jar", "apksigner.jar", "verify", "--print-certs", "test.apk"]);
      return output;
    }
    assert.equal(cmd, "keytool");
    assert.ok(!args.includes(config.storePassword));
    assert.equal(options.env.MILEVIA_VERIFY_PASSWORD, config.storePassword);
    return Buffer.from(name);
  });
  verify(signer("release"));
  assert.throws(() => verify(signer("debug")), /签名与正式发布证书不符/);
  assert.throws(() => verify(signer("release"), "other"), /签名与正式发布证书不符/);
  assert.throws(() => verify(""), /签名与正式发布证书不符/);
  assert.throws(() => verify(signer("release") + signer("other")), /签名与正式发布证书不符/);
});

test("Windows 复用安装包时检查内置产品和版本", () => {
  const verify = (ProductVersion, ProductName = "Milevia") => verifyDesktopInstaller("Milevia_1.2.3_x64-setup.exe", "Milevia", "1.2.3",
    () => JSON.stringify({ ProductName, ProductVersion }));
  verify("1.2.3");
  verify("1.2.3.0");
  assert.throws(() => verify("1.2.2"), /产品或版本/);
  assert.throws(() => verify("1.2.3", "other"), /产品或版本/);
  assert.throws(() => verifyDesktopInstaller("file", "Milevia", "1.2.3", () => ""), /无法读取/);
});
