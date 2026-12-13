import { createPortal } from "react-dom";
import { useRef, useState } from "react";
import { ConfirmDialog } from "../../components/ConfirmDialog";
import { insightTaskBreakdown, insightTypeLabels, type InsightFinding } from "./insights-model";

/** 「全部添加为任务」确认弹层（方案 F-1：彩底胶囊读数）。
 *
 *  分类维度是建议类型（色与文案取列表卡片 insight-type-* 的同一套 token），
 *  不是严重度；每枚胶囊 = 该类型可转换数 + 跳过数（复核中 / 已有未完成任务，
 *  判据在 insightTaskBreakdown；跳过为 0 不渲染徽标）。总条数只出现在确认按钮上。
 *
 *  读数完整性：类型统计来自传入的 findings（列表内可见部分）。列表被截断时
 *  （openCount > findings.length）统计不再完整，此时必须说出来（「读不到」≠「没有」），
 *  且按钮退化为不带数量的「全部添加」——算不准就不给数，与 ConfirmDialog meta 同一约定。
 *
 *  容器：桌面端复用 ConfirmDialog（焦点陷阱、busy/失败文案兜底就绪；默认版式不开
 *  Esc 与遮罩点击关闭，与批量删除确认一致）；手机端是底部抽屉，与「开始分析」
 *  抽屉同一容器样式与遮罩规则。 */
export function AddAllTasksDialog({ mobile, findings, openCount, busy, onConfirm, onCancel }: {
  mobile: boolean;
  /** 当前有效建议的可见列表（截断时只是全部有效建议的一个子集）。 */
  findings: InsightFinding[];
  /** 全部有效建议总数（服务端读数；to-task 作用于它，不只作用于可见列表）。 */
  openCount: number;
  busy: boolean;
  onConfirm: () => void | Promise<void>;
  onCancel: () => void;
}) {
  const stats = insightTaskBreakdown(findings);
  // 遮罩关闭要求「按下与松开都在遮罩上」：从抽屉文字按下、拖到遮罩松手的选字操作
  // 会让 click 落在遮罩上，只判 click 会把弹层误关（与开始分析抽屉同一规则）。
  const backdropDown = useRef(false);
  // 手机端没有 ConfirmDialog 的 confirmError 兜底：onConfirm（addAllToTasks）失败会
  // rethrow，这里必须自己接住并显示，否则既无反馈又留下未处理 rejection。
  const [confirmError, setConfirmError] = useState("");
  const handleConfirm = async () => {
    if (busy) return;
    setConfirmError("");
    try {
      await onConfirm();
    } catch (cause) {
      setConfirmError(cause instanceof Error && cause.message ? cause.message : "操作失败，请重试");
    }
  };
  const skippedTotal = stats.reduce((sum, stat) => sum + stat.skipped, 0);
  // 只有列表未截断时，按类型统计才覆盖全部有效建议，按钮数量才算得准。
  const countable = findings.length === openCount;
  const convertTotal = countable ? openCount - skippedTotal : null;
  // 读数异常（openCount < findings.length）时不渲染负数说明，退化为不带数量的按钮。
  const hiddenCount = Math.max(0, openCount - findings.length);

  // 胶囊读数。ConfirmDialog 的 message 包在 <p> 里，这里全部用 span（inline-flex）才是合法嵌套。
  const pills = (
    <span className="insight-addall-pills">
      {stats.map((stat) => (
        <span key={stat.type} className={`insight-addall-pill insight-type-${stat.type}`}>
          <b>{stat.convert}</b>
          {insightTypeLabels[stat.type]}
          {stat.skipped > 0 && <span className="insight-addall-skip">跳 {stat.skipped}</span>}
        </span>
      ))}
    </span>
  );

  if (mobile) {
    return createPortal(
      <div
        className="insights-drawer-backdrop"
        role="dialog"
        aria-modal="true"
        aria-label="全部添加为任务"
        onMouseDown={(event) => { backdropDown.current = event.target === event.currentTarget; }}
        onClick={(event) => { if (backdropDown.current && event.target === event.currentTarget && !busy) onCancel(); }}
      >
        <section className="insights-drawer insights-addall-sheet">
          <div className="insights-drawer-grab" aria-hidden="true" />
          <header className="insights-drawer-head">
            <b>全部添加为任务</b>
            <small>批量转换</small>
          </header>
          <div className="insights-addall-body">{pills}</div>
          {stats.length === 0 && <p className="insight-addall-note">将把当前全部 {openCount} 条有效建议一次性添加为任务。</p>}
          {!countable && hiddenCount > 0 && stats.length > 0 && <p className="insight-addall-note">列表外还有 {hiddenCount} 条，上方统计只含列表内建议。</p>}
          {confirmError && <p className="inline-error insight-addall-error" role="alert">{confirmError}</p>}
          <button
            type="button"
            className="insights-drawer-start"
            disabled={busy}
            onClick={() => void handleConfirm()}
          >
            {busy ? "正在添加…" : convertTotal !== null ? `全部添加（${convertTotal} 条任务）` : "全部添加"}
          </button>
          <button type="button" className="insights-addall-cancel" disabled={busy} onClick={onCancel}>取消</button>
        </section>
      </div>,
      document.body,
    );
  }

  return createPortal(
    <ConfirmDialog
      title="全部添加为任务"
      className="insight-addall-dialog"
      message={
        <>
          {stats.length > 0 ? pills : <span className="insight-addall-fallback">将把当前全部 {openCount} 条有效建议一次性添加为任务。</span>}
          {!countable && hiddenCount > 0 && stats.length > 0 && <small className="insight-addall-note">列表外还有 {hiddenCount} 条，上方统计只含列表内建议。</small>}
        </>
      }
      confirmLabel={convertTotal !== null ? `全部添加（${convertTotal} 条）` : "全部添加"}
      busyLabel="正在添加…"
      busy={busy}
      onConfirm={onConfirm}
      onCancel={onCancel}
    />,
    document.body,
  );
}
