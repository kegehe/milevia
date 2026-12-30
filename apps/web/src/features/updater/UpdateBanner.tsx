// 应用更新提示卡 — 启动时查询升级状态。发现新版本后由 Rust 在后台静默预下载，
// 下载期间这里什么都不显示；包备好（已验签）才浮出提示，点击即安装。
//
// 形态（方案 A，见 design/update-dialog-proposals.html）：右下角通知卡。
// - 落点避开右上角窗口拖拽热区，也悬在 DashboardPage 右下角版本徽标（bottom 14-38px）
//   的上方，不与它重叠；
// - 「稍后」收成一个小圆点常驻右下角、点开复原（只对同一版本生效，换版本自动展开）；
// - 「✕」= 不再提示此版本，按版本号记录 —— 关掉 v0.1.8 不吞 v0.1.9 的提示。

import { useCallback, useEffect, useRef, useState } from "react";
import { invoke } from "@tauri-apps/api/core";
import { listen } from "@tauri-apps/api/event";
import { isDesktop } from "../../lib/runtime";
import { bannerUpdate, downloadFailureReason, downloadPhase, nextStatusPollMs, readyUpdate, CHECK_POLL_MS, IDLE_POLL_MS, type UpdaterStatus } from "./update-view";
import "./updater.css";

type ProgressEvent = {
  phase?: "checking" | "starting" | "downloading" | "installing" | "failed";
  received: number;
  total: number | null;
  error?: string;
};

type Progress = {
  phase: "checking" | "starting" | "downloading" | "installing";
  percent: number | null; // 未知总大小时为 null
  receivedMb: number;
};

/** 取状态失败（IPC 出错）时的重试间隔；连试几次都不行再降到 IDLE_POLL_MS。 */
const IPC_RETRY_MS = 2_000;

