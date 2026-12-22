package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func admissionProjectForTest(t *testing.T) (*Server, Project, string) {
	t.Helper()
	s, id, conversation := seedTaskConversation(t)
	if _, err := s.db.Exec(`update projects set runner=?,runner_id='' where id=?`, s.localRunnerID(), id); err != nil {
		t.Fatal(err)
	}
	p, err := s.getProjectByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return s, p, conversation
}

func reserveAdmissionForTest(t *testing.T, s *Server, p Project, owner string) WorkspaceAdmission {
	t.Helper()
	var a WorkspaceAdmission
	err := s.withWorkspaceAdmissionTx(context.Background(), func(tx *sql.Tx, next map[string]WorkspaceAdmission) error {
		var err error
		a, err = s.reserveWorkspaceAdmissionTx(context.Background(), tx, next, p, owner)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func ownAdmissionForTest(t *testing.T, s *Server, a WorkspaceAdmission) {
	t.Helper()
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceAdmissionPendingDrainsExistingAndBlocksNewOperations(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	first, ok := s.acquireWorkspace(p.ID, "run:first")
	if !ok {
		t.Fatal("first AI was rejected")
	}
	defer first()
	second, ok := s.acquireWorkspace(p.ID, "run:second")
	if !ok {
		t.Fatal("ordinary AI concurrency changed")
	}
	defer second()
	a := reserveAdmissionForTest(t, s, p, "session")
	if release, ok := s.acquireWorkspace(p.ID, "run:third"); ok {
		release()
		t.Fatal("pending allowed a new AI")
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("owned while two AI runs are active: %v", err)
	}
	first()
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("first release also released the second run: %v", err)
	}
	second()
	ownAdmissionForTest(t, s, a)
	if release, ok := s.acquireGitIndexLock(p.ID); ok {
		release()
		t.Fatal("Git index bypassed the owned directory")
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, "other", a.Epoch, "releasing"); !errors.Is(err, errWorkspaceAdmissionStale) {
		t.Fatalf("wrong owner accepted: %v", err)
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch+1, "releasing"); !errors.Is(err, errWorkspaceAdmissionStale) {
		t.Fatalf("wrong epoch accepted: %v", err)
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "releasing"); err != nil {
		t.Fatal(err)
	}
	if release, err := s.beginWorkspaceOperation(p.ID, "file"); err == nil {
		release()
		t.Fatal("releasing allowed a new write")
	}
	for range 2 {
		if err := s.releaseWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch); err != nil {
			t.Fatal(err)
		}
	}
	release, err := s.beginWorkspaceOperation(p.ID, "file")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

func TestWorkspaceAdmissionScopesCoverAliasesParentsAndChildren(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	a := reserveAdmissionForTest(t, s, p, "session")
	ownAdmissionForTest(t, s, a)
	for _, path := range []string{p.Path, filepath.Dir(p.Path), filepath.Join(p.Path, "new", "child")} {
		if release, err := s.beginWorkspaceOperationAtPath(Project{ID: "alias", Runner: p.Runner}, path, "file"); !errors.Is(err, errWorkspaceSupervised) {
			if release != nil {
				release()
			}
			t.Fatalf("overlapping path admitted: %s, %v", path, err)
		}
	}
	sibling := filepath.Join(filepath.Dir(p.Path), filepath.Base(p.Path)+"-sibling")
	release, err := s.beginWorkspaceOperationAtPath(p, sibling, "file")
	if err != nil {
		t.Fatalf("sibling blocked: %v", err)
	}
	release()
	remote := Project{Runner: "ssh-example"}
	key := "path:" + filepath.Clean(p.Path)
	s.rememberWorkspaceScope(key, p.Path, remote.Runner)
	release, err = s.beginWorkspaceOperation(key, "remote")
	if err == nil {
		release()
		t.Fatal("unconnected remote writer bypassed target protection")
	}
	if errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("remote scope was reinterpreted as local: %v", err)
	}
	if runtime.GOOS == "windows" {
		if release, err := s.beginWorkspaceOperationAtPath(p, strings.ToUpper(p.Path), "file"); err == nil {
			release()
			t.Fatal("case variant bypassed Windows admission")
		}
	}
}

func TestWorkspaceAdmissionResolvesSymlinkAliases(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(p.Path, alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	reserveAdmissionForTest(t, s, p, "session")
	if release, err := s.beginWorkspaceOperationAtPath(p, filepath.Join(alias, "new"), "file"); !errors.Is(err, errWorkspaceSupervised) {
		if release != nil {
			release()
		}
		t.Fatalf("symlink alias admitted: %v", err)
	}
}

func TestWorkspaceAdmissionRollbackDoesNotPublishOwnership(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	cause := errors.New("force start transaction rollback")
	err := s.withWorkspaceAdmissionTx(context.Background(), func(tx *sql.Tx, next map[string]WorkspaceAdmission) error {
		if _, err := s.reserveWorkspaceAdmissionTx(context.Background(), tx, next, p, "session"); err != nil {
			return err
		}
		return cause
	})
	if !errors.Is(err, cause) {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`select count(*) from workspace_admissions`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rolled-back persisted reservation count=%d err=%v", count, err)
	}
	release, err := s.beginWorkspaceOperation(p.ID, "file")
	if err != nil {
		t.Fatalf("rolled-back in-memory reservation: %v", err)
	}
	release()
}

func TestWorkspaceAdmissionConcurrentClaimHasSingleWinner(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	results := make(chan error, 12)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results <- s.withWorkspaceAdmissionTx(context.Background(), func(tx *sql.Tx, next map[string]WorkspaceAdmission) error {
				_, err := s.reserveWorkspaceAdmissionTx(context.Background(), tx, next, p, string(rune('a'+i)))
				return err
			})
		}(i)
	}
	wg.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, errWorkspaceSupervised) {
			t.Fatal(err)
		}
	}
	if winners != 1 {
		t.Fatalf("winners=%d", winners)
	}
}

