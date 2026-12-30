package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type projectBotAcceptanceCheck struct {
	Behavior string                 `json:"behavior"`
	Command  projectBotCheckCommand `json:"command"`
	CheckID  string                 `json:"checkId,omitempty"`
	State    string                 `json:"-"`
}

type projectBotAcceptanceStatus struct {
	Behavior string `json:"behavior"`
	State    string `json:"state"`
}

type projectBotAcceptance struct {
	SourceID int64                       `json:"sourceId"`
	Source   string                      `json:"source"`
	Checks   []projectBotAcceptanceCheck `json:"checks"`
}

// Save the contract in the same transaction as dispatch or a user-requested
// change in scope. Worker and review turns cannot rewrite a saved contract.
func saveProjectBotAcceptance(ctx context.Context, tx *sql.Tx, a projectBotAssignment, input projectBotChatAction, addingTask bool) error {
	var previousID int64
	var previous string
	err := tx.QueryRowContext(ctx, "select source_event,checks from project_bot_acceptance where assignment_id=?", a.ID).Scan(&previousID, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	sourceID := input.MessageID
	if sourceID == 0 {
		if err := tx.QueryRowContext(ctx, `select max(?,coalesce(max(id),0)) from project_bot_events where assignment_id=? and kind in ('code','work')`, previousID, a.ID).Scan(&sourceID); err != nil {
			return err
		}
	}
	if sourceID == 0 || (previousID == sourceID && input.Acceptance == nil) {
		return nil
	}
	if sourceID < previousID {
		return errors.New("该消息之后已有更新的验收要求")
	}
	if len(input.Acceptance) == 0 || len(input.Acceptance) > 24 {
		return errors.New("请在 acceptance 中保存当前委托的完整验收清单，包括每项预期行为和可运行的检查命令")
	}
	for i, check := range input.Acceptance {
		check.Behavior = strings.TrimSpace(check.Behavior)
		check.Command = check.Command.normalized()
		check.CheckID = ""
		if !botTextOK(check.Behavior, 500) || validateProjectBotCheck(check.Command) != nil || projectBotNonCheckCommand(check.Command) {
			return fmt.Errorf("第 %d 项验收需要明确预期行为和有效的验证命令", i+1)
		}
		input.Acceptance[i] = check
	}
	checks := input.Acceptance
	if addingTask && previousID != 0 && sourceID > previousID {
		// Dispatching additional work cannot quietly discard existing checks.
		checks = nil
		if err := json.Unmarshal([]byte(previous), &checks); err != nil {
			return err
		}
		for _, check := range input.Acceptance {
			if !slices.ContainsFunc(checks, func(known projectBotAcceptanceCheck) bool {
				return known.Behavior == check.Behavior && known.Command.key() == check.Command.key()
			}) {
				checks = append(checks, check)
			}
		}
	}
	raw, err := json.Marshal(checks)
	if err != nil {
		return err
	}
	if sourceID == previousID {
		if string(raw) != previous {
			return errors.New("该消息的验收清单已保存，请沿用完整清单")
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_acceptance(assignment_id,source_event,checks) values(?,?,?)
on conflict(assignment_id) do update set source_event=excluded.source_event,checks=excluded.checks`, a.ID, sourceID, string(raw)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `update project_bot_assignments set goal_review_version=result_version,pending_goal_version=result_version where id=? and result_version>0`, a.ID)
	return err
}

func loadProjectBotAcceptance(ctx context.Context, q projectBotQueryer, a projectBotAssignment) (*projectBotAcceptance, error) {
	var plan projectBotAcceptance
	var raw string
	err := q.QueryRowContext(ctx, `select p.source_event,e.text,p.checks from project_bot_acceptance p
join project_bot_events e on e.id=p.source_event and e.assignment_id=p.assignment_id where p.assignment_id=?`, a.ID).Scan(&plan.SourceID, &plan.Source, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	plan.Source = redactAgentText(plan.Source)
	if err := json.Unmarshal([]byte(raw), &plan.Checks); err != nil {
		return nil, err
	}
	if !a.requiresGoalReview() {
		return &plan, nil
	}
	// Reuse a complete independent batch already run on the exact adopted
	// version. A newer combined check for the same command takes precedence.
	for i, check := range plan.Checks {
		var id, state, output string
		var stdoutChecked, complete bool
		err := q.QueryRowContext(ctx, `with required(command) as (values (?))
select k.id,k.state,k.output,k.node_stdout_checked,`+projectBotResultCheckComplete+`
from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
join project_bot_tasks t on t.id=c.task_id cross join required
where c.assignment_id=? and k.generation=c.generation and k.reviewer=1 and t.state='done'
and `+projectBotSameCheckCommand("k.command", "required.command")+`
and ((k.result_version=? and k.result_requirements=? and k.result_task_revision=t.task_revision)
or (k.result_version is null and c.parent=?-1 and c.requirements=? and exists(
  select 1 from project_bot_adoptions p join project_bot_checks accepted on accepted.id=p.check_id
  where p.assignment_id=c.assignment_id and p.version=? and p.candidate_id=c.id
  and accepted.generation=k.generation and accepted.batch_id=k.batch_id)))
order by k.rowid desc limit 1`, check.Command.key(), a.ID, a.Result, a.requirements, a.Result, a.requirements, a.Result).
			Scan(&id, &state, &output, &stdoutChecked, &complete)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if state == "passed" && complete && projectBotCheckEvidence(check.Command, output, stdoutChecked) {
			plan.Checks[i].CheckID = id
			plan.Checks[i].State = "passed"
		} else if state == "failed" || state == "blocked" {
			plan.Checks[i].State = state
		}
	}
	return &plan, nil
}

func (p *projectBotAcceptance) statuses() []projectBotAcceptanceStatus {
	if p == nil {
		return nil
	}
	statuses := make([]projectBotAcceptanceStatus, 0, len(p.Checks))
	for _, check := range p.Checks {
		state := check.State
		if state == "" {
			state = "pending"
		}
		statuses = append(statuses, projectBotAcceptanceStatus{Behavior: redactAgentText(check.Behavior), State: state})
	}
	return statuses
}

func (p *projectBotAcceptance) progress() (passed int, missing string) {
	if p == nil {
		return 0, ""
	}
	for _, item := range p.Checks {
		if item.CheckID != "" {
			passed++
		} else if missing == "" {
			missing = item.Behavior
		}
	}
	return passed, missing
}