export function UpdateBanner() {
  const [status, setStatus] = useState<UpdaterStatus | null>(null);
  // 记录"用户关掉的是哪个版本的提示"而不是一个布尔值：关掉 0.1.8 的提示不该
  // 连 0.1.9 的提示一起吞掉。
  const [dismissedVersion, setDismissedVersion] = useState<string | null>(null);
  // 「稍后」收起的是哪个版本：同样按版本号记录，新版本公告自动展开成卡片。
  const [minimizedVersion, setMinimizedVersion] = useState<string | null>(null);
  const [installing, setInstalling] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [progress, setProgress] = useState<Progress>({ phase: "starting", percent: null, receivedMb: 0 });
  const unlistenRef = useRef<(() => void) | null>(null);
  const errorDismissedRef = useRef(false);
  const installErrorRef = useRef(false);

  // 启动后短暂延迟，后台查询一次升级状态，之后按当前相位决定续约节奏：
  // - checking：后台启动检查（prime_update_check）自带 45s 超时，这里允许 ~60s
  //   等到它落成 complete/failed，也兜住 Rust 万一卡在 checking 的极端情况；
  // - downloading：后台静默预下载，等它落成 ready/failed 即可，不需要更密；
  // - 其余情况按 IDLE_POLL_MS 慢节奏续约，**不彻底停** —— 状态不只由启动检查改写，
  //   打开托盘面板、点设置页的"检查更新"都会重查一次，而"后台下好之后提示用户"
  //   正是靠这里才能浮出来。节奏判定见 update-view 的 nextStatusPollMs（有单测）。
  // 网络瞬断做有界重试，避免横幅在应用生命周期里密集自我调度。
  useEffect(() => {
    if (!isDesktop()) return;
    let cancelled = false;
    let timer: number | undefined;
    let transientRetries = 0;
    let checkingPolls = 0;
    const schedule = (delay: number) => {
      if (!cancelled) timer = window.setTimeout(load, delay);
    };
    const load = () => invoke<UpdaterStatus>("get_updater_status").then((next) => {
      if (cancelled) return;
      setStatus(next);
      if (next.status === "checking") {
        errorDismissedRef.current = false;
        installErrorRef.current = false;
        setError(null);
        checkingPolls += 1;
      } else {
        // 一次检查已落定：预算清零，下次检查重新从零算。不清的话，开过几十次托盘
        // 之后累计值会顶到上限，横幅在"检查中"就从 250ms 退化成 30s 一问。
        checkingPolls = 0;
        if (next.status === "failed" && !readyUpdate(next)) {
          if (!errorDismissedRef.current) {
            setError(next.error || "更新检查失败，请稍后重试。");
          }
        } else if (!installErrorRef.current) {
          // 这一支同时兜住两件事：检查成功后清掉旧的检查错误，以及**手上已有备好的包
          // 时不让"最近一次检查失败"盖住"可以直接装"**（失败原因在设置页里如实写着）。
          // 安装失败的错误（installErrorRef）不受影响，用户必须知道它没成。
          errorDismissedRef.current = false;
          setError(null);
        }
      }
      schedule(nextStatusPollMs(next, checkingPolls));
    }).catch(() => {
      if (cancelled) return;
      setStatus(null);
      // 取不到状态时先密一点重试；连试几次都不行就降到慢节奏 —— 别密集重试，
      // 但也别彻底放弃（IPC 恢复之后横幅要能自己回来）。
      transientRetries += 1;
      schedule(transientRetries <= 5 ? IPC_RETRY_MS : IDLE_POLL_MS);
    });
    schedule(CHECK_POLL_MS);
    return () => { cancelled = true; if (timer !== undefined) window.clearTimeout(timer); };
  }, []);

  // 监听下载进度事件；安装期间驱动卡片为进度条形态。
  // 只有"用户点出来的安装"会走到这里：后台预下载不发这个事件。
  useEffect(() => {
    if (!isDesktop()) return;
    let disposed = false;
    listen<ProgressEvent>("updater://progress", (event) => {
      if (disposed) return;
      const { phase, received, total, error } = event.payload;
      if (phase === "failed") {
        setInstalling(false);
        setProgress({ phase: "starting", percent: null, receivedMb: 0 });
        errorDismissedRef.current = false;
        installErrorRef.current = true;
        setError(error || "更新下载失败，请检查网络后重试。");
        return;
      }
      if (phase === "starting") {
        setProgress({ phase, percent: null, receivedMb: 0 });
        return;
      }
      if (phase === "checking") {
        setProgress({ phase, percent: null, receivedMb: 0 });
        return;
      }
      setProgress({
        phase: phase === "installing" ? "installing" : "downloading",
        percent: total ? (received / total) * 100 : null,
        receivedMb: received / 1024 / 1024,
      });
    }).then((unlisten) => {
      if (disposed) unlisten();
      else unlistenRef.current = unlisten;
    }).catch((cause) => {
      if (!disposed) console.error("无法订阅更新进度", cause);
    });
    return () => {
      disposed = true;
      unlistenRef.current?.();
    };
  }, []);

  const install = useCallback(async (ready: boolean, expectedVersion: string) => {
    setInstalling(true);
    setDismissedVersion(null); // 保持卡片显示，切换为进度形态
    setMinimizedVersion(null);
    // 就绪时安装只剩本地解包 + 拉起安装器，照实显示"正在安装"，别让用户以为又在联网。
    setProgress({ phase: ready ? "installing" : "checking", percent: null, receivedMb: 0 });
    try {
      const result = await invoke<{ installed: boolean }>("install_update", { expectedVersion });
      if (!result.installed) {
        const latest = await invoke<UpdaterStatus>("get_updater_status");
        setInstalling(false);
        setProgress({ phase: "starting", percent: null, receivedMb: 0 });
        errorDismissedRef.current = false;
        installErrorRef.current = false;
        setError(null);
        setStatus(latest);
      }
      // 成功后应用重启，一般不会走到这里。
    } catch (error) {
      setInstalling(false);
      errorDismissedRef.current = false;
      installErrorRef.current = true;
      const message = error instanceof Error ? error.message : "更新安装失败，请稍后重试。";
      setError(message);
      console.error("[updater] install failed", error);
    }
  }, []);

  if (!isDesktop()) return null;
  if (error) return (
    <div className="update-card update-card-error" role="alert">
      <div className="update-card-head">
        <div className="update-card-ico warn" aria-hidden="true">!</div>
        <div className="update-card-heading"><strong>更新失败</strong></div>
        <button
          className="update-card-x"
          onClick={() => { errorDismissedRef.current = true; installErrorRef.current = false; setError(null); }}
          aria-label="关闭"
        >
          ✕
        </button>
      </div>
      <p className="update-card-reason">{error}</p>
    </div>
  );

  const view = bannerUpdate(status, dismissedVersion);
  // 后台静默下载中：view 是 none，此时必须什么都不显示 —— 这是"静默"的落点。
  if (installing) return renderInstalling(progress);
  if (view.kind === "none") return null;

  const update = view.update;
  const ready = view.kind === "ready";
  // 「稍后」收起的小圆点：只对同一个版本生效。换成新版本（或托盘/设置页重查带来
  // 新公告）时自动展开成卡片，不会被上一轮的"稍后"吞掉。
  if (minimizedVersion === update.version) {
    return (
      <button
        className="update-card-dot"
        onClick={() => setMinimizedVersion(null)}
        title={ready ? `Milevia v${update.version} 已就绪，点击安装` : `发现新版本 v${update.version}`}
        aria-label="展开更新提示"
      >
        ↑
      </button>
    );
  }
  const failed = !ready && downloadPhase(status) === "failed";
  // 静默下载失败的原因（Rust 侧已按下载语境本地化）。失败原因在卡片里是独立一行、
  // 可换行，不再像旧横幅那样被省略号截断；仍挂 title 兜底极端长文案。
  const downloadError = downloadFailureReason(status);
  const reasonLine = `后台下载未完成${downloadError ? `：${downloadError}` : ""}，点击后重新下载并安装。`;
  // 更新日志摘要：最多两行。日志可能带小节标题等空行，先逐行清洗。
  const noteLines = (update.notes ?? "")
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .slice(0, 2);
  // 底部小字：条件渲染而不是渲染空节点再靠 CSS 藏——空 foot 的 margin 会给
  // failed 卡留 8px 死空间。失败原因已在上面独立成行，不重复。
  const footText = ready
    ? "更新包已通过签名校验"
    : failed
      ? null
      : "点击后开始下载并安装";

  return (
    <div className="update-card" role="status">
      <div className="update-card-head">
        <div className="update-card-ico" aria-hidden="true">
          <svg viewBox="0 0 20 20" fill="none">
            <circle cx="10" cy="10" r="9" fill="#2c7567" />
            <path d="M6 10.2l2.6 2.6L14 7.4" stroke="#fff" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" />
          </svg>
        </div>
        <div className="update-card-heading">
          <strong>{ready ? `新版本 v${update.version} 已就绪` : `发现新版本 v${update.version}`}</strong>
          <span className="update-card-versions">
            v{update.currentVersion || status?.appVersion || ""} → v{update.version}
          </span>
        </div>
        <button
          className="update-card-x"
          onClick={() => setDismissedVersion(update.version)}
          aria-label="不再提示此版本"
        >
          ✕
        </button>
      </div>
      {failed ? (
        // 失败原因必须如实渲染（update-view.downloadFailureReason 的存在理由），
        // 不能只说"未完成"。title 兜底：极端长文案截断时悬停可读全文。
        <p className="update-card-reason" title={downloadError ?? undefined}>{reasonLine}</p>
      ) : noteLines.length ? (
        <div className="update-card-notes">
          {noteLines.map((line, i) => (
            // key 拼上序号：日志里出现两行相同文字时纯文本 key 会撞车
            <div className="update-card-note" key={`${i}:${line}`}>{line}</div>
          ))}
        </div>
      ) : null}
      <div className="update-card-actions">
        <button className="update-card-primary" onClick={() => void install(ready, update.version)}>
          {ready ? "立即安装 · 自动重启" : "立即升级"}
        </button>
        <button className="update-card-ghost" onClick={() => setMinimizedVersion(update.version)}>
          稍后
        </button>
      </div>
      {footText && (
        <div className="update-card-foot">
          <small>{footText}</small>
        </div>
      )}
    </div>
  );
}

/** 安装/下载进行中：进度条形态（同一张卡的紧凑变体）。 */
function renderInstalling(progress: Progress) {
  return (
    <div className="update-card" role="status">
      <div className="update-card-progress">
        <span>
          {progress.phase === "checking"
            ? "正在检查更新..."
            : progress.phase === "installing"
              ? "正在安装更新..."
              : "正在下载更新..."}
        </span>
        <div className="update-card-track" aria-hidden="true">
          <div
            className="update-card-bar"
            style={{ width: progress.percent == null ? "100%" : `${progress.percent}%` }}
          />
        </div>
        <span className="update-card-mb">{progress.receivedMb.toFixed(1)} MB</span>
      </div>
    </div>
  );
}
