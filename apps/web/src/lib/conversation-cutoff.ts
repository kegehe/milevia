// 会话回退节点（checkpoint）的客户端判据 —— 桌面端与手机端**共用一份**。
//
// 服务端按节点时间过滤了它返回的消息与事件，但两端的列表都不是"服务端返回什么就显示什么"：
//   - 桌面端 reload 会**合并**本地已有的消息（流式输出还没来得及落库时不能丢）；
//   - 手机端的消息是"历史分页缓存 ∪ 快照"，历史页一旦读过就在本地留了一份。
// 于是只过滤服务端那一份挡不住已经被本地缓存下来的回合：用户回退了，屏幕上却还挂着被丢掉的
// 对话（另一台设备发起的回退尤其明显 —— 本机根本没参与那次操作）。
//
// 所以服务端把节点时间（messagesCutoff）也发给客户端，客户端据此把本地那份里比节点更新的
// 内容丢掉。判据与服务端**逐字对齐**：服务端是 `created_at <= cutoff` 保留，这里就是
// "严格晚于 cutoff 的丢掉"，不能写成 >=（那会连节点那一轮的消息一起丢掉）。

/** 带 createdAt 的最小形状：消息、事件、通知都满足。 */
type CutoffFilterable = { createdAt: string };
export type CheckpointVisibility = { messagesCutoff?: string; messagesVisibleAfter?: string };

function nanosecondsWithinMillisecond(value: string): number {
  // Date.parse normalizes time zones but truncates RFC3339Nano to milliseconds.
  const fraction = /[T ]\d{2}:\d{2}:\d{2}\.\d{3}(\d{1,6})(?:Z|[+-]\d{2}:?\d{2})?$/i.exec(value)?.[1];
  return fraction ? Number(fraction.padEnd(6, "0")) : 0;
}

export function timestampIsAfter(value: string, boundary: string): boolean {
  const at = Date.parse(value);
  const limit = Date.parse(boundary);
  return at > limit || (at === limit && nanosecondsWithinMillisecond(value) > nanosecondsWithinMillisecond(boundary));
}

export function latestCheckpointVisibility<T extends CheckpointVisibility, U extends CheckpointVisibility>(primary?: T, secondary?: U): T | U | undefined {
  if (!primary?.messagesCutoff) return secondary?.messagesCutoff ? secondary : primary;
  if (!secondary?.messagesCutoff) return primary;
  const first = primary.messagesVisibleAfter || "";
  const second = secondary.messagesVisibleAfter || "";
  if (first === second) return primary;
  const firstTime = Date.parse(first);
  const secondTime = Date.parse(second);
  if (Number.isNaN(secondTime)) return primary;
  if (Number.isNaN(firstTime) || timestampIsAfter(second, first)) return secondary;
  return primary;
}

export function checkpointVisibilityFilter(cutoff: string | undefined | null, visibleAfter?: string | null): ((createdAt: string) => boolean) | undefined {
  if (!cutoff) return undefined;
  const at = Date.parse(cutoff);
  if (Number.isNaN(at)) return undefined;
  const after = visibleAfter ? Date.parse(visibleAfter) : NaN;
  const cutoffFraction = nanosecondsWithinMillisecond(cutoff);
  const afterFraction = visibleAfter ? nanosecondsWithinMillisecond(visibleAfter) : 0;
  const hasLaterBoundary = after > at || (after === at && afterFraction > cutoffFraction);
  return (createdAt) => {
    const itemAt = Date.parse(createdAt);
    if (Number.isNaN(itemAt) || itemAt < at || (hasLaterBoundary && itemAt > after)) return true;
    // Only timestamps in the same millisecond as a boundary need their fractional part.
    if (itemAt !== at && !(hasLaterBoundary && itemAt === after)) return false;
    const fraction = nanosecondsWithinMillisecond(createdAt);
    return (itemAt === at && fraction <= cutoffFraction) ||
      (hasLaterBoundary && itemAt === after && fraction > afterFraction);
  };
}

/**
 * 丢掉"被回退掉"的内容：比节点更新、但又发生在**最近一次回退之前**的那些。
 *
 * 为什么还要 `visibleAfter`：回退之后新发生的一轮（哪怕失败/被停止）不属于被丢掉的历史，
 * 必须照常显示 —— 失败的回合不生成新节点，只看 cutoff 会把用户刚发的那条消息连同失败
 * 卡片一起藏掉。判据与服务端的 checkpointVisibilityClause 逐字对齐。
 *
 * `cutoff` 为空（这条会话还没有节点）时原样返回：没有回退就不该有任何东西被藏起来。
 */
export function dropAfterCutoff<T extends CutoffFilterable>(items: T[], cutoff: string | undefined | null, visibleAfter?: string | undefined | null): T[];
export function dropAfterCutoff<T extends CutoffFilterable>(items: readonly T[], cutoff: string | undefined | null, visibleAfter?: string | undefined | null): readonly T[];
export function dropAfterCutoff<T extends CutoffFilterable>(items: readonly T[], cutoff: string | undefined | null, visibleAfter?: string | undefined | null): readonly T[] {
  const isVisible = checkpointVisibilityFilter(cutoff, visibleAfter);
  if (!isVisible) return items;
  const visible = items.filter((item) => isVisible(item.createdAt));
  return visible.length === items.length ? items : visible;
}

/** 节点时间是否有效（服务端可能因为老版本不返回这个字段）。 */
export function hasCutoff(cutoff: string | undefined | null): boolean {
  return Boolean(cutoff && !Number.isNaN(Date.parse(cutoff)));
}
