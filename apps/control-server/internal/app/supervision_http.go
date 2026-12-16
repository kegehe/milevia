package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/kegehe/milevia/apps/control-server/internal/targetexec"
)

type supervisionCapability struct {
	AgentID          string   `json:"agentId"`
	Name             string   `json:"name"`
	State            string   `json:"state"`
	Available        bool     `json:"available"`
	Reason           string   `json:"reason,omitempty"`
	Version          string   `json:"version,omitempty"`
	SupportsProfiles bool     `json:"supportsProfiles"`
	ReasoningEfforts []string `json:"reasoningEfforts"`
}

func (s *Server) registerSupervisionRoutes(r chi.Router) {
	r.Get("/api/projects/{projectID}/workspace-operations", s.workspaceGuardOperationsHTTP)
	r.Post("/api/projects/{projectID}/workspace-operations/{operationID}/reconcile", s.reconcileWorkspaceGuardOperationHTTP)
	r.Get("/api/runners/{runnerID}/supervision-profiles", s.supervisionProfileHandler(s.listAgentProfiles))
	r.Post("/api/runners/{runnerID}/supervision-profiles", s.createSupervisionProfileHTTP)
	r.Patch("/api/supervision-profiles/{profileID}", s.supervisionProfileHandler(s.updateAgentProfile))
	r.Post("/api/supervision-profiles/{profileID}/enable", s.supervisionProfileHandler(s.enableAgentProfile))
	r.Post("/api/supervision-profiles/{profileID}/disable", s.supervisionProfileHandler(s.disableAgentProfile))
	r.Post("/api/supervision-profile-revisions/{revisionID}/revoke", s.supervisionProfileHandler(s.revokeAgentProfileRevision))
	r.Get("/api/projects/{projectID}/supervision/capabilities", s.supervisionCapabilitiesHTTP)
	r.Get("/api/projects/{projectID}/supervision/ignores", s.supervisionIgnoresHTTP)
	r.Put("/api/projects/{projectID}/supervision/ignores", s.updateSupervisionIgnoresHTTP)
	r.Get("/api/projects/{projectID}/supervision", s.listSupervisionHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/projects/{projectID}/supervision", s.createSupervisionHTTP)
	r.Get("/api/supervision/{supervisionID}", s.supervisionDetailHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/supervision/{supervisionID}/start", s.startSupervisionHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/supervision/{supervisionID}/control", s.supervisionControlHTTP)
	r.With(s.supervisionRequestMiddleware).Put("/api/supervision/{supervisionID}/budget", s.supervisionBudgetHTTP)
	r.With(s.supervisionRequestMiddleware).Put("/api/supervision/{supervisionID}/roles", s.supervisionRolesHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/supervision/{supervisionID}/instructions", s.supervisionInstructionHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/supervision/{supervisionID}/questions/{questionID}/answer", s.supervisionAnswerHTTP)
	r.With(s.supervisionRequestMiddleware).Post("/api/supervision/{supervisionID}/manual-evidence", s.supervisionManualEvidenceHTTP)
	r.Get("/api/supervision/{supervisionID}/process", s.supervisionProcessHTTP)
	r.Get("/api/supervision/{supervisionID}/source", s.supervisionSourceHTTP)
	r.Get("/api/supervision/{supervisionID}/changes", s.supervisionChangesHTTP)
	r.Get("/api/supervision/{supervisionID}/artifacts/{executionID}/{asset}", s.supervisionArtifactHTTP)
	r.Delete("/api/supervision/{supervisionID}/artifacts", s.cleanSupervisionArtifactsHTTP)
	r.Delete("/api/supervision/{supervisionID}", s.deleteSupervisionHTTP)
}

func (s *Server) supervisionCapabilityForProject(ctx context.Context, project Project, agent string, probe bool) supervisionCapability {
	entry, known := agentByID(agent)
	c := supervisionCapability{AgentID: agent, Name: entry.Name, State: "adapter_pending", SupportsProfiles: entry.SupportsProfiles, ReasoningEfforts: supervisionReasoningOptions(agent)}
	if !known {
		c.State, c.Reason = "unknown_cli", "该 CLI 不在现有目录中"
		return c
	}
	target := s.supervisionProjectTarget(project)
	if target.State != "ready" {
		c.State, c.Reason = target.State, target.Reason
		return c
	}
	var info supervisionCLIInfo
	var err error
	if target.Local {
		var adapter supervisionCLIAdapter
		adapter, err = s.supervisionAdapter(agent)
		if err == nil {
			info, err = adapter.supervisionCLIInfo(ctx, probe)
		}
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
		defer cancel()
		var link *supervisionTargetLink
		link, err = s.connectSupervisionProjectTarget(probeCtx, project)
		if err == nil {
			var response targetexec.Response
			response, err = link.Call(probeCtx, targetexec.Request{ID: uuid.NewString(), Method: "capability", AgentID: agent, Parameters: mustJSON(map[string]bool{"probe": probe})})
			if err == nil && json.Unmarshal(response.Data, &info) != nil {
				err = targetexec.ErrProtocol
			}
			if err == nil && !supervisionTargetAbsolutePath(link.Artifact.OS, info.Path) {
				err = targetexec.ErrConflict
			}
		}
	}
	if err != nil {
		c.State, c.Reason = "capability_unavailable", redactAgentText(err.Error())
		if errors.Is(err, errSupervisionCLINotInstalled) {
			c.State = "not_installed"
		}
		return c
	}
	if info.AgentID != agent || info.Contract == "" || target.Local && !filepath.IsAbs(info.Path) || (probe && info.Version == "") {
		c.State, c.Reason = "capability_unavailable", "CLI 未返回与所选工具匹配的执行路径及协议"
		return c
	}
	if info.ValidationPending {
		c.Version, c.State, c.Reason = info.Version, "validation_pending", "受控适配代码已接入，真实账号下的权限及多任务验收尚未完成"
		return c
	}
	c.Version, c.Available, c.State = info.Version, true, "probe_required"
	if probe {
		c.State = "ready"
	}
	return c
}

func (s *Server) supervisionCapabilitiesHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	r = r.WithContext(ctx)
	project, err := s.getProjectByID(r.Context(), chi.URLParam(r, "projectID"))
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	// 忽略目录读取失败只降级这一项：能力接口是托管页的总入口，不能因为一张
	// 项目设置表读不到就让整页不可用。错误随响应回传，由编辑器展示。
	ignoredPaths, ignoredPathsDropped, loadErr := readSupervisionProjectIgnores(r.Context(), s.db, project.ID)
	ignoredPathsError := ""
	if loadErr != nil {
		ignoredPaths, ignoredPathsDropped, ignoredPathsError = []string{}, []string{}, redactAgentText(loadErr.Error())
	}
	agents := make([]supervisionCapability, 0, len(agentCatalogEntries))
	for _, entry := range agentCatalog() {
		agents = append(agents, s.supervisionCapabilityForProject(r.Context(), project, entry.ID, false))
	}
	profiles := []map[string]string{}
	destination, destinationErr := s.supervisionProfileDestinationTx(r.Context(), s.db, project)
	if destinationErr != nil && !errors.Is(destinationErr, sql.ErrNoRows) {
		writeSupervisionHTTPError(w, destinationErr)
		return
	}
	rows, err := s.db.QueryContext(r.Context(), `select p.id,p.name,p.agent_id,v.model from agent_profiles p join agent_profile_revisions v on v.id=p.current_revision_id left join supervision_profile_targets t on t.revision_id=v.id where p.runner_id=? and p.enabled=1 and v.state='active' and ((v.execution_mode='isolated' and ?=1) or (v.execution_mode='target_isolated' and t.target_id=?)) order by p.name,p.id`, s.supervisionProjectRoute(project).RunnerID, s.supervisionProjectRoute(project).local(), destination)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		var id, name, agent, model string
		if err = rows.Scan(&id, &name, &agent, &model); err != nil {
			break
		}
		profiles = append(profiles, map[string]string{"id": id, "name": name, "agentId": agent, "model": model})
	}
	if err == nil {
		err = rows.Err()
	}
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	preferences, err := s.readAppPreferences(r.Context(), s.db.QueryRowContext)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	target := s.supervisionProjectTarget(project)
	target.TargetID = destination
	writeJSON(w, http.StatusOK, map[string]any{"profiles": profiles, "agents": agents, "target": target, "defaultAgentId": preferences.DefaultAgentID, "defaultBudget": defaultSupervisionBudget(), "ignoredPaths": ignoredPaths, "ignoredPathsDropped": ignoredPathsDropped, "ignoredPathsError": ignoredPathsError, "browser": "按需核对项目目标环境的Playwright、Chromium及独立测试服务", "maxTasks": 500})
}

