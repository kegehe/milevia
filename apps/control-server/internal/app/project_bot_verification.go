package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type projectBotCheckCommand struct {
	Program    string   `json:"program"`
	Args       []string `json:"args"`
	Directory  string   `json:"directory,omitempty"`
	Regression *bool    `json:"-"`
	MediaPath  string   `json:"-"`
	inherited  bool
}

func (c projectBotCheckCommand) normalized() projectBotCheckCommand {
	if c.Directory == "." {
		c.Directory = ""
	}
	return c
}

func (c projectBotCheckCommand) key() string {
	raw, _ := json.Marshal(c.normalized())
	return string(raw)
}

// Older receipts may spell the candidate root as either an omitted directory or ".".
func projectBotSameCheckCommand(left, right string) string {
	return fmt.Sprintf(`json_extract(%[1]s,'$.program')=json_extract(%[2]s,'$.program')
and json_extract(%[1]s,'$.args') is json_extract(%[2]s,'$.args')
and coalesce(nullif(json_extract(%[1]s,'$.directory'),'.'),'')=coalesce(nullif(json_extract(%[2]s,'$.directory'),'.'),'')`, left, right)
}

// Preserve the full log and normalize the sandbox name only for comparisons.
func projectBotReviewOutputSQL(alias string) string {
	return fmt.Sprintf("replace(%[1]s.output,'%[2]s'||%[1]s.id,'<验证副本>')", alias, projectBotVerificationDirectoryPrefix)
}

var (
	projectBotNodeTimingLine = regexp.MustCompile(`(?m)^([ \t]*[#ℹ][ \t]+duration_ms[ \t]+|[ \t]+duration_ms:[ \t]*)[0-9]+(?:\.[0-9]+)?([ \t]*\r?)$`)
	projectBotNodeTestTiming = regexp.MustCompile(`(?m)^([ \t]*[✔✖] [^\r\n]+ \()[0-9]+(?:\.[0-9]+)?(ms\)[ \t]*\r?)$`)
)

func projectBotReviewDiagnostic(rawCommand, output string) string {
	var command projectBotCheckCommand
	if json.Unmarshal([]byte(rawCommand), &command) != nil || !projectBotUsesNodeTestSummary(command) {
		return output
	}
	output = projectBotNodeTimingLine.ReplaceAllString(output, "${1}<耗时>${2}")
	return projectBotNodeTestTiming.ReplaceAllString(output, "${1}<耗时>${2}")
}

func (c projectBotCheckCommand) repeatAsRegression() bool {
	if c.Regression != nil {
		return *c.Regression
	}
	if len(c.Args) == 0 || c.Program == "cmd" {
		return false
	}
	for _, arg := range c.Args {
		if c.Program == "python" && arg == "-c" {
			return false
		}
		if c.Program == "node" && (arg == "-e" || arg == "--eval" || arg == "-p" ||
			arg == "--print" || strings.HasPrefix(arg, "--eval=") || strings.HasPrefix(arg, "--print=")) {
			return false
		}
	}
	return true
}

