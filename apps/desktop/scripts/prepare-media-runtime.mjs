import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { closeSync, createReadStream, existsSync, mkdirSync, mkdtempSync, openSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join, resolve } from "node:path";

const release = "https://github.com/FFmpeg-Builds/FFmpeg-Builds/releases/download/autobuild-2026-12-29-12-42";
const archiveName = "ffmpeg-n9.1-69-g8cae55430e-win64-lgpl-9.1.zip";
const archiveDigest = "6d65e737cd787348bf4870809f5d23c45216ce3a6f48c4096533d6311b2bac44";
const installDir = resolve(import.meta.dirname, "../binaries/media-runtime");
const versionFile = join(installDir, "FFmpeg-build.txt");

export async function prepareMediaRuntime() {
  if (existsSync(join(installDir, "ffmpeg.exe")) && existsSync(versionFile) && readFileSync(versionFile, "utf8").includes(archiveDigest)) return;
  const temporary = mkdtempSync(join(tmpdir(), "milevia-media-runtime-"));
  try {
    const archive = join(temporary, archiveName);
    execFileSync("curl.exe", ["--fail", "--silent", "--show-error", "--location", "--retry", "2", "--connect-timeout", "15", "--max-time", "600", "--output", archive, `${release}/${archiveName}`], { stdio: "inherit" });
    const hash = createHash("sha256");
    for await (const chunk of createReadStream(archive)) hash.update(chunk);
    if (hash.digest("hex") !== archiveDigest) throw new Error("FFmpeg runtime archive checksum does not match the pinned build");

    const names = execFileSync("tar.exe", ["-tf", archive], { encoding: "utf8" }).split(/\r?\n/);
    const binary = names.find(name => name.endsWith("/bin/ffmpeg.exe"));
    const notices = names.filter(name => /\/(?:LICENSE|COPYING|README)(?:\.[^/]+)?$/i.test(name));
    if (!binary || !notices.some(name => /\/(?:LICENSE|COPYING)/i.test(name))) throw new Error("FFmpeg runtime archive is missing its binary or notices");
    mkdirSync(installDir, { recursive: true });
    for (const entry of [binary, ...notices]) {
      const output = openSync(join(installDir, basename(entry)), "w");
      try { execFileSync("tar.exe", ["-xOf", archive, entry], { stdio: ["ignore", output, "inherit"] }); }
      finally { closeSync(output); }
    }
    writeFileSync(versionFile, [
      `Source archive: ${release}/${archiveName}`,
      `Archive SHA-256: ${archiveDigest}`,
      "FFmpeg corresponding revision: https://github.com/FFmpeg/FFmpeg/tree/8cae55430e",
      "Upstream builds and dependency sources: https://github.com/FFmpeg-Builds/FFmpeg-Builds/releases/tag/autobuild-2026-12-29-12-42",
      "Build scripts: https://github.com/FFmpeg-Builds/FFmpeg-Builds",
      "",
    ].join("\n"));
  } finally {
    rmSync(temporary, { recursive: true, force: true });
  }
}

if (process.argv.includes("--prepare")) await prepareMediaRuntime();
