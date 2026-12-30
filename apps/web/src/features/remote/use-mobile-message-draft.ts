import { useCallback, useState, type SetStateAction } from "react";

export type RecoveredDraftPart = { order: number; text: string };

type DraftState = {
  text: string;
  recovery?: { originalText: string; parts: readonly RecoveredDraftPart[] };
};

export function mergeRecoveredDraftParts(
  current: DraftState,
  parts: readonly RecoveredDraftPart[],
): DraftState {
  const incoming = parts.filter(({ text }) => text.trim());
  if (incoming.length === 0) return current;

  const originalText = current.recovery?.originalText ?? (current.text.trim() ? current.text : "");
  const ordered = new Map<number, RecoveredDraftPart>(current.recovery?.parts.map((part) => [part.order, part]));
  for (const part of incoming) ordered.set(part.order, part);
  const merged = [...ordered.values()].sort((first, second) => first.order - second.order);
  return {
    text: [...merged.map(({ text }) => text), originalText].filter(Boolean).join("\n\n"),
    recovery: { originalText, parts: merged },
  };
}

export function useMobileMessageDraft() {
  const [draft, setDraft] = useState<DraftState>({ text: "" });

  const setText = useCallback((change: SetStateAction<string>) => {
    setDraft((current) => {
      const text = typeof change === "function" ? change(current.text) : change;
      // Once the text is edited, the entire result belongs to the user's draft.
      return text === current.text ? current : { text };
    });
  }, []);

  const restoreText = useCallback((parts: readonly RecoveredDraftPart[], mode: "merge" | "replace" = "merge") => {
    setDraft((current) => mergeRecoveredDraftParts(mode === "replace" ? { text: "" } : current, parts));
  }, []);

  return { text: draft.text, setText, restoreText };
}