func (b *projectBotBridge) verifyCandidate(ctx context.Context, taskID string, command projectBotCheckCommand) (string, error) {
	b.codeMu.Lock()
	defer b.codeMu.Unlock()
	if b.turn.CodeTask {
		taskID = b.turn.TaskID
	} else if !b.turn.AllowWork || b.turn.TaskID != "" {
		return "", errBotConflict
	}
	if err := validateProjectBotCheck(command); err != nil {
		return "", err
	}
	command = command.normalized()
	candidate, err := loadProjectBotCandidate(ctx, b.server.db, b.turn.Assignment.ID, taskID)
	if err != nil {
		return "", errors.New("任务还没有代码候选副本")
	}
	a, err := loadProjectBotAssignment(ctx, b.server.db, b.turn.Assignment.ProjectID, b.turn.Assignment.ID)
	if err != nil || b.turn.activeID(a) != b.turn.ID || a.State != "open" {
		return "", errBotConflict
	}
	if !b.turn.CodeTask && b.turn.ReviewCheckAfter != nil && a.Result != b.turn.Assignment.Result {
		return "", errors.New("已有候选纳入新成果，请结束本轮，调度器会自动接续")
	}
	if a.Result != candidate.Parent || a.requirements != candidate.Requirements {
		return "", errors.New("候选副本基于旧成果或要求，请结束本轮，调度器会重新整合")
	}
	{
		pending, err := projectBotHasPendingInstructions(ctx, b.server.db, a)
		if err != nil {
			return "", err
		}
		if pending {
			return "", errProjectBotPendingChat
		}
	}
	var phase string
	var revision int64
	var stored, instruction string
	if err := b.server.db.QueryRowContext(ctx, `select t.state,t.task_revision,t.cargo_test,t.instruction from project_bot_tasks t where t.id=? and t.assignment_id=? and `+projectBotDependenciesReady, taskID, a.ID).Scan(&phase, &revision, &stored, &instruction); err != nil ||
		(b.turn.CodeTask && (phase != "running" || revision != b.turn.TaskRevision)) || (!b.turn.CodeTask && phase != "review") {
		return "", errBotConflict
	}
	cargoTest, err := projectBotCargoRequirement(stored, instruction)
	if err != nil {
		return "", err
	}
	commands := []projectBotCheckCommand{command}
	if !b.turn.CodeTask {
		commands, err = projectBotPriorChecks(ctx, b.server.db, a.ID, taskID, commands)
		if err != nil {
			return "", err
		}
		if cargoTest != "" {
			required := projectBotCheckCommand{Program: "cargo"}
			if err := json.Unmarshal([]byte(cargoTest), &required.Args); err != nil {
				return "", err
			}
			if !slices.ContainsFunc(commands, func(command projectBotCheckCommand) bool {
				return command.Program == "cargo" && (command.Directory == "" || command.Directory == ".") && slices.Equal(command.Args, required.Args)
			}) {
				commands = append([]projectBotCheckCommand{required}, commands...)
			}
		}
	}
	files, err := projectBotOverlay(ctx, b.server.db, a.ID, candidate.Parent, candidate.ID)
	if err != nil {
		return "", err
	}
	var originalChecks map[string]projectBotFile
	if !b.turn.CodeTask {
		changed, err := projectBotCandidateHasChanges(ctx, b.server.db, a, candidate)
		if err != nil {
			return "", err
		}
		if !changed && a.Result > 0 {
			originalChecks, err = b.protectedProjectBotResultChecks(ctx, a)
		} else {
			originalChecks, err = b.protectedProjectBotChecks(ctx, candidate)
		}
		if err != nil {
			return "", err
		}
	}
	var outputs []string
	batch := uuid.NewString()
	steps := len(commands)
	if len(originalChecks) > 0 {
		steps += len(commands)
	}
	run := func(index int, check projectBotCheckCommand, preserved bool) (bool, error) {
		state, output, err := b.executeCandidateCheck(ctx, candidate, files, check, batch, index, steps, preserved)
		if err != nil {
			return false, err
		}
		suffix := ""
		if preserved {
			suffix = "（保留原有测试）"
		}
		outputs = append(outputs, fmt.Sprintf("%s %s%s · %s\n%s", check.Program, strings.Join(check.Args, " "), suffix, state, output))
		return state == "passed", nil
	}
	for index, step := range commands {
		passed, err := run(index, step, false)
		if err != nil {
			return "", err
		}
		if !passed {
			return truncateBotRunes(strings.Join(outputs, "\n\n"), 11000), nil
		}
	}
	if len(originalChecks) > 0 {
		for key, file := range originalChecks {
			files[key] = file
		}
		for index, step := range commands {
			passed, err := run(len(commands)+index, step, true)
			if err != nil {
				return "", err
			}
			if !passed {
				break
			}
		}
	}
	return truncateBotRunes(strings.Join(outputs, "\n\n"), 11000), nil
}

func validateProjectBotCheck(c projectBotCheckCommand) error {
	if c.MediaPath != "" && !botReadablePath(c.MediaPath) {
		return errors.New("验证媒体需要工作副本内的有效相对路径")
	}
	if !validProjectBotCheckProgram(c.Program) || len(c.Args) > 32 {
		return errors.New("请选择已支持的本机验证工具，并提供实际命令参数")
	}
	if c.Program == "cargo" && (len(c.Args) == 0 || (c.Args[0] != "test" && c.Args[0] != "check")) {
		return errors.New("Cargo 验证支持 cargo test 和 cargo check")
	}
	if c.Directory != "" && c.Directory != "." && !projectBotEditablePath(c.Directory) {
		return errors.New("验证目录必须在候选副本内")
	}
	for _, arg := range c.Args {
		if len(arg) > 2600 || strings.ContainsRune(arg, 0) {
			return errors.New("验证命令参数过长或无效")
		}
	}
	return nil
}

func validProjectBotCheckProgram(program string) bool {
	switch program {
	case "node", "npm", "go", "python", "cmd", "cargo":
		return true
	default:
		return false
	}
}

var projectBotExitOnly = regexp.MustCompile(`(?i)^exit( /b)?( 0)?$`)

func projectBotNonCheckCommand(command projectBotCheckCommand) bool {
	if len(command.Args) == 0 {
		return true
	}
	switch command.Args[0] {
	case "--help", "--version", "-h", "-V":
		return true
	}
	switch command.Program {
	case "cmd":
		if strings.EqualFold(command.Args[0], "/c") {
			body := strings.Trim(strings.TrimSpace(strings.Join(command.Args[1:], " ")), "\"")
			return body == "" || projectBotExitOnly.MatchString(strings.Join(strings.Fields(body), " "))
		}
	case "go", "npm":
		return len(command.Args) == 1 && (command.Args[0] == "help" || command.Args[0] == "version")
	}
	return false
}

