package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

const maxSupervisionSchedulerInputBytes = 1024 * 1024

// 调度器只接收已持久化资料，不把项目目录或其他任务的会话交给 CLI 自行探索。
// 项目上下文与计划必须来自持久版本；没有上下文的早期能力实验不能用于实际派发。
type supervisionSchedulerInput struct {
	SchemaVersion        int                             `json:"schemaVersion"`
	Decision             supervisionDecision             `json:"decision"`
	State                string                          `json:"state"`
	Budget               supervisionBudget               `json:"budget"`
	ActiveMillis         int64                           `json:"activeMillis"`
	UsedTurns            int                             `json:"usedTurns"`
	ReservedTurns        int                             `json:"reservedTurns"`
	Tasks                []supervisionTask               `json:"tasks"`
	RecentEvents         []supervisionEvent              `json:"recentEvents"`
	EventsTruncated      bool                            `json:"eventsTruncated"`
	Correction           *supervisionSchedulerCorrection `json:"correction,omitempty"`
	ProjectContext       *supervisionProjectContext      `json:"projectContext,omitempty"`
	Plans                []supervisionPlanVersion        `json:"plans"`
	Sources              []supervisionSource             `json:"sources"`
	Evidence             []supervisionEvidence           `json:"evidence"`
	RoleJobs             []supervisionRoleJob            `json:"roleJobs"`
	Amendments           []supervisionAmendment          `json:"amendments"`
	AvailableActions     []string                        `json:"availableActions"`
	ManifestOffset       int                             `json:"manifestOffset"`
	ManifestTotal        int                             `json:"manifestTotal"`
	ManifestTruncated    bool                            `json:"manifestTruncated"`
	RecordsTruncated     bool                            `json:"recordsTruncated"`
	ExternalDependencies json.RawMessage                 `json:"externalDependencies"`
}

type supervisionSchedulerCorrection struct {
	ExecutionID     string `json:"executionId"`
	Attempt         int    `json:"attempt"`
	Output          string `json:"output"`
	ValidationError string `json:"validationError"`
}

