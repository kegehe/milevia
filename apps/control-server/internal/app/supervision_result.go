package app

import (
	"context"
	"database/sql"
	"strings"
)

type supervisionResult struct {
	Completed int                      `json:"completed"`
	Total     int                      `json:"total"`
	Issues    []supervisionResultIssue `json:"issues"`
}

type supervisionResultIssue struct {
	TaskID string `json:"taskId"`
	Title  string `json:"title"`
	Phase  string `json:"phase"`
	Reason string `json:"reason,omitempty"`
}

// Read dispositions from the full event history. A task may have been handed
// back long before the final 150 events on the detail page.
func supervisionResultTx(ctx context.Context, tx *sql.Tx, ss supervisionSession, compact bool) (*supervisionResult, error) {
	if !supervisionTerminal(ss.State) {
		return nil, nil
	}
	finalized := ss.State == "completed" || ss.State == "completed_with_issues"
	rows, err := tx.QueryContext(ctx, `with dispositions as (
		select json_extract(payload,'$.taskId') as task_id, max(seq) as seq
		from supervision_events where session_id=? and type='task.disposition'
		group by task_id
	)
	select t.task_id,t.phase,coalesce(json_extract(t.task_snapshot,'$.title'),''),
		case
			when t.phase='deferred' and b.task_id is not null then '工作预算已用尽'
			when t.phase in ('unresolved','deferred') and t.phase=json_extract(e.payload,'$.disposition')
				then coalesce(json_extract(e.payload,'$.reason'),'')
			else ''
		end
	from supervision_tasks t
	left join dispositions d on d.task_id=t.task_id
	left join supervision_events e on e.session_id=t.session_id and e.seq=d.seq
	left join supervision_budget_deferred b on b.session_id=t.session_id and b.task_id=t.task_id
	where t.session_id=? order by t.position`, ss.ID, ss.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := &supervisionResult{Issues: []supervisionResultIssue{}}
	// The mobile status response shares its relay allowance with questions.
	remaining := 48 << 10
	for rows.Next() {
		var issue supervisionResultIssue
		if err := rows.Scan(&issue.TaskID, &issue.Phase, &issue.Title, &issue.Reason); err != nil {
			return nil, err
		}
		result.Total++
		if finalized && issue.Phase == "accepted" {
			result.Completed++
			continue
		}
		issue.Reason = redactAgentText(strings.TrimSpace(issue.Reason))
		if compact {
			issue.Title = supervisionProcessPreview(issue.Title)
			issue.Reason = supervisionProcessPreview(issue.Reason)
			remaining -= len(mustJSON(issue)) + 1
			if remaining < 0 {
				continue
			}
		}
		result.Issues = append(result.Issues, issue)
	}
	return result, rows.Err()
}
