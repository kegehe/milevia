import { useState } from "react";
import type { Ask, AskQuestion, ConversationModels, PermissionMode } from "../../lib/types";
import { permissionCopy } from "../../lib/agent-registry";

export function MobileAskCard({ ask, busy, onAnswer, onSkip }: {
  ask: Ask;
  busy: boolean;
  onAnswer: (answers: Record<string, string>, notes: string) => void;
  onSkip: () => void;
}) {
  const [draft, setDraft] = useState<Record<string, string>>({});
  const [other, setOther] = useState<Record<string, string>>({});
  const [notes, setNotes] = useState("");
  const choose = (question: AskQuestion, label: string) => {
    setDraft((current) => {
      if (!question.multiSelect) return { ...current, [question.id]: current[question.id] === label ? "" : label };
      const parts = (current[question.id] || "").split("、").filter(Boolean);
      const next = parts.includes(label) ? parts.filter((part) => part !== label) : [...parts, label];
      return { ...current, [question.id]: next.join("、") };
    });
  };
  return <section className="mobile-ask" aria-label="需要你回答">
    <header><b>需要你回答</b><small>模型在等这个答案，答完这一轮才会继续</small></header>
    {ask.questions.map((question) => <div className="mobile-ask-question" key={question.id}>
      <strong>{question.header ? `${question.header} · ` : ""}{question.question}</strong>
      {question.options && question.options.length > 0 && <div className="mobile-ask-options" role={question.multiSelect ? "group" : "radiogroup"} aria-label={question.question}>
        {question.options.map((option) => {
          const selected = (draft[question.id] || "").split("、").includes(option.label);
          return <button type="button" key={option.label} aria-pressed={selected} className={selected ? "selected" : ""} disabled={busy} onClick={() => choose(question, option.label)}>
            <b>{option.label}</b>
            {option.description && <small>{option.description}</small>}
          </button>;
        })}
      </div>}
      {question.kind === "text" && <textarea value={draft[question.id] || ""} disabled={busy} rows={2} placeholder={question.placeholder || "输入你的回答"} aria-label={question.question} onChange={(event) => setDraft((current) => ({ ...current, [question.id]: event.target.value }))} />}
      {question.kind === "number" && <input value={draft[question.id] || ""} disabled={busy} inputMode="decimal" placeholder={question.placeholder || "输入数字"} aria-label={question.question} onChange={(event) => setDraft((current) => ({ ...current, [question.id]: event.target.value }))} />}
      {question.kind !== "text" && question.kind !== "number" && <input value={other[question.id] || ""} disabled={busy} placeholder="其他（直接输入，优先于上面的选项）" aria-label={`${question.question}的其他回答`} onChange={(event) => setOther((current) => ({ ...current, [question.id]: event.target.value }))} />}
    </div>)}
    <label className="mobile-ask-notes">补充说明
      <textarea value={notes} disabled={busy} rows={2} onChange={(event) => setNotes(event.target.value)} />
    </label>
    <footer>
      <button type="button" disabled={busy} onClick={onSkip}>跳过</button>
      <button type="button" className="primary" disabled={busy} onClick={() => {
        const answers: Record<string, string> = {};
        for (const question of ask.questions) {
          const value = (other[question.id] || "").trim() || (draft[question.id] || "").trim();
          if (value) answers[question.id] = value;
        }
        onAnswer(answers, notes.trim());
      }}>提交回答</button>
    </footer>
  </section>;
}

export function MobileApprovalCard({ detail, busy, onDecide }: {
  detail: string;
  busy: boolean;
  onDecide: (decision: "allow" | "deny") => void;
}) {
  return <section className="mobile-approval" aria-label="等待工具确认">
    <header><b>等待工具确认</b><small>这条命令会在电脑上的项目目录里执行</small></header>
    <p>{detail}</p>
    <footer>
      <button type="button" disabled={busy} onClick={() => onDecide("deny")}>拒绝</button>
      <button type="button" className="primary" disabled={busy} onClick={() => onDecide("allow")}>{busy ? "处理中" : "允许执行"}</button>
    </footer>
  </section>;
}

