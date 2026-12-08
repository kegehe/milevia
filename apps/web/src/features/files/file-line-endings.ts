import { invertedEffects } from "@codemirror/commands";
import { MapMode, StateEffect, StateField, type EditorState } from "@uiw/react-codemirror";

type LineEnding = "\n" | "\r\n" | "\r";
type LineEndings = ReadonlyMap<number, LineEnding>;

// Positions refer to newline characters in CodeMirror's LF document.
const restoreEndings = StateEffect.define<LineEndings>({
  map(endings, changes) {
    const mapped = new Map<number, LineEnding>();
    for (const [position, ending] of endings) {
      const next = changes.mapPos(position, 1, MapMode.TrackAfter);
      if (next !== null) mapped.set(next, ending);
    }
    return mapped.size ? mapped : undefined;
  },
});

export function fileLineEndings(content: string) {
  const endings = /\r\n?|\n/g;
  const preferred = (endings.exec(content)?.[0] ?? "\n") as LineEnding;
  endings.lastIndex = 0;
  const original = new Map<number, LineEnding>();
  let extra = 0;
  for (const match of content.matchAll(endings)) {
    const ending = match[0] as LineEnding;
    if (ending !== preferred) original.set(match.index - extra, ending);
    extra += ending.length - 1;
  }

  const field = StateField.define<LineEndings>({
    create: () => original,
    update(previous, transaction) {
      if (!transaction.docChanged) return previous;
      const next = new Map<number, LineEnding>();
      for (const [position, ending] of previous) {
        const mapped = transaction.changes.mapPos(position, 1, MapMode.TrackAfter);
        if (mapped !== null) next.set(mapped, ending);
      }
      for (const effect of transaction.effects) {
        if (effect.is(restoreEndings)) {
          for (const [position, ending] of effect.value) next.set(position, ending);
        }
      }
      return next;
    },
  });

  return {
    extension: [field, invertedEffects.of((transaction) => {
      if (!transaction.docChanged) return [];
      const removed = new Map<number, LineEnding>();
      for (const [position, ending] of transaction.startState.field(field)) {
        if (transaction.changes.mapPos(position, 1, MapMode.TrackAfter) === null) {
          removed.set(position, ending);
        }
      }
      return removed.size ? [restoreEndings.of(removed)] : [];
    })],
    read(state: EditorState, value?: string): string {
      const overrides = state.field(field);
      if (!overrides.size) {
        if (preferred === "\n" && value !== undefined) return value;
        return state.doc.sliceString(0, state.doc.length, preferred);
      }

      const parts: string[] = [];
      const lines = state.doc.iterLines();
      let previousEnding: LineEnding | undefined;
      let position = 0;
      for (let number = 1; number <= state.doc.lines; number += 1) {
        const line = lines.next().value;
        position += line.length;
        parts.push(line);
        if (number === state.doc.lines) break;
        const ending = overrides.get(position) ?? preferred;
        // Keep adjacent CR and LF line breaks distinct when the intervening text is deleted.
        if (line === "" && previousEnding === "\r" && ending === "\n") parts.push("\n");
        parts.push(ending);
        previousEnding = ending;
        position += 1;
      }
      return parts.join("");
    },
  };
}