func TestWorkspaceAdmissionDirectoryReplacementCannotBeReleased(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	p.Path = filepath.Join(t.TempDir(), "workspace")
	if err := os.Mkdir(p.Path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`update projects set path=? where id=?`, p.Path, p.ID); err != nil {
		t.Fatal(err)
	}
	s.rememberWorkspaceScope(p.ID, p.Path, p.Runner)
	a := reserveAdmissionForTest(t, s, p, "session")
	ownAdmissionForTest(t, s, a)
	oldPath := p.Path + "-old"
	if err := os.Rename(p.Path, oldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p.Path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "releasing"); err == nil {
		t.Fatal("replaced directory was released")
	}
	if err := s.recoverWorkspaceAdmissions(context.Background()); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRow(`select recovery_state from workspace_admissions where id=?`, a.ID).Scan(&state); err != nil || state != "path_changed" {
		t.Fatalf("replacement recovery=%s err=%v", state, err)
	}
}

func TestWorkspaceAdmissionRecoveryCleansReleasingResidue(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	taskID := createTaskForTest(t, s.routes(), p.ID, "release residue")
	if _, err := s.db.Exec("insert into task_execution_claims(task_id,owner_kind,owner_id,created_at) values (?,'supervision','session',?)", taskID, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	a := reserveAdmissionForTest(t, s, p, "session")
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "releasing"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.recoverWorkspaceAdmissions(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	assertExecutionClaimForTest(t, s, taskID, "", "")
	release, err := s.beginWorkspaceOperation(p.ID, "file")
	if err != nil {
		t.Fatalf("releasing residue remained locked: %v", err)
	}
	release()
}

func TestWorkspaceAdmissionRunTerminalStatusDoesNotProveProcessExit(t *testing.T) {
	s, p, conversation := admissionProjectForTest(t)
	a := reserveAdmissionForTest(t, s, p, "session")
	ownAdmissionForTest(t, s, a)
	const runID = "legacy-supervision-run"
	now := time.Now().UTC()
	if _, err := s.db.Exec(`insert into runs(id,conversation_id,status,created_at) values (?,?,'completed',?);
 insert into supervision_run_links(run_id,conversation_id,session_id,work_item_id,role,attempt,admission_id,epoch,process_state,outcome_state,created_at)
 values (?,?,?,'item','scheduler',1,?,?,'unknown','unknown',?)`, runID, conversation, now, runID, conversation, a.OwnerID, a.ID, a.Epoch, now); err != nil {
		t.Fatal(err)
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "releasing"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("transport terminal status released unconfirmed process: %v", err)
	}
	if _, err := s.db.Exec(`update supervision_run_links set process_state='quiescent',outcome_state='known' where run_id=?`, runID); err != nil {
		t.Fatal(err)
	}
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "releasing"); err != nil {
		t.Fatal(err)
	}
	if err := s.releaseWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceAdmissionTerminalWaitsForReaderAndProcessEvenWhenClosed(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	release, err := s.beginWorkspaceOperationAtPath(p, p.Path, "terminal")
	if err != nil {
		t.Fatal(err)
	}
	r := &terminalRecord{session: &testTerminalSession{id: "terminal"}, state: "closed", closed: true, releaseWorkspace: release}
	m := newTerminalManager(s)
	defer m.closeAll()
	a := reserveAdmissionForTest(t, s, p, "session")
	m.markReaderDone(r)
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("reader completion released live process: %v", err)
	}
	zero := 0
	m.markWaiterDone(r, &zero)
	ownAdmissionForTest(t, s, a)
	m.markReaderDone(r) // repeated exit delivery must remain harmless
}

func TestWorkspaceAdmissionProjectRunnerHoldsUntilActualExit(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	runner := newProjectRunner(p.ID, "", longRunningProjectCommandForTest("echo supervision-admission-test"), nil, func(LogEntry) {})
	runner.workspaceAdmission = func(path string) (func(), error) { return s.beginWorkspaceOperationAtPath(p, path, "project-run") }
	t.Cleanup(func() { _ = runner.Stop() })
	if err := runner.Start(context.Background(), p.Path); err != nil {
		t.Fatal(err)
	}
	a := reserveAdmissionForTest(t, s, p, "session")
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("live service admitted: %v", err)
	}
	if err := runner.Stop(); err != nil {
		t.Fatal(err)
	}
	ownAdmissionForTest(t, s, a)
	if err := runner.Start(context.Background(), p.Path); !errors.Is(err, errWorkspaceSupervised) {
		t.Fatalf("restart bypassed: %v", err)
	}
}