const (
	projectBotNodeSummaryPrefix = `[ \t]*(?:#|ℹ)[ \t]+`
	projectBotNodeSummaryEnd    = `[ \t]*\r?$`
)

var projectBotNodeJUnitCount = regexp.MustCompile(`(?m)^[ \t]*<!--[ \t]+((?:tests|suites|pass|fail|cancelled|skipped|todo)[ \t]+[0-9]+)[ \t]+-->[ \t]*\r?$`)

var projectBotNodeTestCounts = regexp.MustCompile(`(?m)^` + projectBotNodeSummaryPrefix + `tests[ \t]+([0-9]+)` + projectBotNodeSummaryEnd +
	`(?:\n` + projectBotNodeSummaryPrefix + `suites[ \t]+[0-9]+` + projectBotNodeSummaryEnd +
	`\n` + projectBotNodeSummaryPrefix + `pass[ \t]+0` + projectBotNodeSummaryEnd +
	`\n` + projectBotNodeSummaryPrefix + `fail[ \t]+0` + projectBotNodeSummaryEnd +
	`\n` + projectBotNodeSummaryPrefix + `cancelled[ \t]+0` + projectBotNodeSummaryEnd +
	`\n` + projectBotNodeSummaryPrefix + `skipped[ \t]+([0-9]+)` + projectBotNodeSummaryEnd +
	`\n` + projectBotNodeSummaryPrefix + `todo[ \t]+([0-9]+)` + projectBotNodeSummaryEnd + `)?`)

func projectBotUsesNodeTestSummary(command projectBotCheckCommand) bool {
	switch command.Program {
	case "node":
		return slices.Contains(command.Args, "--test")
	case "npm":
		return len(command.Args) > 0 && (command.Args[0] == "test" ||
			len(command.Args) > 1 && (command.Args[0] == "run" || command.Args[0] == "run-script") && command.Args[1] == "test")
	default:
		return false
	}
}

func projectBotNodeTestFailure(command projectBotCheckCommand, output string) string {
	if !projectBotUsesNodeTestSummary(command) {
		return ""
	}
	// Node's JUnit reporter writes the same counters as XML comments.
	if strings.Contains(output, "<!--") {
		output = projectBotNodeJUnitCount.ReplaceAllString(output, "# $1")
	}
	// A wrapper can report several suites. Reject only when every reported
	// suite ran zero tests or explicitly accounted for all tests as skipped/todo.
	var failure string
	for _, count := range projectBotNodeTestCounts.FindAllStringSubmatch(output, -1) {
		if count[1] == "0" {
			if failure == "" {
				failure = projectBotNodeNoTests
			}
			continue
		}
		total, totalErr := strconv.ParseUint(count[1], 10, 64)
		skipped, skippedErr := strconv.ParseUint(count[2], 10, 64)
		todo, todoErr := strconv.ParseUint(count[3], 10, 64)
		if totalErr != nil || skippedErr != nil || todoErr != nil || skipped > total || todo != total-skipped {
			return ""
		}
		failure = projectBotNodeAllSkipped
	}
	return failure
}

func projectBotCheckEvidence(command projectBotCheckCommand, output string, stdoutChecked bool) bool {
	failure := projectBotNodeTestFailure(command, output)
	// Older runs checked text summaries in stdout only. A zero-count text line
	// in the saved combined log may be stderr noise, but JUnit was not checked.
	return validProjectBotCheckProgram(command.Program) && !projectBotNonCheckCommand(command) &&
		(failure == "" || (stdoutChecked && failure == projectBotNodeNoTests && !projectBotNodeJUnitCount.MatchString(output)))
}

