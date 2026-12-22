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
	"strings"
	"time"

	"github.com/google/uuid"
)

type projectBotCheckCommand struct {
	Program    string   `json:"program"`
	Args       []string `json:"args"`
	Directory  string   `json:"directory,omitempty"`
	Regression *bool    `json:"-"`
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
	candidate, err := loadProjectBotCandidate(ctx, b.server.db, b.turn.Assignment.ID, taskID)
	if err != nil {
		return "", errors.New("任务还没有代码候选副本")
	}
	a, err := loadProjectBotAssignment(ctx, b.server.db, b.turn.Assignment.ProjectID, b.turn.Assignment.ID)
	if err != nil || a.active != b.turn.ID || a.State != "open" || a.Result != candidate.Parent || a.requirements != candidate.Requirements {
		return "", errors.New("候选副本基于旧成果或要求，需重新派发任务")
	}
	if !b.turn.CodeTask {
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
	var checkCount int
	if err := b.server.db.QueryRowContext(ctx, `select count(*) from project_bot_checks where candidate_id=? and step=0`, candidate.ID).Scan(&checkCount); err != nil {
		return "", err
	}
	if checkCount >= 24 {
		return "", errors.New("该候选副本的验证次数已达上限")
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
		originalChecks, err = b.protectedProjectBotChecks(ctx, candidate)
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
and p.version=(select max(other.version) from project_bot_adoptions other join project_bot_candidates latest on latest.id=other.candidate_id
where other.assignment_id=p.assignment_id and latest.task_id=c.task_id)
)
select distinct k.command,k.durable from accepted a join project_bot_checks k on k.candidate_id=a.candidate_id
where k.generation=a.generation and k.reviewer=1 and k.durable is not 0 and k.state='passed' and k.rowid<=a.through
and (k.step=0 or k.steps=(select count(*) from project_bot_checks s where s.candidate_id=k.candidate_id and s.generation=k.generation
and s.reviewer=1 and s.batch_id=k.batch_id and s.rowid<=a.through and s.state='passed'))
and not exists(select 1 from project_bot_checks f where f.candidate_id=k.candidate_id and f.generation=k.generation and f.reviewer=1
and f.command=k.command and f.state<>'passed' and f.rowid>k.rowid and f.rowid<=a.through) order by k.command`, assignmentID, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool, len(current))
	result := current
	for _, command := range current {
		raw, _ := json.Marshal(command)
		seen[string(raw)] = true
	}
	for rows.Next() {
		var previous string
		var durable sql.NullBool
		if err := rows.Scan(&previous, &durable); err != nil {
			return nil, err
		}
		if seen[previous] {
			continue
		}
		var command projectBotCheckCommand
		if err := json.Unmarshal([]byte(previous), &command); err != nil {
			return nil, err
		}
		if !durable.Valid && !command.repeatAsRegression() {
			continue
		}
		regression := true
		command.Regression = &regression
		seen[previous] = true
		result = append(result, command)
	}
	return result, rows.Err()
}

func (b *projectBotBridge) executeCandidateCheck(ctx context.Context, c projectBotCandidate, files map[string]projectBotFile, command projectBotCheckCommand, batch string, step, steps int, preserved bool) (string, string, error) {
	id := uuid.NewString()
	container := supervisionJobPrefix + id
	raw, _ := json.Marshal(command)
	result, err := b.server.db.ExecContext(ctx, `insert into project_bot_checks(id,candidate_id,generation,command,reviewer,state,batch_id,step,steps,container,created_at,durable)
select ?,?,?,?,?, 'running',?,?,?,?,?,? where exists (
select 1 from project_bot_candidates c join project_bot_assignments a on a.id=c.assignment_id
join project_bot_tasks t on t.id=c.task_id where c.id=? and a.active=? and a.state='open'
and c.requirements=a.requirements and c.parent=a.result_version and c.generation=? and `+projectBotDependenciesReady+`
and ((? and t.state='running' and t.task_revision=?) or (not ? and t.state='review'))
)`, id, c.ID, c.Generation, string(raw), !b.turn.CodeTask, batch, step, steps, container, time.Now().UTC(), command.repeatAsRegression(),
		c.ID, b.turn.ID, c.Generation, b.turn.CodeTask, b.turn.TaskRevision, b.turn.CodeTask)
	if err != nil {
		return "", "", err
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return "", "", errors.Join(err, errBotConflict)
	}
	label := fmt.Sprintf("运行 %s 验证", command.Program)
	if steps > 1 {
		label += fmt.Sprintf("（%d/%d）", step+1, steps)
	}
	finishActivity := b.beginActivity("checking", label, c.TaskID)
	defer finishActivity()
	state, output := b.runCandidateCommand(ctx, files, command, container)
	finish, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	output = truncateBotRunes(redactAgentText(output), 6500)
	if preserved {
		output = "复跑时保留了原有测试文件。\n" + output
	}
	if err := b.server.finishProjectBotCheck(finish, id, state, &output); err != nil {
		return "", "", err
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
and not exists(select 1 from project_bot_assignments a join project_bot_turns w on w.id=a.active where a.id=t.assignment_id and w.task_id=t.id)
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

func (b *projectBotBridge) runCandidateCommand(ctx context.Context, files map[string]projectBotFile, command projectBotCheckCommand, container string) (string, string) {
	timeout := 80 * time.Second
	if command.Program == "cargo" {
		timeout = projectBotCargoCheckTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	root := projectBotVerificationDirectory(strings.TrimPrefix(container, supervisionJobPrefix))
	err := os.Mkdir(root, 0700)
	if err != nil {
		return "blocked", err.Error()
	}
	quiet := true
	defer func() {
		if quiet {
			if err := os.RemoveAll(root); err != nil {
				log.Printf("[project bot] clean verification directory: %v", err)
			}
		}
	}()
	work := filepath.Join(root, "candidate")
	if err := os.Mkdir(work, 0700); err != nil {
		return "blocked", err.Error()
	}
	if err := b.baseline().materialize(ctx, files, work, nil); err != nil {
		return "blocked", err.Error()
	}
	var output string
	output, quiet, err = runProjectBotSandboxedCheck(ctx, root, work, container, command)
	if !quiet {
		return "unknown", "验证进程尚未确认退出。" + output
	}
	if err != nil {
		var exit *supervisionExitError
		if errors.As(err, &exit) && ctx.Err() == nil {
			if command.Program == "cargo" && (strings.Contains(output, "error: no matching package named") || strings.Contains(output, "attempting to make an HTTP request, but --offline was specified")) {
				return "blocked", "Cargo 验证环境缺少离线依赖，可为控制服务配置 MILEVIA_BOT_CARGO_VENDOR。\n" + output
			}
			return "failed", fmt.Sprintf("退出码 %d\n%s", exit.Code, output)
		}
		return "blocked", err.Error() + "\n" + output
	}
	if command.Program == "cargo" && command.Args[0] == "test" && !projectBotCargoTestPassed.MatchString(output) {
		return "failed", "Cargo 退出成功，但没有确认任何测试通过。\n" + output
	}
	return "passed", output
}

var projectBotCargoTestPassed = regexp.MustCompile(`(?m)^test result: ok\. [1-9][0-9]* passed;`)

const projectBotCargoCheckTimeout = 9 * time.Minute

func acceptProjectBotCandidate(ctx context.Context, tx *sql.Tx, a projectBotAssignment, taskID string) (string, error) {
	c, err := loadProjectBotCandidate(ctx, tx, a.ID, taskID)
	if err != nil || c.Parent != a.Result || c.Requirements != a.requirements {
		return "", errors.New("候选副本的父成果或要求已经更新")
	}
	if a.work || !a.Code {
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
	if err := tx.QueryRowContext(ctx, `select k.id from project_bot_checks k where k.candidate_id=? and k.generation=? and k.reviewer=1 and k.step=0
and k.batch_id=(select batch_id from project_bot_checks where candidate_id=k.candidate_id and generation=k.generation and reviewer=1 order by rowid desc limit 1)
and k.steps=(select count(*) from project_bot_checks p where p.batch_id=k.batch_id and p.candidate_id=k.candidate_id and p.state='passed')`, c.ID, c.Generation).Scan(&checkID); err != nil {
		return "", errors.New("当前候选尚无通过的独立验证")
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
	version := a.Result + 1
	if _, err := tx.ExecContext(ctx, `insert into project_bot_result_files(assignment_id,version,path_key,path,contents,deleted,executable)
select ?,?,path_key,path,contents,deleted,executable from project_bot_candidate_files where candidate_id=?`, a.ID, version, c.ID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `insert into project_bot_adoptions(assignment_id,version,candidate_id,check_id) values(?,?,?,?)`, a.ID, version, c.ID, checkID); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `update project_bot_assignments set result_version=? where id=?`, version, a.ID); err != nil {
		return "", err
	}
	message := fmt.Sprintf("代码任务验证通过，已纳入第 %d 版成果。", version)
	return message, appendProjectBotEvent(ctx, tx, a.ID, "status", message, taskID)
}

func (s *Server) recoverProjectBotChecks(ctx context.Context, liveAssignment string) {
	rows, err := s.db.QueryContext(ctx, `select k.id,k.container,k.state,a.project_id from project_bot_checks k join project_bot_candidates c on c.id=k.candidate_id
join project_bot_assignments a on a.id=c.assignment_id
where k.state in ('running','unknown') and c.assignment_id<>?`, liveAssignment)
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
			if err := cleanupProjectBotVerification(entry.id); err != nil {
				log.Printf("[project bot] clean recovered verification: %v", err)
			}
		}
		if err := s.finishProjectBotCheck(ctx, entry.id, state, nil); err != nil {
			log.Printf("[project bot] recover verification outcome: %v", err)
		} else if state != entry.state {
			s.broadcastStateEvent(stEvProjectBot, entry.projectID)
		}
	}
}

func projectBotVerificationDirectory(id string) string {
	return filepath.Join(os.TempDir(), "milevia-bot-verify-"+id)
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