func TestWorkspaceAdmissionProjectRunnerFailedLaunchReleasesOperation(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	runner := newProjectRunner(p.ID, "", "echo unused", nil, func(LogEntry) {})
	runner.workspaceAdmission = func(path string) (func(), error) { return s.beginWorkspaceOperationAtPath(p, path, "project-run") }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runner.Start(ctx, p.Path); err == nil {
		t.Fatal("cancelled launch succeeded")
	}
	a := reserveAdmissionForTest(t, s, p, "session")
	ownAdmissionForTest(t, s, a)
}

type delayedAdmissionSession struct{ *conflictTestSession }

func (*delayedAdmissionSession) Stop() {} // 请求停止尚不代表进程退出。

func TestWorkspaceAdmissionTemporaryAgentHoldsUntilProcessExit(t *testing.T) {
	s, p, _ := admissionProjectForTest(t)
	session := &conflictTestSession{done: make(chan error, 1)}
	// 回合已经结束（TurnFinished），但 Stop 只是"请求停止"，进程还没退出。
	sent := make(chan struct{}, 1)
	session.send = func(sink AgentRunSink) error {
		sink.AssistantText(`{"merged":"done"}`, "")
		sink.(AgentTurnSink).TurnFinished(nil)
		sent <- struct{}{}
		return nil
	}
	runner := &admissionStreamingRunner{session: &delayedAdmissionSession{session}}
	s.codebuddyRunner = runner
	var once sync.Once
	finish := func() { once.Do(func() { close(session.done) }) }
	defer finish()

	// 临时 Agent 的调用在进程退出（Done）之前不会返回 —— 这正是准入必须被保住的原因。
	callDone := make(chan error, 1)
	go func() {
		_, err := s.runConflictSuggestionAgent(context.Background(), p, "codebuddy", "review")
		callDone <- err
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("agent turn did not start")
	}

	a := reserveAdmissionForTest(t, s, p, "session")
	if err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned"); !errors.Is(err, errWorkspaceNotQuiescent) {
		t.Fatalf("turn completion released a live CLI: %v", err)
	}

	finish()
	select {
	case err := <-callDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("temporary agent call did not return after the process exited")
	}
	deadline := time.Now().Add(time.Second)
	for {
		err := s.transitionWorkspaceAdmission(context.Background(), a.ID, a.OwnerID, a.Epoch, "owned")
		if err == nil {
			break
		}
		if !errors.Is(err, errWorkspaceNotQuiescent) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
	}
}