func projectBotPriorChecks(ctx context.Context, q projectBotQueryer, assignmentID, taskID string, current []projectBotCheckCommand) ([]projectBotCheckCommand, error) {
	// The adoption points to step 0, so use the last row in its batch as the
	// history boundary. A later attempt must not rewrite an accepted review.
	rows, err := q.QueryContext(ctx, `with accepted as (
select c.id as candidate_id,adopted.generation,
(select max(last.rowid) from project_bot_checks last where last.candidate_id=c.id and last.generation=adopted.generation and last.reviewer=1 and last.batch_id=adopted.batch_id) as through
from project_bot_adoptions p
join project_bot_candidates c on c.id=p.candidate_id
join project_bot_checks adopted on adopted.id=p.check_id
where p.assignment_id=? and c.task_id<>?
and c.id=(select latest.id from project_bot_candidates latest where latest.task_id=c.task_id order by latest.rowid desc limit 1)
and p.version=(select max(other.version) from project_bot_adoptions other join project_bot_candidates latest on latest.id=other.candidate_id
where other.assignment_id=p.assignment_id and latest.task_id=c.task_id)
)
select distinct k.command,k.durable,k.output,k.node_stdout_checked from accepted a join project_bot_checks k on k.candidate_id=a.candidate_id
where k.generation=a.generation and k.reviewer=1 and k.durable is not 0 and k.state='passed' and k.rowid<=a.through
and (k.step=0 or k.steps=(select count(*) from project_bot_checks s where s.candidate_id=k.candidate_id and s.generation=k.generation
and s.reviewer=1 and s.batch_id=k.batch_id and s.rowid<=a.through and s.state='passed'))
and not exists(select 1 from project_bot_checks f where f.candidate_id=k.candidate_id and f.generation=k.generation and f.reviewer=1
and `+projectBotSameCheckCommand("f.command", "k.command")+` and f.state<>'passed' and f.rowid>k.rowid and f.rowid<=a.through)
union
select k.command,k.durable,k.output,k.node_stdout_checked
from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id join project_bot_tasks t on t.id=c.task_id
where c.assignment_id=? and c.task_id<>? and t.state='done' and k.result_task_revision=t.task_revision
and k.result_version is not null and k.reviewer=1 and k.durable is not 0 and k.state='passed'
and `+projectBotResultCheckComplete+` order by 1`, assignmentID, taskID, assignmentID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(current))
	result := current
	for _, command := range current {
		seen[command.key()] = true
	}
	for rows.Next() {
		var previous, output string
		var durable sql.NullBool
		var stdoutChecked bool
		if err := rows.Scan(&previous, &durable, &output, &stdoutChecked); err != nil {
			return nil, err
		}
		var command projectBotCheckCommand
		if err := json.Unmarshal([]byte(previous), &command); err != nil {
			return nil, err
		}
		key := command.key()
		if seen[key] || !projectBotCheckEvidence(command, output, stdoutChecked) || !durable.Valid && !command.repeatAsRegression() {
			continue
		}
		command = command.normalized()
		regression := true
		command.Regression = &regression
		command.inherited = true
		seen[key] = true
		result = append(result, command)
	}
	return result, rows.Err()
}

func (b *projectBotBridge) executeCandidateCheck(ctx context.Context, c projectBotCandidate, files map[string]projectBotFile, command projectBotCheckCommand, batch string, step, steps int, preserved bool) (string, string, error) {
	id := uuid.NewString()
	container := supervisionJobPrefix + id
	raw, _ := json.Marshal(command)
	result, err := b.server.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable,cleanup_pending,inherited,node_stdout_checked)
select ?,?,?,?,?, 'running',?,?,?,?,?,?,1,?,1 where exists (
select 1 from project_bot_candidates c join project_bot_assignments a on a.id=c.assignment_id
join project_bot_tasks t on t.id=c.task_id where c.id=? and ? in (a.active,a.peer_active) and a.state='open'
and c.requirements=a.requirements and c.parent=a.result_version and c.generation=? and `+projectBotDependenciesReady+`
and ((? and t.state='running' and t.task_revision=?) or (not ? and t.state='review'))
)`, id, c.ID, c.Generation, string(raw), !b.turn.CodeTask, batch, step, steps, container, time.Now().UTC(), command.repeatAsRegression(), command.inherited,
		c.ID, b.turn.ID, c.Generation, b.turn.CodeTask, b.turn.TaskRevision, b.turn.CodeTask)
	if err != nil {
		return "", "", err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return "", "", errors.Join(err, errBotConflict)
	}
	return b.runRecordedProjectBotCheck(ctx, c.TaskID, c.ID, id, files, command, step, steps, preserved)
}

const (
	projectBotPreservedCheckNote = "复跑时保留了原有测试文件。\n"
	projectBotCheckExitPrefix    = "退出码 "
	projectBotCargoNoTestPassed  = "Cargo 退出成功，但没有确认任何测试通过。"
	projectBotNodeNoTests        = "Node 未发现任何测试用例。"
	projectBotNodeAllSkipped     = "Node 没有通过的测试用例，全部跳过或标记为待办。"
)

const projectBotCheckSettlementTimeout = 6 * time.Second

func (b *projectBotBridge) runRecordedProjectBotCheck(ctx context.Context, taskID, subject, id string, files map[string]projectBotFile, command projectBotCheckCommand, step, steps int, preserved bool) (string, string, error) {
	label := fmt.Sprintf("运行 %s 验证", command.Program)
	if steps > 1 {
		label += fmt.Sprintf("（%d/%d）", step+1, steps)
	}
	finishActivity := b.beginActivity("checking", label, taskID)
	defer finishActivity()
	var capture bool
	state, output := b.runCandidateCommand(ctx, files, command, supervisionJobPrefix+id, &capture)
	finish, cancel := context.WithTimeout(context.Background(), projectBotCheckSettlementTimeout)
	defer cancel()
	output = truncateBotRunes(redactAgentText(output), 6500)
	if preserved {
		output = projectBotPreservedCheckNote + output
	}
	if err := b.server.finishProjectBotCheck(finish, id, state, &output); err != nil {
		return "", "", err
	}
	if command.MediaPath != "" && !preserved && (state == "passed" || state == "failed") && ctx.Err() == nil {
		if capture {
			if note, err := b.publishProjectBotCheckMedia(ctx, id, command.MediaPath, state, taskID); err == nil {
				output += "\n" + note
			} else {
				output += "\n验证媒体未发布：" + redactAgentText(err.Error())
			}
		} else {
			output += "\n验证媒体路径必须是工作副本中本次检查新建的文件。"
		}
	}
	if state != "unknown" {
		b.server.cleanSettledProjectBotCheck(finish, id)
	}
	if state == "passed" || state == "failed" {
		raw, _ := json.Marshal(command)
		b.verifiedProgress("check:" + subject + ":" + string(raw) + ":" + state)
	}
	return state, output, nil
}

func (s *Server) finishProjectBotCheck(ctx context.Context, id, state string, output *string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `update project_bot_checks set state=?,output=coalesce(?,output) where id=? and state in ('running','unknown')`, state, output, id); err != nil {
		return err
	}
	var stoppedProject string
	if state != "unknown" {
		// A review has no task lease of its own. Its last check can finalize a
		// scoped stop, while a task Worker must leave that to its turn outcome.
		var assignmentID, taskID string
		err := tx.QueryRowContext(ctx, `update project_bot_tasks as t set state='cancelled'
