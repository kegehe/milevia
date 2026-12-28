const launcherTestBinPattern = /[\\/]target[\\/]launcher_(?:test|mock)_home[\\/]bin[\\/]*$/i;

export function removeLauncherTestBins(pathValue) {
  if (!pathValue) return pathValue;

  return pathValue
    .split(";")
    .filter((entry) => !launcherTestBinPattern.test(entry.trim().replace(/^"|"$/g, "")))
    .join(";");
}