type admissionStreamingRunner struct {
	runnerFunc
	session AgentSession
}

func (r *admissionStreamingRunner) StartSession(context.Context, AgentSessionRequest) (AgentSession, error) {
	return r.session, nil
}

// Simulate an admission created by a previous application version.
func (s *Server) reserveWorkspaceAdmissionTx(ctx context.Context, tx *sql.Tx, next map[string]WorkspaceAdmission, project Project, ownerID string) (WorkspaceAdmission, error) {
	if strings.TrimSpace(ownerID) == "" {
		return WorkspaceAdmission{}, errWorkspaceAdmissionStale
	}
	route := s.projectWorkspaceGuardRoute(project)
	domain, canonical, identity := "local", "", ""
	if route.local() {
		var err error
		canonical, err = canonicalWorkspacePath(project.Path)
		if err != nil {
			return WorkspaceAdmission{}, err
		}
		if runtime.GOOS == "windows" && isWSLUncPath(canonical) {
			return WorkspaceAdmission{}, errors.New("项目实际指向 WSL 目录，请选择对应 WSL Runner 后托管")
		}
		identity, err = workspaceDirectoryIdentity(canonical)
		if err != nil {
			return WorkspaceAdmission{}, err
		}
		if runtime.GOOS != "windows" && !s.projectWorkspaceGuardRoute(Project{Runner: project.Runner, Path: canonical}).local() {
			return WorkspaceAdmission{}, errors.New("项目实际指向 Windows 共享目录，请使用实际 Windows 路径建立项目后托管")
		}
	} else {
		domain = route.Key
	}
	for _, admission := range next {
		if admission.OwnerID == ownerID && admission.ProjectID == project.ID && admission.CanonicalPath == canonical && admission.DirectoryIdentity == identity {
			return admission, nil
		}
		if admission.OwnerID == ownerID || admission.ProjectID == project.ID || (canonical != "" && s.admissionOverlapsLocked(admission, workspaceScope{Path: canonical, Domain: domain})) {
			return WorkspaceAdmission{}, errWorkspaceSupervised
		}
	}
	now := time.Now().UTC()
	admission := WorkspaceAdmission{Domain: domain, ID: uuid.NewString(), ProjectID: project.ID, OwnerID: ownerID, OriginalPath: project.Path, CanonicalPath: canonical, DirectoryIdentity: identity, State: "pending", Epoch: 1, RecoveryState: "ready", CreatedAt: now, UpdatedAt: now}
	_, err := tx.ExecContext(ctx, `insert into workspace_admissions(id,project_id,owner_id,original_path,canonical_path,directory_identity,state,epoch,recovery_state,created_at,updated_at,domain) values (?,?,?,?,?,?,?,?,?,?,?,?)`, admission.ID, project.ID, ownerID, project.Path, canonical, identity, admission.State, admission.Epoch, admission.RecoveryState, now, now, domain)
	if err != nil {
		return WorkspaceAdmission{}, err
	}
	next[admission.ID] = admission
	return admission, nil
}

func (s *Server) transitionWorkspaceAdmission(ctx context.Context, id, ownerID string, epoch int64, target string) error {
	return s.withWorkspaceAdmissionTx(ctx, func(tx *sql.Tx, next map[string]WorkspaceAdmission) error {
		admission, exists := next[id]
		if !exists || admission.OwnerID != ownerID || admission.Epoch != epoch {
			return errWorkspaceAdmissionStale
		}
		if admission.RecoveryState != "ready" || s.admissionHasOperationsLocked(admission) {
			return errWorkspaceNotQuiescent
		}
		if target != "owned" && target != "releasing" {
			return errors.New("unsupported workspace admission transition")
		}
		if (target == "owned" && admission.State != "pending") || (target == "releasing" && admission.State != "owned" && admission.State != "pending") {
			return errWorkspaceAdmissionStale
		}
		if err := verifyWorkspaceAdmissionPath(admission); err != nil {
			return err
		}
		if err := supervisionRunsQuiescentTx(ctx, tx, ownerID); err != nil {
			return err
		}
		admission.State, admission.UpdatedAt = target, time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `update workspace_admissions set state=?,updated_at=? where id=?`, target, admission.UpdatedAt, id); err != nil {
			return err
		}
		next[id] = admission
		return nil
	})
}