where t.state='cancelling' and t.id=(select c.task_id from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where k.id=?)
and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.task_id=t.id and k.state in ('running','unknown'))
and not exists(select 1 from project_bot_assignments a join project_bot_turns w on w.id in (a.active,a.peer_active) where a.id=t.assignment_id and w.task_id=t.id)
returning assignment_id,id`, id).Scan(&assignmentID, &taskID)
		switch {
		case err == nil:
			if err := appendProjectBotEvent(ctx, tx, assignmentID, "status", "已确认检查退出，任务已停止，草稿已保留。", taskID); err != nil {
				return err
			}
			if err := touchProjectBot(ctx, tx, assignmentID); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		// Older databases may have a tracked check without an active Agent turn.
		// In that case the last confirmed check exit owns the stop confirmation.
		err = tx.QueryRowContext(ctx, `update project_bot_assignments as a set state='stopped'
where a.id=(select c.assignment_id from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where k.id=?)
and a.state in ('stopping','stop_uncertain') and a.active='' and a.chat_active=''
and not exists(select 1 from project_bot_candidates c join project_bot_checks k on k.candidate_id=c.id where c.assignment_id=a.id and k.state in ('running','unknown'))
returning id,project_id`, id).Scan(&assignmentID, &stoppedProject)
		switch {
		case err == nil:
			if err := recordProjectBotStopConfirmed(ctx, tx, assignmentID, ""); err != nil {
				return err
			}
			if err := touchProjectBot(ctx, tx, assignmentID); err != nil {
				return err
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if stoppedProject != "" {
		s.broadcastStateEvent(stEvProjectBot, stoppedProject)
	}
	return nil
}

func projectBotHasUnconfirmedChecks(ctx context.Context, q sqlQueryer, assignmentID string) (bool, error) {
	var pending bool
	err := q.QueryRowContext(ctx, `select exists(select 1 from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
where c.assignment_id=? and k.state in ('running','unknown'))`, assignmentID).Scan(&pending)
	return pending, err
}

func (b *projectBotBridge) runCandidateCommand(ctx context.Context, files map[string]projectBotFile, command projectBotCheckCommand, container string, media ...*bool) (string, string) {
	if projectBotNonCheckCommand(command) {
		return "failed", "该命令未执行检查，请提供验证项目行为的命令。"
	}
	ctx, cancel := context.WithTimeout(ctx, projectBotCheckTimeout(command.Program))
	defer cancel()
	root := projectBotVerificationDirectory(strings.TrimPrefix(container, supervisionJobPrefix))
	err := os.Mkdir(root, 0700)
	if err != nil {
		return "blocked", err.Error()
	}
	work := filepath.Join(root, "candidate")
	if err := os.Mkdir(work, 0700); err != nil {
		return "blocked", err.Error()
	}
	if err := b.baseline().materialize(ctx, files, work, nil); err != nil {
		return "blocked", fmt.Sprintf("准备验证使用的项目快照失败: %v", err)
	}
	if len(media) > 0 && command.MediaPath != "" && botReadablePath(command.MediaPath) {
		if reference, err := os.OpenRoot(work); err == nil {
			_, err = reference.Lstat(filepath.FromSlash(command.MediaPath))
			*media[0] = errors.Is(err, os.ErrNotExist)
			reference.Close()
		}
	}
	checkID := strings.TrimPrefix(container, supervisionJobPrefix)
	var captured bool
	finishProof := func(state, stdout string) {
		if !captured {
			return
		}
		settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 750*time.Millisecond)
		defer cancel()
		b.settleProjectMemoryProof(settle, checkID, state, stdout)
	}
	var observers []func(string)
	if projectMemoryNodePath(command) != "" && b.project.ID != "" {
		stateCtx, end := context.WithTimeout(ctx, 100*time.Millisecond)
		state, err := readProjectMemoryState(stateCtx, b.server.db, b.project.ID)
		end()
		if err == nil && state.Enabled && state.Workspace != "" {
			observers = append(observers, func(runtimeID string) {
				proofCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				captured = b.prepareProjectMemoryProof(proofCtx, checkID, work, runtimeID, command)
			})
		}
	}
	stdout, stderr, quiet, err := runProjectBotSandboxedCheck(ctx, root, work, container, command, observers...)
	output := strings.TrimSpace(stdout + "\n" + stderr)
	if !quiet {
		return "unknown", "验证进程尚未确认退出。" + output
	}
	if err != nil {
		var exit *supervisionExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			if command.Program == "cargo" {
				if reason := projectBotCargoEnvironmentFailure(output); reason != "" {
					return "blocked", reason + "\n" + output
				}
			}
			if command.Program == "go" && projectBotGoNullDeviceBlocked(output) {
				return "blocked", "当前 Windows 隔离环境无法访问 Go 编译器启动所需的 NUL 设备，测试尚未执行。\n" + output
			}
			finishProof("failed", stdout)
			return "failed", fmt.Sprintf("%s%d\n%s", projectBotCheckExitPrefix, exit.Code, output)
		}
		return "blocked", err.Error() + "\n" + output
	}
	if command.Program == "cargo" && command.Args[0] == "test" && !projectBotCargoTestPassed.MatchString(output) {
		return "failed", projectBotCargoNoTestPassed + "\n" + output
	}
	if reason := projectBotNodeTestFailure(command, stdout); reason != "" {
		return "failed", reason + "\n" + output
	}
	finishProof("passed", stdout)
	return "passed", output
}

var projectBotGoNullDeviceError = regexp.MustCompile(`(?mi)^go: error obtaining buildID for go tool [^:\r\n]+: open NUL: (?:access is denied\.|拒绝访问。?)\r?$`)

func projectBotGoNullDeviceBlocked(output string) bool {
	return projectBotGoNullDeviceError.MatchString(output)
}

var projectBotCargoCompilerLaunchFailure = regexp.MustCompile("(?m)^error: could not execute process `[^\r\n]*[\\\\/]rustc\\.exe -vV` \\(never executed\\)\\r?$")

func projectBotCargoEnvironmentFailure(output string) string {
	switch {
	case strings.Contains(output, "error: no matching package named"), strings.Contains(output, "attempting to make an HTTP request, but --offline was specified"):
		return "Cargo 验证环境缺少离线依赖，可为控制服务配置 MILEVIA_BOT_CARGO_VENDOR。"
	case projectBotCargoCompilerLaunchFailure.MatchString(output) && strings.Contains(output, "(os error 5)"):
		return "当前 Windows 隔离环境无法启动 Cargo 的 Rust 编译器子进程，测试尚未执行。请提供可用的隔离 Rust 验证环境。"
	default:
		return ""
	}
}

var projectBotCargoTestPassed = regexp.MustCompile(`(?m)^test result: ok\. [1-9][0-9]* passed;`)

const projectBotCargoCheckTimeout = 9 * time.Minute

func projectBotCheckTimeout(program string) time.Duration {
	switch program {
	case "cargo":
		return projectBotCargoCheckTimeout
	case "go":
		// The isolated toolchain stages thousands of files and then compiles
		// with an empty build cache. Both phases are part of one verification.
		return 3 * time.Minute
	default:
		return 80 * time.Second
	}
}

func projectBotCandidateHasChanges(ctx context.Context, q sqlQueryer, a projectBotAssignment, c projectBotCandidate) (bool, error) {
	var changed bool
	err := q.QueryRowContext(ctx, `select exists(select 1 from project_bot_candidate_files f
left join project_bot_result_files p on p.assignment_id=? and p.path_key=f.path_key
and p.version=(select max(version) from project_bot_result_files where assignment_id=p.assignment_id and path_key=p.path_key and version<=?)
where f.candidate_id=? and (p.path_key is null or f.deleted<>p.deleted
or (f.deleted=0 and (f.path<>p.path or f.executable<>p.executable or f.contents is not p.contents))))`, a.ID, a.Result, c.ID).Scan(&changed)
	return changed, err
}

func acceptProjectBotCandidate(ctx context.Context, tx *sql.Tx, a projectBotAssignment, taskID string) (string, error) {
	c, err := loadProjectBotCandidate(ctx, tx, a.ID, taskID)
	if err != nil || c.Parent != a.Result || c.Requirements != a.requirements {
		return "", errors.New("候选副本的父成果或要求已经更新")
	}
	if a.work || a.peer != "" || !a.Code {
		return "", errBotConflict
	}
	var invalid bool
	if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_checks where candidate_id=? and generation=? and state in ('running','unknown'))`, c.ID, c.Generation).Scan(&invalid); err != nil || invalid {
		return "", errors.New("仍有未确认结束的验证进程")
	}
	if c.Generation > 0 {
		var count, bytes int
		if err := tx.QueryRowContext(ctx, `select count(*),coalesce(sum(length(contents)),0) from (
select path_key,contents from project_bot_candidate_files where candidate_id=?
union all
select f.path_key,f.contents from project_bot_result_files f where f.assignment_id=?
and f.version=(select max(v.version) from project_bot_result_files v where v.assignment_id=f.assignment_id and v.path_key=f.path_key)
and not exists(select 1 from project_bot_candidate_files c where c.candidate_id=? and c.path_key=f.path_key))`, c.ID, a.ID, c.ID).Scan(&count, &bytes); err != nil {
			return "", err
		}
		if count > projectBotFileCount || bytes > projectBotChangeLimit {
			return "", errors.New("委托成果的累计变更量已达上限")
		}
	}
	// Require every command of the most recent independent review, including
	// previously accepted regressions. A crash between commands leaves a short batch.
	var checkID string
	if err := tx.QueryRowContext(ctx, `select k.id from project_bot_checks k where k.candidate_id=? and k.generation=? and k.reviewer=1 and k.step=0 and k.result_version is null
and k.batch_id=(select batch_id from project_bot_checks where candidate_id=k.candidate_id and generation=k.generation and reviewer=1 and result_version is null order by rowid desc limit 1)
and k.steps=(select count(*) from project_bot_checks p where p.batch_id=k.batch_id and p.candidate_id=k.candidate_id and p.state='passed')`, c.ID, c.Generation).Scan(&checkID); err != nil {
		return "", errors.New("当前候选尚无通过的独立验证")
	}
	if err := verifyProjectBotCombinedBatch(ctx, tx, a, taskID, checkID); err != nil {
		return "", err
	}
	var stored, instruction string
	if err := tx.QueryRowContext(ctx, `select cargo_test,instruction from project_bot_tasks where assignment_id=? and id=?`, a.ID, taskID).Scan(&stored, &instruction); err != nil {
		return "", err
	}
	cargoTest, err := projectBotCargoRequirement(stored, instruction)
	if err != nil {
		return "", err
	}
	if cargoTest != "" {
		var passed bool
		if err := tx.QueryRowContext(ctx, `select exists(select 1 from project_bot_checks k
where k.candidate_id=? and k.generation=? and k.reviewer=1 and k.state='passed'
and k.batch_id=(select batch_id from project_bot_checks where id=?)
and json_extract(k.command,'$.program')='cargo' and json_extract(k.command,'$.args')=?
and coalesce(json_extract(k.command,'$.directory'),'') in ('','.'))`, c.ID, c.Generation, checkID, cargoTest).Scan(&passed); err != nil {
			return "", err
		}
		if !passed {
			return "", errors.New("任务要求的 Cargo 测试尚未在当前候选的独立复核中通过")
		}
	}
	result, err := tx.ExecContext(ctx, `update project_bot_tasks as t set state='done' where t.id=? and t.assignment_id=? and t.state='review' and t.kind='code' and `+projectBotDependenciesReady, taskID, a.ID)
	if err != nil {
		return "", err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", errBotConflict
	}
	changed, err := projectBotCandidateHasChanges(ctx, tx, a, c)
	if err != nil {
		return "", err
	}
	if !changed {
		// An extra successful check does not replace earlier independent
		// observations of the exact same files. Keep complete, unsuperseded
		// batches without inheriting Worker evidence or an older generation.
		if _, err := tx.ExecContext(ctx, `update project_bot_checks as k set result_version=?,result_requirements=?,
result_task_revision=(select task_revision from project_bot_tasks where id=?)
where k.candidate_id=? and k.generation=? and k.result_version is null and k.reviewer=1
and k.state='passed' and coalesce(k.inherited,0)=0 and `+projectBotResultCheckComplete+`
and not exists(select 1 from project_bot_checks later
where later.candidate_id=k.candidate_id and later.generation=k.generation and later.reviewer=1
and `+projectBotSameCheckCommand("later.command", "k.command")+` and later.rowid>k.rowid and later.state<>'passed')`,
			a.Result, a.requirements, taskID, c.ID, c.Generation); err != nil {
			return "", err
		}
		if a.Result > 0 {
			if _, err := tx.ExecContext(ctx, `update project_bot_assignments set goal_review_version=result_version,pending_goal_version=result_version where id=?`, a.ID); err != nil {
				return "", err
			}
		}
		message := "独立复核通过，现有成果已满足该任务，没有新增补丁。"
		return message, appendProjectBotEvent(ctx, tx, a.ID, "status", message, taskID)
	}
	version := a.Result + 1
	if _, err := tx.ExecContext(ctx, `insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable)
select ?,?,path_key,path,contents,deleted,executable from project_bot_candidate_files where candidate_id=?`, a.ID, version, c.ID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_adoptions(assignment_id,version,candidate_id,check_id) values(?,?,?,?)`, a.ID, version, c.ID, checkID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set result_version=?,goal_review_version=?,pending_goal_version=? where id=?`, version, version, version, a.ID); err != nil {
		return "", err
	}
	message := fmt.Sprintf("代码任务验证通过，已纳入第 %d 版成果。", version)
	return message, appendProjectBotEvent(ctx, tx, a.ID, "status", message, taskID)
}

