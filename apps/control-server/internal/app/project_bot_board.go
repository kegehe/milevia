package app

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type projectBotBoardStatus struct {
	URL           string `json:"url"`
	State         string `json:"state"`
	Report        string `json:"report,omitempty"`
	ResultVersion int64  `json:"resultVersion,omitempty"`
}

var errProjectBotBoardOwned = errors.New("任务由 Bot 接管，请在 Bot 对话中调整要求或停止任务")

// A card edited by an older version may no longer match the delegated revision.
const projectBotBoardBindingCurrent = `(t.board_task_id='' or exists(
 select 1 from tasks board where board.id=t.board_task_id and t.board_task_stamp=cast(board.updated_at as text)))`

func (s *Server) hydrateProjectBotBoardStatus(ctx context.Context, tasks map[string]*Task, ids string, args []any) error {
	rows, err := s.db.QueryContext(ctx, `select t.id,a.project_id,a.id,b.state,coalesce(nullif(b.report,''),(select e.text from project_bot_events e where e.assignment_id=a.id and e.task_id=b.id and e.kind in ('status','question') order by e.id desc limit 1),''),
coalesce((select max(d.version) from project_bot_adoptions d join project_bot_candidates c on c.id=d.candidate_id where c.task_id=b.id),0)
from tasks t join project_bot_tasks b on b.id=(select other.id from project_bot_tasks other join project_bot_assignments oa on oa.id=other.assignment_id
where oa.project_id=t.project_id and other.board_task_id=t.id and other.board_task_stamp=cast(t.updated_at as text) order by other.rowid desc limit 1)
join project_bot_assignments a on a.id=b.assignment_id where t.id in (`+ids+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, project, assignment string
		var status projectBotBoardStatus
		if err := rows.Scan(&id, &project, &assignment, &status.State, &status.Report, &status.ResultVersion); err != nil {
			return err
		}
		status.URL = "/projects/" + url.PathEscape(project) + "/bots/" + url.PathEscape(assignment)
		if status.ResultVersion > 0 {
			status.URL += "?resultVersion=" + strconv.FormatInt(status.ResultVersion, 10)
		}
		status.Report = truncateBotRunes(redactAgentText(status.Report), 2000)
		tasks[id].Bot = &status
	}
	return rows.Err()
}

func bindProjectBotBoardTask(ctx context.Context, tx *sql.Tx, a projectBotAssignment, messageID int64, id, text string) (string, error) {
	var title, status, stamp string
	var referenced, botOwned bool
	err := tx.QueryRowContext(ctx, `select title,status,cast(updated_at as text),
 exists(select 1 from project_bot_events r where r.assignment_id=? and r.task_id=tasks.id and r.kind='task_reference' and r.id>?
and (select max(e.id) from project_bot_events e where e.assignment_id=r.assignment_id and e.kind='chat' and e.id<r.id)=?),
 `+projectBotBoardOwned+`
 from tasks where id=? and project_id=?`, a.ID, messageID, messageID, id, a.ProjectID).Scan(&title, &status, &stamp, &referenced, &botOwned)
	if err != nil {
		return "", err
	}
	if !referenced {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(title)) {
			return "", errors.New("请在委托消息中选中看板任务或写出它的完整标题")
		}
		var ambiguous bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from tasks where project_id=? and id<>? and title=? collate nocase)`,
			a.ProjectID, id, title).Scan(&ambiguous); err != nil {
			return "", err
		}
		if ambiguous {
			return "", errors.New("项目内有同名看板任务，请在委托消息中选中要交办的任务")
		}
	}
	if botOwned || (status != taskTodo && status != taskActionRequired) {
		return "", errors.New("该看板任务已被接管或当前状态不可委托")
	}
	if _, claimed, err := taskExecutionClaim(ctx, tx, id); err != nil || claimed {
		return "", errors.Join(err, errors.New("该看板任务已有执行者"))
	}
	var blocked bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from task_dependencies d join tasks p on p.id=d.predecessor_task_id where d.task_id=? and p.status<>'done')`, id).Scan(&blocked); err != nil || blocked {
		return "", errors.Join(err, errors.New("看板任务正在等待前置任务完成"))
	}
	return stamp, nil
}

const projectBotBoardOwned = `exists(select 1 from project_bot_tasks b
join project_bot_assignments a on a.id=b.assignment_id and a.project_id=tasks.project_id
where b.board_task_id=tasks.id and b.board_task_stamp=cast(tasks.updated_at as text) and b.state not in ('done','cancelled'))`

func projectBotOwnsBoardTask(ctx context.Context, q sqlQueryer, id string) (bool, error) {
	var owned bool
	err := q.QueryRowContext(ctx, `select exists(select 1 from tasks where id=? and `+projectBotBoardOwned+`)`, id).Scan(&owned)
	return owned, err
}

func rejectProjectBotBoardMutation(ctx context.Context, tx *sql.Tx, id string) error {
	owned, err := projectBotOwnsBoardTask(ctx, tx, id)
	if owned {
		return errProjectBotBoardOwned
	}
	return err
}

func carryProjectBotBoardTaskStamp(ctx context.Context, tx *sql.Tx, task Task) error {
	_, err := tx.ExecContext(ctx, `update project_bot_tasks as b set board_task_stamp=cast(? as text)
where b.board_task_id=? and b.assignment_id in (select id from project_bot_assignments where project_id=?)
and b.board_task_stamp=(select cast(updated_at as text) from tasks where id=? and status=? and description=?)`,
		task.UpdatedAt, task.ID, task.ProjectID, task.ID, task.Status, task.Description)
	return err
}

func syncProjectBotBoardTasks(ctx context.Context, tx *sql.Tx, assignmentID string) error {
	rows, err := tx.QueryContext(ctx, `select b.id,t.id,t.status,b.board_task_stamp,
case b.state when 'running' then 'running' when 'reported' then 'running' when 'review' then 'awaiting_review'
when 'done' then 'done' when 'cancelled' then 'action_required' when 'blocked' then 'action_required'
when 'waiting' then 'action_required' when 'queued' then 'todo' else 'action_required' end as desired
from project_bot_tasks b join project_bot_assignments a on a.id=b.assignment_id
join tasks t on t.id=b.board_task_id and t.project_id=a.project_id
where a.id=? and b.board_task_stamp=cast(t.updated_at as text)
and not exists(select 1 from task_execution_claims c where c.task_id=t.id)`, assignmentID)
	if err != nil {
		return err
	}
	type change struct{ bot, board, current, stamp, status string }
	var changes []change
	for rows.Next() {
		var c change
		if err := rows.Scan(&c.bot, &c.board, &c.current, &c.stamp, &c.status); err != nil {
			rows.Close()
			return err
		}
		if c.current != c.status {
			changes = append(changes, c)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, c := range changes {
		now := time.Now().UTC()
		var stamp string
		if err := tx.QueryRowContext(ctx, `update tasks set status=?,updated_at=?,completed_at=case when ?='done' then ? else null end
where id=? and cast(updated_at as text)=? returning cast(updated_at as text)`, c.status, now, c.status, now, c.board, c.stamp).Scan(&stamp); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `update project_bot_tasks set board_task_stamp=? where id=?`, stamp, c.bot); err != nil {
			return err
		}
	}
	return nil
}
