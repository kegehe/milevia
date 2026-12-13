export type SnapshotNotice = { id: string; merge?: "append" | "replace"; stderrLines?: string[] };

type SnapshotLike<N extends SnapshotNotice> = {
  projects: Array<{ conversations: Array<{ id: string; notices?: N[] }> }>;
};

export function mergeSnapshotNotices<S extends SnapshotLike<N>, N extends SnapshotNotice>(
  snapshot: S,
  pendingNotices: Map<string, N[]>,
  parseSnapshotNotices: (raw: unknown) => N[],
  mergeNotices: (serverNotices: N[], remaining: N[]) => N[],
): S {
  const projects = snapshot.projects.map((project) => ({
    ...project,
    conversations: project.conversations.map((conversation) => {
      const serverNotices = parseSnapshotNotices(conversation.notices);
      const local = pendingNotices.get(conversation.id);
      if (!local || local.length === 0) return { ...conversation, notices: serverNotices };
      const serverByID = new Map(serverNotices.map((notice) => [notice.id, notice]));
      const remaining = local.filter((notice) => {
        const serverNotice = serverByID.get(notice.id);
        if (!serverNotice || notice.merge === "replace") return true;
        if (notice.merge !== "append" || !notice.stderrLines) return false;
        // 同一轮 stderr 共用卡片 ID，快照可能只带回其中几行。
        const savedLines = serverNotice.stderrLines ?? [];
        const saved = new Set(savedLines);
        // 快照会把超长字符串字段按上限截断（remoteSnapshotNoticeFieldChars），本地保存的是
        // 完整行；只按相等比较会让 pending 永远清不掉，还会把截断版和完整版并进同一张卡。
        // 服务端那条是本地行的前缀时就算已确认。
        const confirmed = (line: string) => saved.has(line)
          || savedLines.some((savedLine) => savedLine.length > 0 && savedLine.length < line.length && line.startsWith(savedLine));
        return notice.stderrLines!.some((line) => !confirmed(line));
      });
      if (remaining.length > 0) pendingNotices.set(conversation.id, remaining);
      else pendingNotices.delete(conversation.id);
      return { ...conversation, notices: mergeNotices(serverNotices, remaining) };
    }),
  }));
  return { ...snapshot, projects } as S;
}