func (s *Server) recoverProjectBotChecks(ctx context.Context, liveAssignment string, additional ...string) {
	var other string
	if len(additional) > 0 {
		other = additional[0]
	}
	rows, err := s.db.QueryContext(ctx, `select k.id,k.container,k.state,a.project_id from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
join project_bot_assignments a on a.id=c.assignment_id
where k.state in ('running','unknown') and c.assignment_id not in (?,?)`, liveAssignment, other)
	if err != nil {
		return
	}
	defer rows.Close()
	type recoveredCheck struct{ id, container, state, projectID string }
	var checks []recoveredCheck
	for rows.Next() {
		var check recoveredCheck
		if rows.Scan(&check.id, &check.container, &check.state, &check.projectID) != nil {
			return
		}
		checks = append(checks, check)
	}
	rows.Close()
	for _, entry := range checks {
		quiet, err := supervisionContainerQuiescent(entry.container)
		state := "unknown"
		if err == nil && quiet {
			state = "interrupted"
		}
		if err := s.finishProjectBotCheck(ctx, entry.id, state, nil); err != nil {
			log.Printf("[project bot] recover verification outcome: %v", err)
		} else {
			if state == "interrupted" {
				s.cleanSettledProjectBotCheck(ctx, entry.id)
			}
			if state != entry.state {
				s.broadcastStateEvent(stEvProjectBot, entry.projectID)
			}
		}
	}
	s.retryProjectBotCheckCleanup(ctx)
}