func writeSupervisionHTTPError(w http.ResponseWriter, err error) {
	status := http.StatusConflict
	if errors.Is(err, sql.ErrNoRows) {
		status = http.StatusNotFound
	}
	if errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusRequestTimeout
	}
	writeError(w, status, err)
}

func (s *Server) listSupervisionHTTP(w http.ResponseWriter, r *http.Request) {
	const active = `state not in ('draft','stopped','completed','completed_with_issues','failed') or ` + supervisionSessionWorkspaceHeld
	const history = `order by created_at desc,id desc limit 100`
	projectID := chi.URLParam(r, "projectID")
	params := r.URL.Query()
	before, beforeAt := params.Get("before"), params.Get("beforeAt")
	query := `select ` + supervisionSessionColumns + ` from supervision_sessions where project_id=? and not (` + active + `)`
	args := []any{projectID}
	if beforeAt != "" {
		createdAt, err := time.Parse(time.RFC3339Nano, beforeAt)
		if before == "" || err != nil {
			writeError(w, http.StatusBadRequest, errors.New("无效的托管会话游标"))
			return
		}
		// Keep paging even if the row at the page boundary was deleted.
		query += ` and (created_at,id)<(?,?) ` + history
		args = append(args, createdAt.UTC(), before)
	} else if before == "" {
		// Keep the active session visible regardless of how many drafts and
		// completed sessions were created after it.
		query = `select ` + supervisionSessionColumns + ` from supervision_sessions where project_id=? and (` + active + ` or id in (select id from supervision_sessions where project_id=? and not (` + active + `) ` + history + `)) order by (` + active + `) desc,created_at desc,id desc`
		args = append(args, projectID)
	} else {
		query += ` and (created_at,id)<(select created_at,id from supervision_sessions where project_id=? and id=?) ` + history
		args = append(args, projectID, before)
	}
	rows, err := s.db.QueryContext(r.Context(), query, args...)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	defer rows.Close()
	out := []supervisionSession{}
	for rows.Next() {
		ss, err := scanSupervisionSession(rows)
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
		out = append(out, ss)
	}
	if err := rows.Err(); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) createSupervisionHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Roles            supervisionRoleConfigs `json:"roles"`
		TaskIDs          []string               `json:"taskIds"`
		SchedulerAgentID string                 `json:"schedulerAgentId"`
		Budget           *supervisionBudget     `json:"budget"`
	}
	if !decode(w, r, &input) {
		return
	}
	budget := defaultSupervisionBudget()
	if input.Budget != nil {
		budget = *input.Budget
	}
	if input.SchedulerAgentID == "" {
		preferences, err := s.readAppPreferences(r.Context(), s.db.QueryRowContext)
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
		input.SchedulerAgentID = preferences.DefaultAgentID
	}
	ss, err := s.createSupervisionDraft(r.Context(), chi.URLParam(r, "projectID"), input.TaskIDs, input.SchedulerAgentID, budget, input.Roles)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ss)
}

