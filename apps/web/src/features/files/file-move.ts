import { getBaseName, getDirPath } from "./file-model";

export interface FileMoveSource {
  path: string;
  isDir: boolean;
  workspaceId?: string;
}

export interface FileMove {
  oldPath: string;
  targetDir: string;
  expected?: string;
}

export type FileMoveResult = { oldPath: string } & (
  | { newPath: string; version: string; error?: never }
  | { newPath?: never; version?: string; error: string; code?: string }
);

export function validMoveResults(value: unknown, moves: FileMove[]): value is FileMoveResult[] {
  return Array.isArray(value) && value.length === moves.length && value.every((item, index) => {
    if (!item || item.oldPath !== moves[index].oldPath) return false;
    if (typeof item.error === "string" && item.error) {
      return item.newPath === undefined && (item.version === undefined || typeof item.version === "string" && !!item.version);
    }
    return item.newPath === moveDestination(moves[index].oldPath, moves[index].targetDir) &&
      typeof item.version === "string" && !!item.version;
  });
}

export function isPathAtOrBelow(path: string, directory: string): boolean {
  return path === directory || path.startsWith(`${directory}/`);
}

export function remapPath(path: string, oldPath: string, newPath: string): string {
  return isPathAtOrBelow(path, oldPath) ? `${newPath}${path.slice(oldPath.length)}` : path;
}

export function remapPathAfterChanges(path: string, changes: readonly { oldPath: string; newPath?: string }[]): string {
  return changes.reduce((current, { oldPath, newPath }) => newPath === undefined ? current : remapPath(current, oldPath, newPath), path);
}

export function moveDestination(source: string, directory: string): string {
  const name = getBaseName(source);
  return directory ? `${directory}/${name}` : name;
}

export function topLevelMoveSources(sources: FileMoveSource[]): FileMoveSource[] {
  return sources.filter((source) => !sources.some((parent) =>
    parent.isDir && parent.path !== source.path && isPathAtOrBelow(source.path, parent.path)));
}

export function canMoveTo(sources: FileMoveSource[], directory: FileMoveSource): boolean {
  return directory.isDir && !!directory.workspaceId && sources.length > 0 &&
    sources.some((source) => getDirPath(source.path) !== directory.path) &&
    sources.every((source) => source.workspaceId === directory.workspaceId &&
      !(source.isDir && isPathAtOrBelow(directory.path, source.path)));
}