func (s *Server) cleanSettledProjectBotCheck(ctx context.Context, id string) {
	// Windows can temporarily lock the runtime image after the job exits.
	// Leave the intent in SQLite so a later recovery pass can finish it.
	if err := cleanupProjectBotVerification(id); err != nil {
		log.Printf("[project bot] clean verification environment: %v", err)
		return
	}
	if _, err := s.db.ExecContext(ctx, `update project_bot_checks set cleanup_pending=0 where id=? and cleanup_pending=1`, id); err != nil {
		log.Printf("[project bot] record verification cleanup: %v", err)
	}
}

func (s *Server) retryProjectBotCheckCleanup(ctx context.Context) {
	rows, err := s.db.QueryContext(ctx, `select id from project_bot_checks
where cleanup_pending=1 and state not in ('running','unknown')`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		s.cleanSettledProjectBotCheck(ctx, id)
	}
}

const projectBotVerificationDirectoryPrefix = "milevia-bot-verify-"

func projectBotVerificationDirectory(id string) string {
	return filepath.Join(os.TempDir(), projectBotVerificationDirectoryPrefix+id)
}

func cleanupProjectBotVerification(id string) error {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return errors.New("验证目录编号无效")
	}
	return errors.Join(os.RemoveAll(projectBotVerificationDirectory(id)), cleanupProjectBotCheckSandbox(id))
}

