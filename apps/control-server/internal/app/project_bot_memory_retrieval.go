package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type projectMemoryRef struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
	Epoch   int64  `json:"epoch"`
}

type projectMemoryTurn struct {
	mu              sync.Mutex
	used            map[string]projectMemoryRef
	searches, bytes int
	delivered       []projectMemoryRef
}

type projectMemoryHint struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
	Text    string `json:"text"`
	Path    string `json:"path,omitempty"`
	Check   string `json:"checkId,omitempty"`
	Event   int64  `json:"eventId,omitempty"`
}

func (b *projectBotBridge) projectMemoryDependencies() []projectMemoryRef {
	b.projectMemory.mu.Lock()
	defer b.projectMemory.mu.Unlock()
	refs := make([]projectMemoryRef, 0, len(b.projectMemory.used))
	for _, ref := range b.projectMemory.used {
		refs = append(refs, ref)
	}
	slices.SortFunc(refs, func(a, b projectMemoryRef) int { return strings.Compare(a.ID, b.ID) })
	return refs
}

func (b *projectBotBridge) trackProjectMemoryDependencies(refs []projectMemoryRef) {
	b.projectMemory.mu.Lock()
	for _, ref := range refs {
		b.projectMemory.add(ref)
	}
	b.projectMemory.mu.Unlock()
	dependencies := b.projectMemoryDependencies()
	b.server.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, _ time.Time) {
		live.value.memoryDependencies = dependencies
	})
}

func (b *projectBotBridge) projectMemorySeen(id string) bool {
	b.projectMemory.mu.Lock()
	defer b.projectMemory.mu.Unlock()
	_, seen := b.projectMemory.used[id]
	return seen
}

func (t *projectMemoryTurn) add(ref projectMemoryRef) {
	if t.used == nil {
		t.used = make(map[string]projectMemoryRef)
	}
	if old, ok := t.used[ref.ID]; ok && old != ref {
		ref.Version = -1
	}
	t.used[ref.ID] = ref
}