// 模型家族品牌色：目录卡徽标的底色映射（沿用项目既有色板，非新增色）。
// 纯函数收口：弹层与任何新渲染点都必须调它，不许各自再映射一份。
export function modelBrandColor(id: string): string {
  if (id.startsWith("claude")) return "#c2603f";
  if (id.startsWith("gpt")) return "#1f7a68";
  if (id.startsWith("gemini")) return "#35608a";
  if (id.startsWith("deepseek")) return "#7b4b6d";
  if (id.startsWith("qwen")) return "#8a5a22";
  if (id.startsWith("kimi")) return "#2c6558";
  if (id.startsWith("glm")) return "#a33b32";
  if (id.startsWith("doubao")) return "#3d7fa8";
  return "#748b81";
}

export function MobileModelSheet({ models, busy, onClose, onSelect, onReasoning }: {
  models: ConversationModels | null;
  busy: boolean;
  onClose: () => void;
  onSelect: (model: string) => void;
  onReasoning?: (effort: string) => void;
}) {
  const [custom, setCustom] = useState("");
  const [variant, setVariant] = useState("");
  const options = models?.models || [];
  const current = models?.selected || models?.effective || "";
  // 当前模型可能不在目录里（自定义模型名）：hero 始终展示真实生效的那个。
  const currentOption = options.find((option) => option.id === current);
  const heroLabel = currentOption?.label || current;
  const heroDescription = currentOption?.description || "";
  const reasoningChoices = models?.reasoningOptions || [];
  const showReasoning = Boolean(onReasoning) && reasoningChoices.length > 0;
  // 自定义 effort 不在标准档位里时，分段要多渲染一个选中项（旧 select 语义）。
  const customEffort = models?.reasoningEffort && !reasoningChoices.includes(models.reasoningEffort) ? models.reasoningEffort : null;
  return <div className="mobile-sheet-backdrop" role="dialog" aria-modal="true" aria-labelledby="mobile-model-title" onClick={(event) => { if (event.target === event.currentTarget && !busy) onClose(); }}>
    <section className="mobile-sheet mobile-model-sheet">
      <div className="mobile-sheet-grabber" aria-hidden="true"></div>
      <header><h2 id="mobile-model-title">切换模型</h2><button type="button" onClick={onClose} disabled={busy} aria-label="关闭">×</button></header>
      <p className="mobile-model-note">{models?.note || "切换后下一条消息生效。会话正在运行时不能换。"}</p>
      <div className="mobile-model-scroll">
        {current && (
          <div className="mobile-model-hero">
            <span className="mobile-model-mark" style={{ background: modelBrandColor(current) }} aria-hidden="true">{(heroLabel[0] || "?").toUpperCase()}</span>
            <div className="mobile-model-hero-t">
              <b>{heroLabel}</b>
              {heroDescription && <small>{heroDescription}</small>}
            </div>
            <span className="mobile-model-now">✓ 当前</span>
          </div>
        )}
        {showReasoning && <>
          <p className="mobile-model-cap">推理强度</p>
          <div className="mobile-priority-picker mobile-model-reasoning" role="radiogroup" aria-label="推理强度">
            <button type="button" className="mobile-priority-option" aria-checked={!models?.reasoningEffort} disabled={busy} onClick={() => onReasoning?.("")}>默认</button>
            {reasoningChoices.map((value) => (
              <button type="button" key={value} className="mobile-priority-option" aria-checked={models?.reasoningEffort === value} disabled={busy} onClick={() => onReasoning?.(value)}>{value}</button>
            ))}
            {/* 旧 select 的语义：自定义 effort 不在标准档位里时，多渲染一个
                选中项——否则分段上没有任何选中态，当前值读数丢失。 */}
            {customEffort && (
              <button type="button" className="mobile-priority-option" aria-checked={true} disabled={busy} onClick={() => onReasoning?.(customEffort)}>{customEffort}</button>
            )}
          </div>
        </>}
        {/* 旧实现的门控：自定义 variant 表单只看 reasoningCustomAllowed，
            不要求标准档位存在——不许嵌进 showReasoning 里把它做没。 */}
        {Boolean(onReasoning) && models?.reasoningCustomAllowed && <form className="mobile-sheet-custom" onSubmit={(event) => { event.preventDefault(); if (/^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$/.test(variant)) onReasoning?.(variant); }}><label htmlFor="mobile-model-variant">自定义 variant（{models.reasoningEffort || "默认"}）</label><div><input id="mobile-model-variant" value={variant} maxLength={64} disabled={busy} placeholder="例如 thinking、low" onChange={(event) => setVariant(event.target.value)} /><button type="submit" disabled={busy || !variant}>使用</button></div></form>}
        <p className="mobile-model-cap">{options.length > 0 ? `模型目录 · ${options.length} 个` : "模型目录"}</p>
        {options.length > 0 ? <div className="mobile-model-grid">
          {options.map((option) => {
            const selected = current === option.id;
            return <button type="button" key={option.id} disabled={busy} aria-pressed={selected} className={selected ? "mobile-model-card selected" : "mobile-model-card"} onClick={() => onSelect(option.id)}>
              <span className="mobile-model-mark" style={{ background: modelBrandColor(option.id) }} aria-hidden="true">{(option.label || option.id)[0].toUpperCase()}</span>
              <b>{option.label || option.id}</b>
              <small>{option.description || "\u00A0"}</small>
            </button>;
          })}
        </div> : <p className="mobile-sheet-empty">{models ? "这个工具没有内置模型目录，可以在下面填写模型名。" : "正在读取可用模型…"}</p>}
        {models?.customAllowed !== false && <form className="mobile-sheet-custom" onSubmit={(event) => { event.preventDefault(); if (custom.trim()) onSelect(custom.trim()); }}>
          <label htmlFor="mobile-model-custom">自定义模型名</label>
          <div><input id="mobile-model-custom" value={custom} maxLength={128} disabled={busy} placeholder="例如 opus、gpt-5.4" onChange={(event) => setCustom(event.target.value)} /><button type="submit" disabled={busy || !custom.trim()}>使用</button></div>
        </form>}
      </div>
    </section>
  </div>;
}