func projectBotTestFile(name string) bool {
	lower := strings.ToLower(name)
	base := filepath.Base(lower)
	return strings.Contains(lower, "/test/") || strings.Contains(lower, "/tests/") || strings.HasPrefix(lower, "test/") ||
		strings.HasPrefix(lower, "tests/") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") ||
		strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") || strings.Contains(base, "-check.")
}

func (b *projectBotBridge) protectedProjectBotResultChecks(ctx context.Context, a projectBotAssignment) (map[string]projectBotFile, error) {
	var adopted projectBotCandidate
	if err := b.server.db.QueryRowContext(ctx, `select c.id,c.parent from project_bot_adoptions p
join project_bot_candidates c on c.id=p.candidate_id where p.assignment_id=? and p.version=?`, a.ID, a.Result).Scan(&adopted.ID, &adopted.Parent); err != nil {
		return nil, err
	}
	return b.protectedProjectBotChecks(ctx, adopted)
}

func (b *projectBotBridge) protectedProjectBotChecks(ctx context.Context, c projectBotCandidate) (map[string]projectBotFile, error) {
	rows, err := b.server.db.QueryContext(ctx, `select f.path from project_bot_candidate_files f where f.candidate_id=?`, c.ID)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, err
		}
		if projectBotTestFile(name) {
			names = append(names, name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	parent, err := projectBotOverlay(ctx, b.server.db, b.turn.Assignment.ID, c.Parent, "")
	if err != nil {
		return nil, err
	}
	files := map[string]projectBotFile{}
	for _, name := range names {
		key := strings.ToLower(name)
		file, ok := parent[key]
		if !ok {
			file, err = b.baseline().file(ctx, name)
			if err != nil {
				return nil, err
			}
		}
		if !file.Deleted {
			files[key] = file
		}
	}
	return files, nil
}