func (s *Server) startSupervisionHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateVersion int64 `json:"stateVersion"`
	}
	if !decode(w, r, &input) {
		return
	}
	id := chi.URLParam(r, "supervisionID")
	ss, replay, err := s.loadSupervisionRequestSession(r.Context(), id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	if replay {
		w.Header().Set("Idempotency-Replayed", "true")
		writeJSON(w, http.StatusAccepted, ss)
		return
	}
	if ss.State != "draft" || ss.StateVersion != input.StateVersion {
		writeSupervisionHTTPError(w, errSupervisionState)
		return
	}
	project, err := s.getProjectByID(r.Context(), ss.ProjectID)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	checked := map[string]bool{}
	for _, role := range []string{"scheduler", "implementation", "review"} {
		agentID := ss.roleConfig(role).AgentID
		if checked[agentID] {
			continue
		}
		checked[agentID] = true
		capability := s.supervisionCapabilityForProject(r.Context(), project, agentID, true)
		if !capability.Available {
			writeSupervisionHTTPError(w, errors.New(role+": "+capability.Reason))
			return
		}
	}
	if err := s.startSupervisionSession(r.Context(), id, input.StateVersion, time.Now().UTC()); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	s.wakeSupervisionWorker(id)
	ss, err = loadSupervisionSession(r.Context(), s.db, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ss)
}

func (s *Server) supervisionControlHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateVersion int64  `json:"stateVersion"`
		Action       string `json:"action"`
		AcceptDrift  bool   `json:"acceptDrift"`
	}
	if !decode(w, r, &input) {
		return
	}
	id := chi.URLParam(r, "supervisionID")
	var err error
	if input.Action == "resume" {
		err = s.resumeSupervisionSession(r.Context(), id, input.StateVersion, input.AcceptDrift, false)
	} else {
		err = s.requestSupervisionControl(r.Context(), id, input.StateVersion, input.Action, time.Now().UTC())
		if err == nil {
			settleErr := s.settleSupervisionControl(r.Context(), id, time.Now().UTC())
			if !errors.Is(settleErr, errWorkspaceNotQuiescent) && !errors.Is(settleErr, errSupervisionState) {
				err = settleErr
			}
		}
	}
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	s.wakeSupervisionWorker(id)
	ss, err := loadSupervisionSession(r.Context(), s.db, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, ss)
}

func (s *Server) supervisionBudgetHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateVersion int64             `json:"stateVersion"`
		Budget       supervisionBudget `json:"budget"`
	}
	if !decode(w, r, &input) {
		return
	}
	if err := s.updateSupervisionBudget(r.Context(), chi.URLParam(r, "supervisionID"), input.StateVersion, input.Budget, time.Now().UTC()); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) supervisionInstructionHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateVersion int64  `json:"stateVersion"`
		TaskID       string `json:"taskId"`
		Content      string `json:"content"`
		Immediate    bool   `json:"immediate"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !supervisionTextValid(input.Content, 16000) {
		writeError(w, http.StatusBadRequest, errors.New("补充要求不能为空或超过16000字节"))
		return
	}
	id := chi.URLParam(r, "supervisionID")
	err := s.withSupervisionRequestTx(r.Context(), id, time.Now().UTC(), func(tx *sql.Tx, _ map[string]WorkspaceAdmission, ss *supervisionSession) error {
		if err := requireSupervisionVersion(ss, input.StateVersion); err != nil {
			return err
		}
		if supervisionTerminal(ss.State) || ss.Control == "stop" {
			return errSupervisionState
		}
		if input.TaskID != "" {
			var selected bool
			if err := tx.QueryRowContext(r.Context(), `select exists(select 1 from supervision_tasks where session_id=? and task_id=?)`, id, input.TaskID).Scan(&selected); err != nil {
				return err
			}
			if !selected {
				return errors.New("任务不属于本次托管")
			}
		}
		if _, err := tx.ExecContext(r.Context(), `insert into supervision_amendments(id,session_id,task_id,content,state,created_at) values (?,?,?,?,'pending',?)`, uuid.NewString(), id, input.TaskID, input.Content, time.Now().UTC()); err != nil {
			return err
		}
		if input.Immediate && ss.Control == "" && (ss.State == "running" || ss.State == "finalizing") {
			ss.State, ss.Control, ss.Reason = "pausing", "pause", "amendment_interrupt"
			ss.StateVersion++
		}
		return appendSupervisionEventTx(r.Context(), tx, ss, "instructions.received", map[string]any{"taskId": input.TaskID, "content": input.Content, "immediate": input.Immediate}, time.Now().UTC())
	})
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	s.wakeSupervisionWorker(id)
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (s *Server) supervisionAnswerHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Answer string `json:"answer"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !supervisionTextValid(input.Answer, 16000) {
		writeError(w, http.StatusBadRequest, errors.New("回答不能为空或超限"))
		return
	}
	id := chi.URLParam(r, "supervisionID")
	err := s.withSupervisionRequestTx(r.Context(), id, time.Now().UTC(), func(tx *sql.Tx, _ map[string]WorkspaceAdmission, ss *supervisionSession) error {
		var taskID, question, answer, snapshot string
		var expired bool
		var answered sql.NullTime
		if err := tx.QueryRowContext(r.Context(), `select task_id,question,answer,answered_at,requirements_snapshot,expired from supervision_questions where id=? and session_id=?`, chi.URLParam(r, "questionID"), id).Scan(&taskID, &question, &answer, &answered, &snapshot, &expired); err != nil {
			return err
		}
		if answered.Valid {
			if answer == input.Answer {
				return nil
			}
			return errors.New("问题已经回答，不能覆盖历史")
		}
		current, err := supervisionQuestionRequirementsTx(r.Context(), tx, id, taskID)
		if err != nil {
			return err
		}
		var pending bool
		if err := tx.QueryRowContext(r.Context(), `select exists(select 1 from supervision_amendments where session_id=? and state='pending' and (task_id='' or ?='' or task_id=?))`, id, taskID, taskID).Scan(&pending); err != nil {
			return err
		}
		stale := expired || pending || (snapshot != "" && snapshot != current) || supervisionTerminal(ss.State) || ss.Control == "stop"
		if stale {
			now := time.Now().UTC()
			if _, err := tx.ExecContext(r.Context(), `update supervision_questions set answer=?,answered_at=?,expired=1 where id=? and session_id=?`, input.Answer, now, chi.URLParam(r, "questionID"), id); err != nil {
				return err
			}
			return appendSupervisionEventTx(r.Context(), tx, ss, "question.late_answer", map[string]string{"questionId": chi.URLParam(r, "questionID"), "taskId": taskID, "answer": input.Answer}, now)
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(r.Context(), `update supervision_questions set answer=?,answered_at=? where id=?;insert into supervision_amendments(id,session_id,task_id,content,state,created_at) values (?,?,?,?,'pending',?)`, input.Answer, now, chi.URLParam(r, "questionID"), uuid.NewString(), id, taskID, "问题："+question+"\n用户回答："+input.Answer, now); err != nil {
			return err
		}
		ss.StateVersion++
		if ss.Control == "" && ss.RecoveryState == "ready" && ss.State == "needs_input" && ss.Reason == "user_question" {
			ss.State, ss.Reason = "running", ""
			ss.ClockAt = &now
		}
		return appendSupervisionEventTx(r.Context(), tx, ss, "question.answered", map[string]string{"questionId": chi.URLParam(r, "questionID"), "taskId": taskID, "answer": input.Answer}, now)
	})
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	s.wakeSupervisionWorker(id)
	s.writeSupervisionAnswerReceipt(w, r, id)
}