export function MobilePermissionSheet({ agentName, modes, current, busy, confirmingFullControl, onClose, onSelect, onConfirmFullControl }: {
  agentName: string;
  modes: PermissionMode[];
  current: string;
  busy: boolean;
  confirmingFullControl: boolean;
  onClose: () => void;
  onSelect: (mode: PermissionMode) => void;
  onConfirmFullControl: () => void;
}) {
  return <div className="mobile-sheet-backdrop" role="dialog" aria-modal="true" aria-labelledby="mobile-permission-title" onClick={(event) => { if (event.target === event.currentTarget && !busy) onClose(); }}>
    <section className="mobile-sheet">
      <header><h2 id="mobile-permission-title">执行权限</h2><button type="button" onClick={onClose} disabled={busy} aria-label="关闭">×</button></header>
      {confirmingFullControl ? <>
        <p className="mobile-sheet-note">完全控制会允许 {agentName} 直接执行所有命令，不再逐条确认。</p>
        <footer className="mobile-sheet-actions">
          <button type="button" disabled={busy} onClick={onClose}>取消</button>
          <button type="button" className="danger" disabled={busy} onClick={onConfirmFullControl}>{busy ? "切换中" : "确认切换"}</button>
        </footer>
      </> : <>
        <div className="mobile-sheet-list" role="radiogroup" aria-label={`${agentName} 执行权限`}>
          {modes.map((mode) => <button type="button" key={mode} role="radio" aria-checked={current === mode} disabled={busy} className={current === mode ? "selected" : ""} onClick={() => onSelect(mode)}>
            <b>{permissionCopy[mode].title}</b>
            <small>{permissionCopy[mode].detail}</small>
          </button>)}
        </div>
      </>}
    </section>
  </div>;
}