func projectMemoryKeywords(query string) []string {
	query = strings.ToLower(truncateBotRunes(strings.TrimSpace(query), 320))
	words := strings.FieldsFunc(query, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !strings.ContainsRune("/\\._-", r)
	})
	keys := make([]string, 0, 14)
	for _, word := range words {
		word = strings.Trim(strings.ReplaceAll(word, "\\", "/"), "./")
		if utf8.RuneCountInString(word) >= 2 && !slices.Contains(keys, word) {
			keys = append(keys, word)
		}
		if len(keys) >= 8 {
			break
		}
	}
	for _, word := range words {
		chars := []rune(word)
		for i := 0; i+1 < len(chars) && len(keys) < 14; i++ {
			if !unicode.Is(unicode.Han, chars[i]) || !unicode.Is(unicode.Han, chars[i+1]) {
				continue
			}
			key := string(chars[i : i+2])
			if !slices.Contains(keys, key) && !slices.Contains([]string{"帮助", "帮我", "检查", "测试", "复查", "错误", "请先", "看看", "项目", "当前", "处理"}, key) {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func projectMemoryMentionsSpacedPath(query, path string) bool {
	isPathRune := func(r rune) bool {
		return strings.ContainsRune("/._-", r) || unicode.IsNumber(r) || unicode.IsLetter(r) && !unicode.Is(unicode.Han, r)
	}
	for {
		before, after, found := strings.Cut(query, path)
		if !found {
			return false
		}
		left, _ := utf8.DecodeLastRuneInString(strings.TrimSuffix(before, "./"))
		right, _ := utf8.DecodeRuneInString(after)
		if !isPathRune(left) && !isPathRune(right) {
			return true
		}
		query = after
	}
}

func projectMemoryRank(n projectMemoryNote, query string, keys []string) int {
	p := strings.ToLower(n.Path)
	body := strings.ToLower(n.Body)
	query = strings.ToLower(strings.ReplaceAll(query, "\\", "/"))
	if p != "" {
		if slices.Contains(keys, p) || strings.ContainsRune(p, ' ') && projectMemoryMentionsSpacedPath(query, p) {
			return 120
		}
		base := path.Base(p)
		// A supplied directory disambiguates duplicate filenames.
		if strings.Contains(query, "/"+base) {
			return 0
		}
		if strings.Contains(query, base) {
			return 100
		}
	}
	score := 0
	for _, key := range keys {
		if p != "" && strings.Contains(p, key) && !slices.Contains([]string{"test", "node", "check", "tests", "js", "src", "apps"}, key) {
			score += 15
		} else if strings.Contains(body, key) && !slices.Contains([]string{"测试", "检查", "node", "通过", "验证", "test"}, key) {
			score += 4
		}
	}
	return score
}

func (s *Server) selectProjectMemory(ctx context.Context, projectID, query string) ([]projectMemoryNote, int64, error) {
	keys := projectMemoryKeywords(query)
	if len(keys) == 0 {
		return nil, 0, nil
	}
	clauses, args := []string{}, []any{projectID, projectID}
	for _, key := range keys {
		clauses = append(clauses, "(instr(lower(body),?)>0 or instr(lower(scope),?)>0)")
		args = append(args, key, key)
	}
	rows, err := s.db.QueryContext(ctx, `with memory_scope as (
 select m.epoch,m.workspace from project_bot_memory_state m left join project_bot_settings b on b.project_id=m.project_id
 where m.project_id=? and m.enabled=1 and m.workspace<>'' and coalesce(b.enabled,1)=1
) select `+projectMemoryNoteColumns+`,(select epoch from memory_scope) from project_bot_memory_notes
where project_id=? and workspace=(select workspace from memory_scope) and state in ('active','confirmed')
and (`+strings.Join(clauses, " or ")+") order by updated_at desc,id", args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	type ranked struct {
		note  projectMemoryNote
		score int
	}
	var candidates []ranked
	var epoch int64
	for rows.Next() {
		n, err := scanProjectMemoryNote(rows, &epoch)
		if err != nil {
			return nil, 0, err
		}
		if score := projectMemoryRank(n, query, keys); score > 0 {
			candidates = append(candidates, ranked{n, score})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	slices.SortStableFunc(candidates, func(a, b ranked) int { return b.score - a.score })
	notes := make([]projectMemoryNote, 0, min(16, len(candidates)))
	for _, candidate := range candidates[:min(16, len(candidates))] {
		notes = append(notes, candidate.note)
	}
	return notes, epoch, nil
}

const projectMemorySnapshotTimeout = 500 * time.Millisecond

func (s *Server) projectMemoryProofCurrent(ctx context.Context, project Project, n projectMemoryNote, snapshot func(string) string) bool {
	scope := parseProjectMemoryScope(n.Scope)
	if n.Check == "" {
		if n.State != "confirmed" {
			return false
		}
		if n.Event == 0 {
			return true
		}
		var present bool
		err := s.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_events e join project_bot_assignments a on a.id=e.assignment_id
where a.project_id=? and a.id=? and e.id=? and e.kind in ('chat','answer','chat_answer'))`, project.ID, n.Assignment, n.Event).Scan(&present)
		return err == nil && present
	}
	if scope.Path == "" || scope.Runtime == "" || scope.Files == "" || scope.Runtime != cachedProjectMemoryHostNode() ||
		scope.Files != snapshot(scope.Path) {
		return false
	}
	var present bool
	err := s.db.QueryRowContext(ctx, `select exists(select 1 from project_bot_memory_proofs p join project_bot_checks k on k.id=p.check_id
join project_bot_candidates c on c.id=k.candidate_id join project_bot_assignments a on a.id=c.assignment_id and a.project_id=p.project_id
where p.project_id=? and p.check_id=? and p.scope=? and p.verdict='passed' and k.state='passed' and k.reviewer=1 and `+projectMemoryReceiptLink+` and `+projectBotResultCheckComplete+`
 and not exists(select 1 from project_bot_memory_proofs newer join project_bot_checks bad on bad.id=newer.check_id
 join project_bot_candidates other on other.id=bad.candidate_id
 where newer.project_id=p.project_id and newer.topic=p.topic and newer.scope=p.scope and newer.created_at>p.created_at
 and newer.verdict='failed' and bad.state='failed' and bad.reviewer=1 and other.task_id=c.task_id))`, project.ID, n.Check, n.Scope).Scan(&present)
	return err == nil && present
}

// Call with the server handoff lock. The caller sends the result locally
// before releasing that lock.
func (b *projectBotBridge) projectMemoryHints(ctx context.Context, query string, late bool) []projectMemoryHint {
	hints := []projectMemoryHint{}
	t := &b.projectMemory
	if late {
		if t.searches >= 2 {
			return hints
		}
		t.searches++
	}
	maxNotes := 2
	if late {
		maxNotes = 4
	}
	used := 0
	// Inherited dependencies are tracked independently from the hint budget.
	used = len(t.delivered)
	if used >= 4 || t.bytes >= 4096 || !botTextOK(query, 8000) {
		return hints
	}
	// The lookup includes the enable switches and workspace binding in its
	// database snapshot. Check the local workspace before reading any proof.
	lookup, finishLookup := context.WithTimeout(ctx, 125*time.Millisecond)
	s := b.server
	notes, epoch, err := s.selectProjectMemory(lookup, b.project.ID, query)
	finishLookup()
	if err != nil || len(notes) == 0 || notes[0].Workspace != projectMemoryWorkspace(b.project) {
		return hints
	}
	ctx, cancel := context.WithTimeout(ctx, projectMemorySnapshotTimeout)
	defer cancel()
	snapshot := b.projectMemorySnapshot(ctx)
	for _, n := range notes {
		if len(hints) >= maxNotes || used+len(hints) >= 4 {
			break
		}
		if ctx.Err() != nil {
			break
		}
		if b.projectMemorySeen(n.ID) || !s.projectMemoryProofCurrent(ctx, b.project, n, snapshot) {
			continue
		}
		hint := projectMemoryHint{ID: n.ID, Version: n.Version, Text: n.Body, Path: n.Path, Check: n.Check, Event: n.Event}
		next := append(hints, hint)
		raw, _ := json.Marshal(next)
		if t.bytes+len(raw) > 4096 {
			continue
		}
		hints = next
	}
	if len(hints) > 0 {
		raw, _ := json.Marshal(hints)
		t.bytes += len(raw)
		refs := make([]projectMemoryRef, 0, len(hints))
		for _, hint := range hints {
			refs = append(refs, projectMemoryRef{hint.ID, hint.Version, epoch})
		}
		t.delivered = append(t.delivered, refs...)
		b.trackProjectMemoryDependencies(refs)
		s.updateProjectBotActivity(b.turn, func(live *projectBotLiveActivity, _ time.Time) {
			live.value.MemoryReads = slices.Clone(t.delivered)
			live.value.MemoryBytes = t.bytes
		})
	}
	return hints
}

const projectMemoryDependenciesValid = `not exists(
 select 1 from project_bot_memory_dependencies d join project_bot_assignments a on a.id=m.assignment_id
 left join project_bot_settings b on b.project_id=a.project_id
 left join project_bot_memory_state s on s.project_id=a.project_id and s.enabled=1 and s.epoch=d.epoch and coalesce(b.enabled,1)=1
 left join project_bot_memory_notes n on n.project_id=a.project_id and n.workspace=s.workspace and n.id=d.note_id
 and n.version=d.version and n.state in ('active','confirmed')
 where d.memory_id=m.id and n.id is null)`

const projectMemoryDependenciesJSON = `coalesce((select json_group_array(json_object('id',d.note_id,'version',d.version,'epoch',d.epoch))
from project_bot_memory_dependencies d where d.memory_id=m.id),'[]')`

func (b *projectBotBridge) projectMemoryReplayFilter(ctx context.Context) func([]projectMemoryRef) bool {
	snapshot := b.projectMemorySnapshot(ctx)
	var checked map[projectMemoryRef]bool
	var state projectMemoryState
	var workspace string
	var enabled bool
	return func(refs []projectMemoryRef) bool {
		if len(refs) == 0 {
			return true
		}
		if checked == nil {
			checked = make(map[projectMemoryRef]bool)
			var stateErr, gateErr error
			state, stateErr = readProjectMemoryState(ctx, b.server.db, b.project.ID)
			enabled, gateErr = projectBotEnabled(ctx, b.server.db, b.project.ID)
			workspace = projectMemoryWorkspace(b.project)
			enabled = enabled && stateErr == nil && gateErr == nil && state.Enabled && workspace != "" && workspace == state.Workspace
		}
		if !enabled || ctx.Err() != nil {
			return false
		}
		for _, ref := range refs {
			if ref.Epoch != state.Epoch {
				return false
			}
			valid, known := checked[ref]
			if !known {
				n, err := scanProjectMemoryNote(b.server.db.QueryRowContext(ctx, "select "+projectMemoryNoteColumns+
					" from project_bot_memory_notes where project_id=? and workspace=? and id=? and version=? and state in ('active','confirmed')",
					b.project.ID, workspace, ref.ID, ref.Version))
				valid = err == nil && b.server.projectMemoryProofCurrent(ctx, b.project, n, snapshot)
				checked[ref] = valid
			}
			if !valid {
				return false
			}
		}
		b.trackProjectMemoryDependencies(refs)
		return true
	}
}

func filterProjectBotMemoryHistory(items []projectBotMemory, allows func([]projectMemoryRef) bool) []projectBotMemory {
	return slices.DeleteFunc(items, func(item projectBotMemory) bool { return !allows(item.Dependencies) })
}

func filterProjectBotReports(tasks []projectBotTask, allows func([]projectMemoryRef) bool) {
	for i := range tasks {
		task := &tasks[i]
		if task.Report == "" || task.reportDependencies == "" || task.reportDependencies == "[]" {
			continue
		}
		var refs []projectMemoryRef
		if json.Unmarshal([]byte(task.reportDependencies), &refs) != nil || !allows(refs) {
			task.Report = ""
		}
	}
}

func filterProjectBotWorkerNotes(notes []projectBotWorkerNote, allows func([]projectMemoryRef) bool) []projectBotWorkerNote {
	return slices.DeleteFunc(notes, func(note projectBotWorkerNote) bool { return !allows(note.Dependencies) })
}

func (b *projectBotBridge) useProjectMemoryHistory(ctx context.Context, items []projectBotMemory) []projectBotMemory {
	ctx, cancel := context.WithTimeout(ctx, projectMemorySnapshotTimeout)
	defer cancel()
	return filterProjectBotMemoryHistory(items, b.projectMemoryReplayFilter(ctx))
}

type projectMemoryPromptReader struct {
	bridge  *projectBotBridge
	payload map[string]any
	query   string
	body    *bytes.Reader
	images  []AgentAttachment
}

func (r *projectMemoryPromptReader) Read(dst []byte) (int, error) {
	if r.body != nil {
		return r.body.Read(dst)
	}
	// The first pipe read is the handoff to the already-started local CLI.
	// Later reads drain the accepted snapshot for this turn.
	b := r.bridge
	b.server.projectMemory.handoff.Lock()
	defer b.server.projectMemory.handoff.Unlock()
	if b.ctx.Err() != nil {
		return 0, io.EOF
	}
	ctx, cancel := context.WithTimeout(b.ctx, projectMemorySnapshotTimeout)
	defer cancel()
	allows := b.projectMemoryReplayFilter(ctx)
	if progress, ok := r.payload["workerProgress"].(projectBotMemory); ok {
		text := ""
		if progress.Text != "" && allows(progress.Dependencies) {
			text = progress.Text
		}
		r.payload["workerProgress"] = text
	}
	if notes, ok := r.payload["workerNotes"].([]projectBotWorkerNote); ok {
		r.payload["workerNotes"] = filterProjectBotWorkerNotes(notes, allows)
	}
	if detail, ok := r.payload["assignment"].(projectBotDetail); ok {
		filterProjectBotReports(detail.Tasks, allows)
		detail.Events = slices.DeleteFunc(detail.Events, func(event projectBotEvent) bool {
			if event.memoryDependencies == "" || event.memoryDependencies == "[]" {
				return false
			}
			var refs []projectMemoryRef
			return json.Unmarshal([]byte(event.memoryDependencies), &refs) != nil || !allows(refs)
		})
		r.payload["assignment"] = detail
	}
	if memory, ok := r.payload["memories"].([]projectBotMemory); ok {
		memory = filterProjectBotMemoryHistory(memory, allows)
		r.payload["memories"] = memory
		if older, ok := r.payload["olderConversationExcerpts"].([]projectBotMemory); ok {
			var summarizedThrough int64
			for _, item := range memory {
				if item.Kind == "summary" {
					summarizedThrough = max(summarizedThrough, item.SourceEvent)
				}
			}
			r.payload["olderConversationExcerpts"] = slices.DeleteFunc(older, func(item projectBotMemory) bool {
				return item.SourceEvent <= summarizedThrough || !allows(item.Dependencies)
			})
		}
	}
	if hints := b.projectMemoryHints(b.ctx, r.query, false); len(hints) > 0 {
		r.payload["projectMemory"] = hints
	}
	raw, err := json.Marshal(r.payload)
	if err != nil {
		return 0, err
	}
	if len(r.images) != 0 {
		raw, err = encodeClaudeUserFrame(string(raw), r.images...)
		if err != nil {
			return 0, err
		}
		raw = append(raw, '\n')
	}
	r.body = bytes.NewReader(raw)
	return r.body.Read(dst)
}
