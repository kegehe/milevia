export type StderrEvent = { id: string; message: string; createdAt: string };

// Go 时间戳最多有 9 位小数。Date.parse 只保留毫秒，同毫秒内还要比较剩余位数。
function compareStderrTime(a: StderrEvent, b: StderrEvent): number {
  const milliseconds = Date.parse(a.createdAt) - Date.parse(b.createdAt);
  if (!Number.isFinite(milliseconds)) return 0;
  if (milliseconds !== 0) return milliseconds;
  const fraction = (value: string) => Number((/\.(\d{1,9})/.exec(value)?.[1] ?? "").padEnd(9, "0"));
  return fraction(a.createdAt) - fraction(b.createdAt);
}

// 快照和实时通道共享事件 ID。重复投递只收一次，同文不同事件保留各自的位置。
export function mergeStderrEvents(previous: StderrEvent[], incoming: StderrEvent[]): StderrEvent[] {
  // 实时逐行追加时，已有事件按时间排列，无需反复解析所有时间戳。
  const next = incoming[0];
  if (incoming.length === 1 && next.id && previous.length && compareStderrTime(next, previous[previous.length - 1]) >= 0
    && !previous.some((event) => event.id === next.id)) return [...previous, next];
  const events = new Map<string, StderrEvent>();
  for (const event of [...previous, ...incoming]) {
    const key = event.id || JSON.stringify([event.createdAt, event.message]);
    const saved = events.get(key);
    if (!saved || event.message.length > saved.message.length) events.set(key, event);
  }
  return [...events.values()].sort(compareStderrTime);
}

export type SnapshotNotice = { id: string; merge?: "append" | "replace"; stderrLines?: string[]; stderrEvents?: StderrEvent[] };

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
        if (notice.stderrEvents?.length && serverNotice.stderrEvents?.length && notice.stderrEvents.every((event) => event.id)) {
          const savedIds = new Set(serverNotice.stderrEvents.map((event) => event.id));
          return notice.stderrEvents.some((event) => !savedIds.has(event.id));
        }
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
