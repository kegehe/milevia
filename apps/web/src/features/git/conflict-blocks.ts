// 冲突标记解析与应用工具（纯函数）。
//
// 输入是带 git 冲突标记的整份文本，形如：
//   <<<<<<< ours/HEAD
//   ... 当前侧内容
//   ||||||| base            （仅 diff3 风格存在）
//   ... 共同祖先内容
//   =======
//   ... 传入侧内容
//   >>>>>>> theirs/feature
// 工具负责把文本拆成冲突块、按选择（ours/theirs/both）替换某个块、统计未解决数。

export type ConflictChoice = "ours" | "theirs" | "both";

export type ConflictBlock = {
  ours: string;
  theirs: string;
  base: string | null;
  startLine: number;
  endLine: number;
};

type TextLine = { content: string; ending: "\n" | "\r\n" | "\r" | "" };

// Keep each line terminator attached to its original line while parsing conflict markers.
function splitLines(text: string): TextLine[] {
  if (text === "") return [];
  const lines: TextLine[] = [];
  const pattern = /([^\r\n]*)(\r\n|\r|\n|$)/g;
  for (const match of text.matchAll(pattern)) {
    if (match[0] === "") break;
    lines.push({ content: match[1], ending: match[2] as TextLine["ending"] });
  }
  return lines;
}

/** Restore original terminators for unchanged lines in a complete replacement. */
export function preserveLineEndings(source: string, replacement: string): string {
  const sourceLines = splitLines(source);
  const replacementLines = splitLines(replacement);
  const preferred = sourceLines.find((line) => line.ending !== "")?.ending ?? "\n";
  const occurrences = new Map<string, number[]>();
  sourceLines.forEach((line, lineIndex) => {
    const positions = occurrences.get(line.content) ?? [];
    positions.push(lineIndex);
    occurrences.set(line.content, positions);
  });

  let sourceCursor = 0;
  const matchedSourceLines = replacementLines.map(() => -1);
  replacementLines.forEach((line, replacementIndex) => {
    const positions = occurrences.get(line.content);
    let low = 0;
    let high = positions?.length ?? 0;
    while (low < high) {
      const middle = Math.floor((low + high) / 2);
      if (positions![middle] < sourceCursor) low = middle + 1;
      else high = middle;
    }
    if (positions && low < positions.length) {
      const sourceIndex = positions[low];
      sourceCursor = sourceIndex + 1;
      matchedSourceLines[replacementIndex] = sourceIndex;
    }
  });

  const nextMatchedSourceLines = new Array<number>(replacementLines.length).fill(-1);
  let nextMatchedSourceLine = -1;
  for (let replacementIndex = replacementLines.length - 1; replacementIndex >= 0; replacementIndex--) {
    if (matchedSourceLines[replacementIndex] >= 0) nextMatchedSourceLine = matchedSourceLines[replacementIndex];
    nextMatchedSourceLines[replacementIndex] = nextMatchedSourceLine;
  }

  let previousMatchedSourceLine = -1;
  const restored: TextLine[] = [];
  replacementLines.forEach((line, replacementIndex) => {
    const sourceIndex = matchedSourceLines[replacementIndex];
    if (sourceIndex >= 0) {
      previousMatchedSourceLine = sourceIndex;
      restored.push({ ...line, ending: sourceLines[sourceIndex].ending });
      return;
    }

    const nextSourceIndex = nextMatchedSourceLines[replacementIndex];
    const fallbackSourceIndex = nextSourceIndex >= 0 ? nextSourceIndex : previousMatchedSourceLine;
    const ending = fallbackSourceIndex >= 0 ? sourceLines[fallbackSourceIndex].ending : preferred;
    restored.push({ ...line, ending: line.ending === "" ? "" : ending });
  });
  return restored.map((line) => line.content + line.ending).join("");
}

// parseConflictBlocks 解析当前文本中所有未解决冲突块。损坏的标记会被跳过，
// 保证返回的每个块都能安全地整体替换。
export function parseConflictBlocks(text: string): ConflictBlock[] {
  const lines = splitLines(text);
  const blocks: ConflictBlock[] = [];
  let index = 0;
  while (index < lines.length) {
    const line = lines[index];
    if (!line.content.startsWith("<<<<<<< ")) {
      index++;
      continue;
    }
    const startLine = index;
    index++;
    const ours: string[] = [];
    const base: string[] = [];
    const theirs: string[] = [];
    let sawBaseHeader = false;
    while (index < lines.length && !lines[index].content.startsWith("||||||| ") && !lines[index].content.startsWith("=======")) {
      ours.push(lines[index].content);
      index++;
    }
    if (index < lines.length && lines[index].content.startsWith("||||||| ")) {
      sawBaseHeader = true;
      index++;
      while (index < lines.length && !lines[index].content.startsWith("=======")) {
        base.push(lines[index].content);
        index++;
      }
    }
    if (index < lines.length && lines[index].content.startsWith("=======")) {
      index++;
    }
    while (index < lines.length && !lines[index].content.startsWith(">>>>>>> ")) {
      theirs.push(lines[index].content);
      index++;
    }
    if (index >= lines.length || !lines[index].content.startsWith(">>>>>>> ")) {
      break; // 标记损坏，不再继续解析
    }
    const endLine = index;
    index++;
    blocks.push({
      ours: ours.join("\n"),
      theirs: theirs.join("\n"),
      base: sawBaseHeader ? base.join("\n") : null,
      startLine,
      endLine,
    });
  }
  return blocks;
}

// resolveConflictBlock 把当前文本中的第 index 个未解决冲突块替换为所选内容。
export function resolveConflictBlock(text: string, index: number, choice: ConflictChoice): string {
  const blocks = parseConflictBlocks(text);
  const block = blocks[index];
  if (!block) return text;
  const lines = splitLines(text);
  // Re-read the chosen side from the source lines so every retained line keeps its
  // original terminator, including mixed-EOL files.
  let indexInLines = block.startLine + 1;
  while (indexInLines <= block.endLine && !lines[indexInLines].content.startsWith("=======")) indexInLines++;
  const separator = indexInLines;
  const baseHeader = lines.slice(block.startLine + 1, separator).findIndex((line) => line.content.startsWith("||||||| "));
  const theirsStart = separator + 1;
  const theirsEnd = block.endLine;
  const oursEnd = baseHeader >= 0 ? block.startLine + 1 + baseHeader : separator;
  const oursLines = lines.slice(block.startLine + 1, oursEnd);
  const theirsLines = lines.slice(theirsStart, theirsEnd);
  const replacement = choice === "ours" ? oursLines : choice === "theirs" ? theirsLines : [...oursLines, ...theirsLines];
  if (replacement.length > 0 && block.endLine === lines.length - 1) {
    replacement[replacement.length - 1] = { ...replacement[replacement.length - 1], ending: lines[block.endLine].ending };
  }
  lines.splice(block.startLine, block.endLine - block.startLine + 1, ...replacement);
  return lines.map((line) => line.content + line.ending).join("");
}

// countConflictMarkers 统计当前文本中尚未解决的冲突块数量。
export function countConflictMarkers(text: string): number {
  let count = 0;
  for (const line of splitLines(text)) {
    if (line.content.startsWith("<<<<<<< ")) count++;
  }
  return count;
}
