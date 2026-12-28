import { existsSync, readdirSync, rmSync, statSync } from "node:fs";
import { join } from "node:path";

export const LOCAL_RELEASE_VERSIONS_TO_KEEP = 2;
export const GITHUB_RELEASE_VERSIONS_TO_KEEP = 5;
export const GITHUB_RELEASE_MINIMUM_AGE_MS = 7 * 24 * 60 * 60 * 1000;

export function releaseAssetVersion(name, platform) {
  if (typeof name !== "string") return null;
  const pattern = platform === "android"
    ? /^Milevia_(.+)_android\.apk$/i
    : /^Milevia_(.+)_x64(?:-setup\.exe|(?:_[A-Za-z0-9-]+)?\.msi)$/i;
  const match = name.match(pattern);
  if (!match) return null;
  const version = match[1];
  return /^v?(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*)(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$/.test(version)
    ? version
    : null;
}

function compareVersionStrings(left, right) {
  const numericVersion = /^v?(\d+)\.(\d+)\.(\d+)/;
  const leftParts = left.match(numericVersion)?.slice(1).map(BigInt);
  const rightParts = right.match(numericVersion)?.slice(1).map(BigInt);
  if (leftParts && rightParts) {
    for (let index = 0; index < leftParts.length; index++) {
      if (leftParts[index] !== rightParts[index]) {
        return leftParts[index] > rightParts[index] ? 1 : -1;
      }
    }
  }
  return left.localeCompare(right, undefined, { numeric: true });
}

function localArtifactDirectories(repoRoot, platform) {
  const releaseDir = join(repoRoot, "release");
  const directories = [releaseDir, join(releaseDir, "updates")];
  if (platform === "android") return directories;
  return [
    ...directories,
    join(repoRoot, "apps/desktop/src-tauri/target/release/bundle/nsis"),
    join(repoRoot, "apps/desktop/src-tauri/target/release/bundle/msi"),
  ];
}

/** Remove old versioned installers after a successful server publication. */
export function pruneLocalReleaseArtifacts({
  repoRoot,
  platform,
  protectedNames = [],
  keepVersions = LOCAL_RELEASE_VERSIONS_TO_KEEP,
}) {
  const artifacts = [];
  for (const directory of localArtifactDirectories(repoRoot, platform)) {
    if (!existsSync(directory)) continue;
    for (const entry of readdirSync(directory, { withFileTypes: true })) {
      if (!entry.isFile()) continue;
      const version = releaseAssetVersion(entry.name, platform);
      if (!version) continue;
      const path = join(directory, entry.name);
      artifacts.push({ path, name: entry.name, version, modifiedAt: statSync(path).mtimeMs });
    }
  }

  const newestByVersion = new Map();
  for (const artifact of artifacts) {
    newestByVersion.set(
      artifact.version,
      Math.max(newestByVersion.get(artifact.version) ?? 0, artifact.modifiedAt),
    );
  }
  const retainedVersions = new Set(
    [...newestByVersion]
      .sort(([leftVersion, leftTime], [rightVersion, rightTime]) =>
        rightTime - leftTime || compareVersionStrings(rightVersion, leftVersion))
      .slice(0, keepVersions)
      .map(([version]) => version),
  );
  for (const name of protectedNames) {
    const version = releaseAssetVersion(name, platform);
    if (version) retainedVersions.add(version);
  }

  const removed = [];
  for (const artifact of artifacts) {
    if (retainedVersions.has(artifact.version)) continue;
    rmSync(artifact.path);
    if (/\.exe$/i.test(artifact.path)) rmSync(`${artifact.path}.sig`, { force: true });
    removed.push(artifact.path);
  }
  return removed;
}

function githubAssetIdentity(url, repo) {
  try {
    const parsed = new URL(url);
    if (parsed.hostname.toLowerCase() !== "github.com") return null;
    const segments = parsed.pathname.split("/").filter(Boolean).map(decodeURIComponent);
    const [owner, repository] = repo.split("/");
    if (segments.length < 6 || segments[0].toLowerCase() !== owner.toLowerCase() ||
        segments[1].toLowerCase() !== repository.toLowerCase() ||
        segments[2] !== "releases" || segments[3] !== "download") return null;
    return `${segments[4]}/${segments.slice(5).join("/")}`;
  } catch {
    return null;
  }
}

function timestamp(value) {
  const parsed = Date.parse(value ?? "");
  return Number.isFinite(parsed) ? parsed : null;
}

function releasePlatformAssets(release, platform) {
  return (release.assets ?? [])
    .map((asset) => ({ asset, version: releaseAssetVersion(asset.name ?? "", platform) }))
    .filter(({ version }) => version !== null);
}

/** Plan asset-level GitHub cleanup while protecting live manifest references. */
export function planGithubReleaseAssetPrune(releases, {
  repo,
  protectedUrls = [],
  keepVersions = GITHUB_RELEASE_VERSIONS_TO_KEEP,
  minimumAgeMs = GITHUB_RELEASE_MINIMUM_AGE_MS,
  now = Date.now(),
} = {}) {
  const protectedAssets = new Set(
    protectedUrls.map((url) => githubAssetIdentity(url, repo)).filter(Boolean),
  );
  const platforms = ["windows", "android"];
  const entriesByPlatform = new Map(platforms.map((platform) => [platform, []]));

  for (const release of releases) {
    if (release.isDraft || release.draft || typeof release.tag_name !== "string") continue;
    for (const platform of platforms) {
      const assets = releasePlatformAssets(release, platform);
      if (assets.length === 0) continue;
      const assetTimes = assets
        .map(({ asset }) => timestamp(asset.created_at))
        .filter((value) => value !== null);
      const releaseTime = timestamp(release.published_at);
      const newestAssetTime = releaseTime ?? (assetTimes.length > 0 ? Math.max(...assetTimes) : null);
      entriesByPlatform.get(platform).push({
        tagName: release.tag_name,
        versions: new Set(assets.map(({ version }) => version)),
        assets,
        newestAssetTime,
      });
    }
  }

  const retainedVersions = new Map();
  for (const platform of platforms) {
    const entries = entriesByPlatform.get(platform)
      .sort((left, right) => (right.newestAssetTime ?? 0) - (left.newestAssetTime ?? 0));
    retainedVersions.set(
      platform,
      new Set(entries.slice(0, keepVersions).flatMap((entry) => [...entry.versions])),
    );
  }

  const candidates = [];
  for (const [platform, entries] of entriesByPlatform) {
    for (const entry of entries) {
      for (const { asset, version } of entry.assets) {
        const identity = `${entry.tagName}/${asset.name}`;
        const createdAt = timestamp(asset.created_at) ?? timestamp(
          releases.find((release) => release.tag_name === entry.tagName)?.published_at,
        );
        if (retainedVersions.get(platform).has(version) || protectedAssets.has(identity) ||
            createdAt === null || now - createdAt < minimumAgeMs ||
            asset.id === null || asset.id === undefined) continue;
        candidates.push({
          id: asset.id,
          tagName: entry.tagName,
          name: asset.name,
          platform,
          version,
        });
      }
    }
  }
  return candidates;
}