func (s *Server) writeSupervisionAnswerReceipt(w http.ResponseWriter, r *http.Request, sessionID string) {
	var late bool
	// Answered rows are immutable. Read the same outcome for the original
	// request, concurrent duplicates, and later request replays.
	err := s.db.QueryRowContext(r.Context(), `select expired from supervision_questions where session_id=? and id=? and answered_at is not null`, sessionID, chi.URLParam(r, "questionID")).Scan(&late)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true, "late": late})
}

func (s *Server) supervisionDetailHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "supervisionID")
	query := r.URL.Query()
	taskFilter := query.Get("taskId")
	pageView := query.Get("view") == "page"
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	defer tx.Rollback()
	ss, err := loadSupervisionSession(ctx, tx, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	plans, err := loadSupervisionPlansTx(ctx, tx, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	tasks := []map[string]any{}
	rows, err := tx.QueryContext(ctx, `select task_id,phase,requirements_revision,plan_revision,evidence_freshness,implementation_started,fix_rounds,task_snapshot from supervision_tasks where session_id=? order by position`, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		var taskID, phase, freshness, raw string
		var req, plan, fixes int
		var started bool
		if err := rows.Scan(&taskID, &phase, &req, &plan, &freshness, &started, &fixes, &raw); err != nil {
			rows.Close()
			writeSupervisionHTTPError(w, err)
			return
		}
		if pageView && taskFilter == "" {
			taskFilter = taskID
		}
		tasks = append(tasks, map[string]any{"taskId": taskID, "phase": phase, "requirementsRevision": req, "planRevision": plan, "evidenceFreshness": freshness, "implementationStarted": started, "fixRounds": fixes, "taskSnapshot": json.RawMessage(raw)})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	evidence, err := supervisionEvidenceTx(ctx, tx, id, taskFilter)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	jobPayload := "spec,result"
	jobFilter := ""
	jobArgs := []any{id}
	if pageView {
		// The page uses job metadata for the focused task's diagnostic.
		// Complete file edit bodies remain in the full detail and process APIs.
		jobPayload = "'{}','{}'"
		jobFilter = " and task_id=?"
		jobArgs = append(jobArgs, taskFilter)
	}
	jobs := []supervisionRoleJob{}
	rows, err = tx.QueryContext(ctx, `select execution_id,task_id,kind,requirements_revision,plan_revision,input_revision,output_revision,`+jobPayload+`,state,error,created_at
		from supervision_role_jobs where session_id=?`+jobFilter+` order by created_at desc,execution_id desc limit 101`, jobArgs...)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		var job supervisionRoleJob
		var spec, result string
		if err := rows.Scan(&job.ExecutionID, &job.TaskID, &job.Kind, &job.RequirementsRevision, &job.PlanRevision, &job.InputRevision, &job.OutputRevision, &spec, &result, &job.State, &job.Error, &job.CreatedAt); err != nil {
			rows.Close()
			writeSupervisionHTTPError(w, err)
			return
		}
		job.Spec, job.Result = json.RawMessage(spec), json.RawMessage(result)
		jobs = append(jobs, job)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	jobsTruncated := len(jobs) > 100
	if jobsTruncated {
		jobs = jobs[:100]
	}
	// 证据取满 100 条时再问一次是否还有：只按条数判断会把“正好 100 条”误报成截断。
	evidenceTruncated := false
	if len(evidence) == 100 {
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from (select 1 from supervision_evidence where session_id=? and (?='' or task_id=?) order by rowid desc limit 1 offset 100))`, id, taskFilter, taskFilter).Scan(&evidenceTruncated); err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
	}
	questions := []map[string]any{}
	rows, err = tx.QueryContext(ctx, `select id,task_id,question,answer,created_at,answered_at,expired from supervision_questions where session_id=? order by created_at,id`, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		var questionID, taskID, question, answer string
		var expired bool
		var created time.Time
		var answered sql.NullTime
		if err := rows.Scan(&questionID, &taskID, &question, &answer, &created, &answered, &expired); err != nil {
			rows.Close()
			writeSupervisionHTTPError(w, err)
			return
		}
		questions = append(questions, map[string]any{"id": questionID, "taskId": taskID, "question": question, "answer": answer, "createdAt": created, "answered": answered.Valid, "expired": expired})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	events := []supervisionEvent{}
	eventFilter := ""
	if pageView {
		eventFilter = " and type in ('task.disposition','session.completed','session.completed_with_issues','session.failed','session.stopped')"
	}
	rows, err = tx.QueryContext(ctx, `select seq,type,payload,created_at from supervision_events where session_id=?`+eventFilter+` order by seq desc limit 150`, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		e := supervisionEvent{SessionID: id}
		var raw string
		if err := rows.Scan(&e.Seq, &e.Type, &raw, &e.CreatedAt); err != nil {
			rows.Close()
			writeSupervisionHTTPError(w, err)
			return
		}
		e.Payload = json.RawMessage(raw)
		events = append(events, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	pc, contextErr := loadSupervisionProjectContext(ctx, tx, id, "current")
	if contextErr != nil && !errors.Is(contextErr, sql.ErrNoRows) {
		writeSupervisionHTTPError(w, contextErr)
		return
	}
	artifacts := []map[string]any{}
	rows, err = tx.QueryContext(ctx, `select execution_id,asset,size,sha256,state from supervision_artifacts where session_id=? order by execution_id,asset`, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	for rows.Next() {
		var execution, asset, hash, state string
		var size int64
		if err := rows.Scan(&execution, &asset, &size, &hash, &state); err != nil {
			rows.Close()
			writeSupervisionHTTPError(w, err)
			return
		}
		artifacts = append(artifacts, map[string]any{"executionId": execution, "asset": asset, "size": size, "sha256": hash, "state": state})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	stored, err := supervisionStoredBytes(r.Context(), tx, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	diskFree, diskErr := supervisionDiskFree(s.checkpointStorageRoot())
	reserved, err := supervisionReservedBytes(r.Context(), tx, id)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	wait, err := loadSupervisionWait(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	progress, err := supervisionProgressTx(ctx, tx, ss, wait)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	protection, err := supervisionProtectionViewTx(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	schedulerError, err := supervisionSchedulerDiagnostic(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	captureError, err := supervisionCaptureError(ctx, tx, ss)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	result, err := supervisionResultTx(ctx, tx, ss, false)
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	var projectContext any
	if contextErr == nil {
		projectContext = map[string]any{"id": pc.ID, "revisionId": pc.RevisionID, "rulesHash": pc.RulesHash, "rules": pc.Rules, "entries": len(pc.Manifest.Entries), "ignored": supervisionBaselineIgnores(pc.Manifest.Ignored), "overBudget": supervisionOverBudgetPaths(pc.Manifest)}
	}
	storage := map[string]any{"reservedBytes": reserved, "bytes": stored, "limitBytes": ss.Budget.storageLimit(), "diskReserveBytes": supervisionDiskReserve, "accounting": "logical_payload"}
	if diskErr == nil {
		storage["diskFreeBytes"] = diskFree
	}
	// serverTime 让页面用服务端时钟给 progress 里的时间戳做差：手机端或局域网页面
	// 的本地时钟可能偏差几分钟，直接相减会把健康回合显示成“长时间没有输出”。
	response := map[string]any{"progress": progress, "serverTime": time.Now().UTC(), "protection": protection, "wait": wait, "storage": storage, "session": ss, "tasks": tasks, "plans": plans, "jobs": jobs, "evidence": evidence, "questions": questions, "events": events, "projectContext": projectContext, "artifacts": artifacts, "evidenceTruncated": evidenceTruncated, "jobsTruncated": jobsTruncated, "eventsTruncated": len(events) == 150 && events[len(events)-1].Seq > 1}
	if result != nil {
		response["result"] = result
	}
	if schedulerError != "" {
		response["schedulerError"] = schedulerError
	}
	if captureError != "" {
		response["captureError"] = captureError
	}
	writeJSON(w, http.StatusOK, response)
}

func supervisionSchedulerDiagnostic(ctx context.Context, tx *sql.Tx, ss supervisionSession) (string, error) {
	if ss.State != "needs_input" {
		return "", nil
	}
	switch ss.Reason {
	case "scheduler_execution_failed", "scheduler_start_failed", "invalid_scheduler_output", "no_progress":
		message, _, err := latestSupervisionSchedulerFailure(ctx, tx, ss.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return redactAgentText(message), err
	default:
		return "", nil
	}
}

func supervisionCaptureError(ctx context.Context, q sqlQueryer, ss supervisionSession) (string, error) {
	if ss.Reason != "workspace_capture_failed" {
		return "", nil
	}
	var message string
	err := q.QueryRowContext(ctx, `select coalesce(json_extract(payload,'$.error'),'') from supervision_events where session_id=? and type='context.capture_failed' order by seq desc limit 1`, ss.ID).Scan(&message)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return message, err
}

func (s *Server) supervisionProcessHTTP(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "supervisionID")
	if _, err := loadSupervisionSession(r.Context(), s.db, id); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	query := r.URL.Query()
	var afterMessage, afterEvent, beforeMessage, beforeEvent int64
	for name, cursor := range map[string]*int64{"afterMessage": &afterMessage, "afterEvent": &afterEvent, "beforeMessage": &beforeMessage, "beforeEvent": &beforeEvent} {
		if value := query.Get(name); value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				writeError(w, http.StatusBadRequest, errors.New("无效的过程游标"))
				return
			}
			*cursor = n
		}
	}
	messages := []map[string]any{}
	events := []map[string]any{}
	// tail=1 用于页面首次加载：从最新一条往回取一页。正序游标只能拿到最早的消息，
	// 长会话首屏会变成“从历史开头回放”，用户要等好几轮轮询才看到正在发生的事。
	// beforeMessage/beforeEvent 用于向更早的历史翻页，与 tail 互斥。
	older := beforeMessage > 0 || beforeEvent > 0
	tail := query.Get("tail") == "1" && !older
	outputOnly := query.Get("outputOnly") == "1"
	compact := outputOnly && query.Get("compact") == "1"
	messageLimit, eventLimit := 100, 200
	if compact {
		messageLimit, eventLimit = 20, 40
	}
	order := "asc"
	if tail || older {
		order = "desc"
	}
	var messageMin, messageMax int64
	messageFilter := ""
	if outputOnly {
		// 对话页不展示调度观察和测试观察这两类巨型内部提示（前端本来就会丢弃）；
		// 首屏内联返回会让单次响应膨胀到近 10MB。其它 user 消息由下方裁成
		// job.spec.instruction，页面只需要任务指令本身。
		messageFilter = ` and not (m.role='user' and l.role in ('scheduler','test'))`
	}
	if !older || beforeMessage > 0 {
		var rows *sql.Rows
		var err error
		if older {
			rows, err = s.db.QueryContext(r.Context(), `select m.rowid,m.id,m.run_id,m.role,m.content,m.created_at,l.role,l.task_id,l.conversation_id from messages m join supervision_run_links l on l.run_id=m.run_id where l.session_id=? and m.rowid<?`+messageFilter+` order by m.rowid desc limit ?`, id, beforeMessage, messageLimit)
		} else {
			rows, err = s.db.QueryContext(r.Context(), `select m.rowid,m.id,m.run_id,m.role,m.content,m.created_at,l.role,l.task_id,l.conversation_id from messages m join supervision_run_links l on l.run_id=m.run_id where l.session_id=? and m.rowid>?`+messageFilter+` order by m.rowid `+order+` limit ?`, id, afterMessage, messageLimit)
		}
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
		for rows.Next() {
			var cursor int64
			var messageID, runID, role, content, agentRole, taskID, conversationID string
			var created time.Time
			if err := rows.Scan(&cursor, &messageID, &runID, &role, &content, &created, &agentRole, &taskID, &conversationID); err != nil {
				rows.Close()
				writeSupervisionHTTPError(w, err)
				return
			}
			if outputOnly && role == "user" {
				content = compactSupervisionProcessUserMessage(content)
			}
			if compact {
				content = compactSupervisionProcessMessage(content, role)
			} else if outputOnly && role == "assistant" && agentRole == "implementation" {
				content = compactSupervisionImplementationMessage(content)
			}
			messages = append(messages, map[string]any{"cursor": cursor, "id": messageID, "runId": runID, "role": role, "content": content, "createdAt": created, "agentRole": agentRole, "taskId": taskID, "conversationId": conversationID})
			if messageMin == 0 || cursor < messageMin {
				messageMin = cursor
			}
			if cursor > messageMax {
				messageMax = cursor
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
	}
	// 先记下当前最大事件 rowid 再查首屏事件：此后新增的事件 rowid 只会更大，
	// 下一轮 forward 轮询不会漏掉夹在两次查询之间写入的事件。
	var tailEventWatermark int64
	if tail {
		if err := s.db.QueryRowContext(r.Context(), `select coalesce(max(e.rowid),0) from events e join supervision_run_links l on l.run_id=e.run_id where l.session_id=?`, id).Scan(&tailEventWatermark); err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
	}
	eventFilter := ` and e.type<>'assistant.message'`
	if outputOnly && (tail || older) {
		// 先过滤再截断：否则最新一页可能全被无关事件占满，较早的验收输出被 limit 丢掉。
		eventFilter = ` and (e.type='verification.output' or e.type='supervision.progress')`
	}
	eventRowsRead := 0
	eventWatermark := afterEvent
	var eventMin int64
	if !older || beforeEvent > 0 {
		eventWhere := `l.session_id=? and e.rowid>?`
		eventCursor := afterEvent
		if older {
			eventWhere = `l.session_id=? and e.rowid<?`
			eventCursor = beforeEvent
		}
		args := []any{id, eventCursor}
		if tail {
			eventWhere += ` and e.rowid<=?`
			args = append(args, tailEventWatermark)
		}
		rows, err := s.db.QueryContext(r.Context(), `select e.rowid,e.id,e.run_id,e.type,e.payload,e.created_at,l.role,l.task_id from events e join supervision_run_links l on l.run_id=e.run_id where `+eventWhere+eventFilter+` order by e.rowid `+order+` limit ?`, append(args, eventLimit)...)
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
		for rows.Next() {
			var cursor int64
			var eventID, runID, kind, payload, role, taskID string
			var created time.Time
			if err := rows.Scan(&cursor, &eventID, &runID, &kind, &payload, &created, &role, &taskID); err != nil {
				rows.Close()
				writeSupervisionHTTPError(w, err)
				return
			}
			eventRowsRead++
			if cursor > eventWatermark {
				eventWatermark = cursor
			}
			if eventMin == 0 || cursor < eventMin {
				eventMin = cursor
			}
			if outputOnly && kind != "verification.output" && kind != "supervision.progress" {
				continue
			}
			if compact && kind == "verification.output" {
				var output map[string]string
				if json.Unmarshal([]byte(payload), &output) != nil {
					continue
				}
				payload = string(mustJSON(map[string]string{"text": supervisionProcessPreview(output["text"]), "stream": output["stream"]}))
			}
			events = append(events, map[string]any{"cursor": cursor, "id": eventID, "runId": runID, "type": kind, "payload": json.RawMessage(payload), "createdAt": created, "agentRole": role, "taskId": taskID})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			writeSupervisionHTTPError(w, err)
			return
		}
	}
	hasMore := !older && !tail && (len(messages) == messageLimit || eventRowsRead == eventLimit)
	hasOlder := false
	if tail || older {
		if (!older || beforeMessage > 0) && len(messages) == messageLimit {
			hasOlder = true
		}
		if (!older || beforeEvent > 0) && eventRowsRead == eventLimit {
			hasOlder = true
		}
		// 倒序取回后再正序交给页面。
		reverseSupervisionProcess(messages)
		reverseSupervisionProcess(events)
	}
	if tail || !older {
		if messageMax > 0 {
			afterMessage = messageMax
		}
	}
	if tail {
		// 首屏游标指向查询前已存在的最大事件 rowid：后续轮询接着追新事件，而不是重放历史。
		afterEvent = tailEventWatermark
	} else if !older {
		afterEvent = eventWatermark
	}
	beforeMessageOut := messageMin
	if older && messageMin == 0 {
		beforeMessageOut = beforeMessage
	}
	beforeEventOut := eventMin
	if older && eventMin == 0 {
		beforeEventOut = beforeEvent
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages, "events": events, "afterMessage": afterMessage, "afterEvent": afterEvent, "hasMore": hasMore, "beforeMessage": beforeMessageOut, "beforeEvent": beforeEventOut, "hasOlder": hasOlder})
}

func supervisionProcessPreview(value string) string {
	const limit = 768
	if len(value) <= limit {
		return value
	}
	return supervisionTextPrefix(value, limit-len("…")) + "…"
}

func supervisionProcessMessageJSON(content string) string {
	text := strings.TrimSpace(content)
	if strings.HasPrefix(text, "```") {
		if header, body, ok := strings.Cut(text, "\n"); ok && strings.HasSuffix(body, "\n```") {
			header = strings.TrimSpace(header)
			if header == "```" || strings.EqualFold(header, "```json") {
				return strings.TrimSpace(strings.TrimSuffix(body, "```"))
			}
		}
	}
	return text
}

func compactSupervisionImplementationMessage(content string) string {
	// 过程页展示实施摘要与文件路径，完整正文和替换内容可从原始记录读取。
	var payload map[string]json.RawMessage
	if json.Unmarshal([]byte(supervisionProcessMessageJSON(content)), &payload) != nil {
		return content
	}
	var edits []struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(payload["edits"], &edits) != nil || len(edits) == 0 {
		return content
	}
	for _, edit := range edits {
		if strings.TrimSpace(edit.Path) == "" {
			return content
		}
	}
	payload["edits"] = mustJSON(edits)
	return string(mustJSON(payload))
}

func compactSupervisionProcessMessage(content, role string) string {
	var payload struct {
		Summary string `json:"summary"`
		Reason  string `json:"reason"`
		Verdict string `json:"verdict"`
		Job     struct {
			Spec struct {
				Instruction string `json:"instruction"`
			} `json:"spec"`
		} `json:"job"`
	}
	if json.Unmarshal([]byte(supervisionProcessMessageJSON(content)), &payload) == nil {
		if role == "user" && payload.Job.Spec.Instruction != "" {
			return supervisionProcessPreview(payload.Job.Spec.Instruction)
		}
		if role == "assistant" {
			summary := payload.Summary
			if summary == "" {
				summary = payload.Reason
			}
			if payload.Verdict == "pass" {
				summary = "Agent 审查结论 · 通过\n" + summary
			}
			if payload.Verdict == "fail" {
				summary = "Agent 审查结论 · 未通过\n" + summary
			}
			if strings.TrimSpace(summary) != "" {
				return supervisionProcessPreview(strings.TrimSpace(summary))
			}
		}
	}
	return supervisionProcessPreview(content)
}

func reverseSupervisionProcess(entries []map[string]any) {
	for left, right := 0, len(entries)-1; left < right; left, right = left+1, right-1 {
		entries[left], entries[right] = entries[right], entries[left]
	}
}

// compactSupervisionProcessUserMessage 把角色会话里的 user 观察包裁成页面实际需要的
// 任务指令（job.spec.instruction）；观察里的源码、证据等大字段只在角色执行时有意义。
func compactSupervisionProcessUserMessage(content string) string {
	var payload struct {
		Job *struct {
			Spec *struct {
				Instruction string `json:"instruction"`
			} `json:"spec"`
		} `json:"job"`
	}
	if json.Unmarshal([]byte(content), &payload) != nil || payload.Job == nil || payload.Job.Spec == nil || payload.Job.Spec.Instruction == "" {
		return content
	}
	raw, err := json.Marshal(map[string]any{"job": map[string]any{"spec": map[string]any{"instruction": payload.Job.Spec.Instruction}}})
	if err != nil {
		return content
	}
	return string(raw)
}

func (s *Server) supervisionSourceHTTP(w http.ResponseWriter, r *http.Request) {
	data, err := s.supervisionRevisionContent(r.Context(), chi.URLParam(r, "supervisionID"), r.URL.Query().Get("revisionId"), r.URL.Query().Get("path"))
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) supervisionArtifactHTTP(w http.ResponseWriter, r *http.Request) {
	asset := chi.URLParam(r, "asset")
	if asset != "screenshot.png" && asset != "report.json" {
		writeError(w, http.StatusNotFound, errors.New("产物不存在"))
		return
	}
	var authorized bool
	if err := s.db.QueryRowContext(r.Context(), `select exists(select 1 from supervision_role_jobs where execution_id=? and session_id=? and kind='verification')`, chi.URLParam(r, "executionID"), chi.URLParam(r, "supervisionID")).Scan(&authorized); err != nil || !authorized {
		writeError(w, http.StatusNotFound, errors.New("产物不存在"))
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	var hash, state string
	if err := s.db.QueryRowContext(r.Context(), `select sha256,state from supervision_artifacts where execution_id=? and session_id=? and asset=?`, chi.URLParam(r, "executionID"), chi.URLParam(r, "supervisionID"), asset).Scan(&hash, &state); err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	if state == "cleaned" {
		writeError(w, http.StatusGone, errors.New("原始产物已清理，结构化结果与哈希仍保留"))
		return
	}
	data, err := os.ReadFile(filepath.Join(s.checkpointStorageRoot(), "supervision", "artifacts", chi.URLParam(r, "executionID"), asset))
	if err != nil || len(data) > 20<<20 || supervisionSHA256(data) != hash {
		writeError(w, http.StatusConflict, errors.New("原始产物缺失或完整性校验失败"))
		return
	}
	if asset == "screenshot.png" {
		w.Header().Set("Content-Type", "image/png")
	} else {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(data)
}

func (s *Server) supervisionManualEvidenceHTTP(w http.ResponseWriter, r *http.Request) {
	var input struct {
		StateVersion int64  `json:"stateVersion"`
		TaskID       string `json:"taskId"`
		PointID      string `json:"pointId"`
		Note         string `json:"note"`
		Passed       bool   `json:"passed"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !supervisionTextValid(input.Note, 8000) {
		writeError(w, http.StatusBadRequest, errors.New("人工验证需要记录实际操作与结果"))
		return
	}
	id := chi.URLParam(r, "supervisionID")
	err := s.withSupervisionRequestTx(r.Context(), id, time.Now().UTC(), func(tx *sql.Tx, _ map[string]WorkspaceAdmission, ss *supervisionSession) error {
		if err := requireSupervisionVersion(ss, input.StateVersion); err != nil {
			return err
		}
		if supervisionTerminal(ss.State) || ss.Control == "stop" {
			return errSupervisionState
		}
		if err := supervisionRunsQuiescentTx(r.Context(), tx, id); err != nil {
			return err
		}
		pc, err := loadSupervisionProjectContext(r.Context(), tx, id, "current")
		if err != nil {
			return err
		}
		p, err := supervisionTaskPlanTx(r.Context(), tx, id, input.TaskID)
		if err != nil {
			return err
		}
		valid := false
		for _, point := range p.Plan.Acceptance {
			if point.ID == input.PointID && point.Kind == "manual" {
				valid = true
			}
		}
		if !valid {
			return errors.New("只允许对当前计划的人工验收点提供人工记录")
		}
		var execution string
		if err := tx.QueryRowContext(r.Context(), `select execution_id from supervision_role_jobs where session_id=? and task_id=? order by created_at desc limit 1`, id, input.TaskID).Scan(&execution); err != nil {
			return err
		}
		raw := mustJSON(map[string]any{"pointId": input.PointID, "note": input.Note, "actor": "authenticated_user", "passed": input.Passed})
		if _, err := tx.ExecContext(r.Context(), `insert into supervision_evidence(id,session_id,task_id,execution_id,kind,revision_id,requirements_revision,plan_revision,passed,details,created_at) values (?,?,?,?,'manual',?,?,?,?,?,?)`, uuid.NewString(), id, input.TaskID, execution, pc.RevisionID, p.RequirementsRevision, p.Revision, input.Passed, string(raw), time.Now().UTC()); err != nil {
			return err
		}
		ss.StateVersion++
		return appendSupervisionEventTx(r.Context(), tx, ss, "evidence.manual", raw, time.Now().UTC())
	})
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
}

func (s *Server) supervisionChangesHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := chi.URLParam(r, "supervisionID")
	baseline, err := loadSupervisionProjectContext(ctx, s.db, id, "baseline")
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	current, err := loadSupervisionProjectContext(ctx, s.db, id, "current")
	if err != nil {
		writeSupervisionHTTPError(w, err)
		return
	}
	before := map[string]supervisionSnapshotEntry{}
	after := map[string]supervisionSnapshotEntry{}
	for _, entry := range baseline.Manifest.Entries {
		if entry.Kind == "file" {
			before[entry.Path] = entry
		}
	}
	for _, entry := range current.Manifest.Entries {
		if entry.Kind == "file" {
			after[entry.Path] = entry
		}
	}
	paths := map[string]bool{}
	for name := range before {
		paths[name] = true
	}
	for name := range after {
		paths[name] = true
	}
	changes := []map[string]any{}
	for name := range paths {
		a, b := before[name], after[name]
		if a.SHA256 == b.SHA256 {
			continue
		}
		changes = append(changes, map[string]any{"path": name, "beforeSha256": a.SHA256, "afterSha256": b.SHA256, "readable": a.Gap == "" && b.Gap == "", "beforeSize": a.Size, "afterSize": b.Size})
	}
	writeJSON(w, http.StatusOK, map[string]any{"baselineRevisionId": baseline.RevisionID, "currentRevisionId": current.RevisionID, "changes": changes})
}
