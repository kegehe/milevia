import { resultPhaseLabel, type SupervisionResult } from "./model";

export function SupervisionResultSummary({ result }: { result: SupervisionResult }) {
  const remaining = result.total - result.completed - result.issues.length;
  return <>
    <p>已验收 {result.completed} / {result.total} 项</p>
    {result.issues.length > 0 && <ul className="supervision-result-issues">
      {result.issues.map(issue => <li key={issue.taskId}>
        <strong>{issue.title || issue.taskId}</strong> · {resultPhaseLabel(issue.phase)}
        {issue.reason && <p>{issue.reason}</p>}
      </li>)}
    </ul>}
    {remaining > 0 && <p>另有 {remaining} 项未完成，可在桌面端查看详情。</p>}
  </>;
}