func saveSupervisionSchedulerInputTx(ctx context.Context, tx *sql.Tx, ss *supervisionSession, d supervisionDecision, now time.Time) error {
	input := supervisionSchedulerInput{SchemaVersion: 1, Decision: d, State: ss.State, Budget: ss.Budget,
		ActiveMillis: ss.ActiveMillis, UsedTurns: ss.UsedTurns, ReservedTurns: ss.ReservedTurns,
		Tasks: []supervisionTask{}, RecentEvents: []supervisionEvent{}, Sources: []supervisionSource{}}
	projectContext, err := loadSupervisionProjectContext(ctx, tx, ss.ID, "current")
	if err == nil {
		projectContext.Excluded = supervisionExcludedPaths(projectContext.Manifest)
		input.ProjectContext = &projectContext
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	input.Plans, err = loadSupervisionPlansTx(ctx, tx, ss.ID)
	if err != nil {
		return err
	}
	input.AvailableActions = []string{"read_context", "record_plan", "dispatch_implementation", "request_verification", "request_review", "record_acceptance", "record_task_disposition", "wait", "ask_user"}
	if input.ProjectContext != nil {
		var paths []string
		var rawPaths string
		var delivery, sourceOffset int
		var deliveredDecision string
		if err := tx.QueryRowContext(ctx, `select paths,source_offset,delivery,delivered_decision from supervision_source_requests where session_id=?`, ss.ID).Scan(&rawPaths, &sourceOffset, &delivery, &deliveredDecision); err == nil {
			if err := json.Unmarshal([]byte(rawPaths), &paths); err != nil {
				return err
			}
			// 源码只在 read_context 后的下一次调度观察中送达一次；后续决策不再重复打包，
			// 需要时由调度再次显式读取。同一决策的纠正重试沿用它自己的观察内容。
			if delivery == 0 || (delivery == 1 && deliveredDecision == d.ID) {
				if len(paths) > 0 {
					input.Sources, err = supervisionSourcesAtOffsetTx(ctx, tx, *input.ProjectContext, paths, supervisionSourceBudget, sourceOffset)
					if err != nil {
						return err
					}
				}
				if delivery == 0 {
					if _, err := tx.ExecContext(ctx, `update supervision_source_requests set delivery=1,delivered_decision=? where session_id=?`, d.ID, ss.ID); err != nil {
						return err
					}
				}
			} else if delivery == 1 {
				if _, err := tx.ExecContext(ctx, `update supervision_source_requests set delivery=2 where session_id=?`, ss.ID); err != nil {
					return err
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	input.Evidence, err = supervisionEvidenceTx(ctx, tx, ss.ID)
	if err != nil {
		return err
	}
	checkResults := make(map[string]json.RawMessage)
	for i := range input.Evidence {
		evidence := &input.Evidence[i]
		evidence.Details = supervisionModelJSON(evidence.Details)
		if evidence.Kind == "command" || evidence.Kind == "browser" {
			checkResults[evidence.ExecutionID] = evidence.Details
		}
	}
	var requestedTask string
	if err := tx.QueryRowContext(ctx, `select task_id,manifest_offset from supervision_context_window where session_id=?`, ss.ID).Scan(&requestedTask, &input.ManifestOffset); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if input.ProjectContext != nil {
		input.ManifestTotal = len(input.ProjectContext.Manifest.Entries)
		start := min(input.ManifestOffset, input.ManifestTotal)
		end := min(start+1000, input.ManifestTotal)
		entries := input.ProjectContext.Manifest.Entries[start:end]
		// 调度只需要路径/类型/大小/缺口来判断可读范围；逐项 mode 与内容哈希既不由
		// 调度输出携带，也会在每次观察里重复几十 KB，交给模型前去掉。
		for i := range entries {
			entries[i].Mode = 0
			entries[i].SHA256 = ""
		}
		input.ProjectContext.Manifest.Entries = entries
		input.ManifestTruncated = start > 0 || end < input.ManifestTotal
	}
	var external string
	if err := tx.QueryRowContext(ctx, `select facts from supervision_dependency_state where session_id=?`, ss.ID).Scan(&external); err == nil {
		input.ExternalDependencies = json.RawMessage(external)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	roleRows, err := tx.QueryContext(ctx, `select execution_id from supervision_role_jobs where session_id=? order by created_at desc limit 30`, ss.ID)
	if err != nil {
		return err
	}
	var executionIDs []string
	for roleRows.Next() {
		var id string
		if err := roleRows.Scan(&id); err != nil {
			roleRows.Close()
			return err
		}
		executionIDs = append(executionIDs, id)
	}
	err = roleRows.Err()
	roleRows.Close()
	if err != nil {
		return err
	}
	input.RoleJobs = []supervisionRoleJob{}
	for _, id := range executionIDs {
		j, err := loadSupervisionRoleJob(ctx, tx, id)
		if err != nil {
			return err
		}
		j.Result = supervisionModelRoleResult(j.Kind, j.Result)
		// 命令和浏览器结果已随 evidence 提供；超限时也会先裁去作业，再裁证据。
		if j.Kind == "verification" && bytes.Equal(j.Result, checkResults[id]) {
			j.Result = nil
		}
		input.RoleJobs = append(input.RoleJobs, j)
	}
	amendRows, err := tx.QueryContext(ctx, `select id,task_id,content,state,created_at from supervision_amendments where session_id=? order by created_at,id`, ss.ID)
	if err != nil {
		return err
	}
	input.Amendments = []supervisionAmendment{}
	for amendRows.Next() {
		var a supervisionAmendment
		if err := amendRows.Scan(&a.ID, &a.TaskID, &a.Content, &a.State, &a.CreatedAt); err != nil {
			amendRows.Close()
			return err
		}
		input.Amendments = append(input.Amendments, a)
	}
	err = amendRows.Err()
	amendRows.Close()
	if err != nil {
		return err
	}
	if d.Attempt > 1 {
		previous := &supervisionSchedulerCorrection{}
		if err := tx.QueryRowContext(ctx, `select execution_id,attempt,result_text,result_error from supervision_work_items where decision_id=? and session_id=? and attempt=? and state='quiescent' and result_state='invalid'`, d.ID, ss.ID, d.Attempt-1).Scan(&previous.ExecutionID, &previous.Attempt, &previous.Output, &previous.ValidationError); err != nil {
			return err
		}
		input.Correction = previous
	}
	rows, err := tx.QueryContext(ctx, `select task_id,position,phase,requirements_revision,task_snapshot,dependency_snapshot,plan_revision,evidence_freshness,implementation_started,fix_rounds from supervision_tasks where session_id=? order by position`, ss.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task supervisionTask
		var snapshot, dependencies string
		if err := rows.Scan(&task.TaskID, &task.Position, &task.Phase, &task.RequirementsRevision, &snapshot, &dependencies, &task.PlanRevision, &task.EvidenceFreshness, &task.ImplementationStarted, &task.FixRounds); err != nil {
			rows.Close()
			return err
		}
		task.TaskSnapshot, task.DependencySnapshot = json.RawMessage(snapshot), json.RawMessage(dependencies)
		input.Tasks = append(input.Tasks, task)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	descriptionLimit := 512
	if len(input.Tasks) == 1 {
		descriptionLimit = 4096
	}
	for i := range input.Tasks {
		if task := &input.Tasks[i]; task.TaskID != requestedTask {
			task.TaskSnapshot = supervisionTaskSummary(task.TaskSnapshot, descriptionLimit)
		}
	}
	// 作业已由 decisions、roleJobs 和 evidence 提供。略过由它们衍生的启动流水与续租。
	const eventLimit = 100
	rows, err = tx.QueryContext(ctx, `select seq,type,payload,created_at from supervision_events
		where session_id=? and seq<=? and type not in ('scheduler.lease','decision.requested',
			'work_item.launching','execution.prepared','execution.spec_resolved','execution.running')
		order by seq desc limit ?`, ss.ID, d.BasisSeq, eventLimit+1)
	if err != nil {
		return err
	}
	for rows.Next() {
		event := supervisionEvent{SessionID: ss.ID}
		var payload string
		if err := rows.Scan(&event.Seq, &event.Type, &payload, &event.CreatedAt); err != nil {
			rows.Close()
			return err
		}
		event.Payload = supervisionModelEventPayload(event.Type, json.RawMessage(payload), checkResults)
		input.RecentEvents = append(input.RecentEvents, event)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(input.RecentEvents) > eventLimit {
		input.RecentEvents = input.RecentEvents[:eventLimit]
		input.EventsTruncated = true
	}
	for left, right := 0, len(input.RecentEvents)-1; left < right; left, right = left+1, right-1 {
		input.RecentEvents[left], input.RecentEvents[right] = input.RecentEvents[right], input.RecentEvents[left]
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	for len(raw) > maxSupervisionSchedulerInputBytes {
		input.RecordsTruncated = true
		switch {
		case len(input.RecentEvents) > 0:
			input.RecentEvents = input.RecentEvents[1:]
			input.EventsTruncated = true
		case len(input.RoleJobs) > 0:
			input.RoleJobs = input.RoleJobs[:len(input.RoleJobs)-1]
		case len(input.Evidence) > 0:
			input.Evidence = input.Evidence[:len(input.Evidence)-1]
		case len(input.Sources) > 0:
			input.Sources = input.Sources[:len(input.Sources)-1]
		default:
			return errors.New("托管任务和规则资料超过1MiB，需要拆分任务集合或缩减项目规则")
		}
		raw, err = json.Marshal(input)
		if err != nil {
			return err
		}
	}
	digest := sha256.Sum256(raw)
	_, err = tx.ExecContext(ctx, `insert into supervision_scheduler_inputs(execution_id,input_json,input_sha256,created_at) values (?,?,?,?)`, d.ExecutionID, string(raw), hex.EncodeToString(digest[:]), now)
	return err
}

func (s *Server) supervisionSchedulerInput(ctx context.Context, executionID string) (json.RawMessage, string, error) {
	var raw, digest string
	if err := s.db.QueryRowContext(ctx, `select input_json,input_sha256 from supervision_scheduler_inputs where execution_id=?`, executionID).Scan(&raw, &digest); err != nil {
		return nil, "", err
	}
	actual := sha256.Sum256([]byte(raw))
	if len(raw) > maxSupervisionSchedulerInputBytes || hex.EncodeToString(actual[:]) != digest || !json.Valid([]byte(raw)) {
		return nil, "", errors.New("持久化调度资料校验失败")
	}
	return json.RawMessage(raw), digest, nil
}
