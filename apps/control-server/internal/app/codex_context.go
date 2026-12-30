package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

const (
	codexContextSource = "codex_rollout"
	codexContextPoll   = 1500 * time.Millisecond
	codexContextBudget = 1200 * time.Millisecond
	codexRolloutTail   = 2 * 1024 * 1024
	codexFinalTail     = 8 * 1024 * 1024
	codexHistoryTail   = 64 * 1024 * 1024
)

type codexContextSample struct {
	InputTokens int64
	UsedTokens  int64
	Window      int64
	RecordedAt  time.Time
}

type codexRolloutChunk struct {
	next    int64
	lines   []byte
	skipped bool
}

type codexRolloutRead func(context.Context, int64, int64) (codexRolloutChunk, error)
type codexRolloutLocate func(context.Context, []string) (codexRolloutRead, error)

const codexContextClockEvent = "milevia.codex.context.clock"

// Emit the launch time on the same host and stream as the CLI, before the
// first thread event. Millisecond Unix time matches Codex's rollout clock.
const codexContextClockCommand = `if milevia_clock=$(date +%s%3N 2>/dev/null); then case "$milevia_clock" in ''|*[!0-9]*) ;; *) printf '{"type":"` + codexContextClockEvent + `","unix_ms":%s}\n' "$milevia_clock" ;; esac; fi; `

// UUIDv7 embeds the thread creation date, which is also used by Codex in its
// rollout directory. Include adjacent dates for differences in local time.
func codexRolloutPatterns(thread uuid.UUID) []string {
	filename := "rollout-*-" + thread.String() + ".jsonl"
	if thread.Version() != 7 {
		return []string{"sessions/*/*/*/" + filename, "archived_sessions/" + filename}
	}
	seconds, nanos := thread.Time().UnixTime()
	day := time.Unix(seconds, nanos).UTC()
	patterns := make([]string, 0, 4)
	for _, delta := range []int{0, -1, 1} {
		patterns = append(patterns, "sessions/"+day.AddDate(0, 0, delta).Format("2006/01/02")+"/"+filename)
	}
	return append(patterns, "archived_sessions/"+filename)
}

func codexHomeEnv(environment []string) string {
	for i := len(environment) - 1; i >= 0; i-- {
		key, value, _ := strings.Cut(environment[i], "=")
		if key == "CODEX_HOME" || (runtime.GOOS == "windows" && strings.EqualFold(key, "CODEX_HOME")) {
			return value
		}
	}
	return ""
}

func localCodexHome(home, workDir string) string {
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			return filepath.Join(userHome, ".codex")
		}
		return ""
	}
	if !filepath.IsAbs(home) {
		return filepath.Join(workDir, home)
	}
	return home
}

func localCodexRollouts(home string) codexRolloutLocate {
	return func(ctx context.Context, patterns []string) (codexRolloutRead, error) {
		name, err := findLocalCodexRollout(ctx, home, patterns)
		if err != nil {
			return nil, err
		}
		return func(_ context.Context, offset, limit int64) (codexRolloutChunk, error) {
			return readLocalCodexRollout(home, name, offset, limit)
		}, nil
	}
}

func findLocalCodexRollout(ctx context.Context, home string, patterns []string) (string, error) {
	if home == "" {
		return "", fs.ErrNotExist
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return "", err
	}
	defer root.Close()
	for _, pattern := range patterns {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		matches, err := fs.Glob(root.FS(), pattern)
		if err != nil {
			return "", err
		}
		for _, match := range matches {
			name := filepath.FromSlash(match)
			if info, err := root.Stat(name); err == nil && info.Mode().IsRegular() {
				return name, nil
			}
		}
	}
	return "", fs.ErrNotExist
}

func openLocalCodexRollout(home, name string) (*os.File, int64, error) {
	root, err := os.OpenRoot(home)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	file, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, 0, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, 0, fs.ErrInvalid
	}
	return file, info.Size(), nil
}

func readLocalCodexRollout(home, name string, offset, limit int64) (codexRolloutChunk, error) {
	file, size, err := openLocalCodexRollout(home, name)
	if err != nil {
		return codexRolloutChunk{}, err
	}
	defer file.Close()
	if offset > size {
		offset = 0
	}
	// Keep one byte before the tail limit to distinguish a complete first
	// line from a line truncated by the read limit.
	start := max(offset, size-limit-1)
	data := make([]byte, size-start)
	n, err := file.ReadAt(data, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return codexRolloutChunk{}, err
	}
	data = data[:n]
	end := bytes.LastIndexByte(data, '\n') + 1
	chunk := codexRolloutChunk{next: start + int64(end), skipped: start > offset}
	data = data[:end]
	if chunk.skipped {
		_, data, _ = bytes.Cut(data, []byte{'\n'})
	}
	chunk.lines = data
	return chunk, nil
}

// Historical runs can be far behind the live tail of a resumed thread. Scan
// a larger bounded suffix locally with a fixed-size buffer, skipping large
// tool payloads and checking the request deadline between reads.
func readHistoricalLocalCodexContext(ctx context.Context, home string, patterns []string, since, until time.Time) codexContextSample {
	name, err := findLocalCodexRollout(ctx, home, patterns)
	if err != nil {
		return codexContextSample{}
	}
	file, size, err := openLocalCodexRollout(home, name)
	if err != nil {
		return codexContextSample{}
	}
	defer file.Close()
	start := max(0, size-codexHistoryTail-1)
	lines := bufio.NewReaderSize(io.NewSectionReader(file, start, size-start), 128*1024)
	skipLine := start > 0
	var reader codexRolloutReader
	for ctx.Err() == nil {
		line, err := lines.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			skipLine = true
			continue
		}
		if err != nil {
			break
		}
		if !skipLine {
			reader.consume(line, since, until)
		}
		skipLine = false
	}
	return reader.latest
}

// The execution host filters out the prompt, assistant and tool records. Byte
// offsets still account for every complete line, including multibyte output.
// Holding the final record until its newline is present avoids losing writes
// that are still in progress while the probe reads the file.
const codexRolloutFilter = `
	function token_count(line, prefix) {
		prefix = substr(line, 1, 512)
		if (!sub(/^[{][[:space:]]*"timestamp"[[:space:]]*:[[:space:]]*"[0-9TtZz:.+-]+"[[:space:]]*,[[:space:]]*/, "", prefix)) return 0
		sub(/^"ordinal"[[:space:]]*:[[:space:]]*[0-9]+[[:space:]]*,[[:space:]]*/, "", prefix)
		return prefix ~ /^"type"[[:space:]]*:[[:space:]]*"event_msg"[[:space:]]*,[[:space:]]*"payload"[[:space:]]*:[[:space:]]*[{][[:space:]]*"type"[[:space:]]*:[[:space:]]*"token_count"[[:space:]]*[,}]/
	}
	function emit(line) {
		if (!skip && token_count(line)) print line
		skip = 0
		pos += length(line) + 1
	}
	NR > 1 { emit(previous) }
	{ previous = $0 }
	END {
		if (NR && complete) emit(previous)
		printf "\t%.0f\n", pos
	}`

// Only the generated rollout filename patterns are expanded by the shell.
func shellCodexRollouts(run func(context.Context, string, int) ([]byte, error)) codexRolloutLocate {
	return func(ctx context.Context, patterns []string) (codexRolloutRead, error) {
		const cdHome = `CDPATH= cd "${CODEX_HOME:-$HOME/.codex}" || exit 1` + "\n"
		command := cdHome + "for file in " + strings.Join(patterns, " ") + `; do
			[ -f "$file" ] || continue
			printf '%s\n' "$file"
			break
		done`
		out, err := run(ctx, command, 1024)
		if err != nil {
			return nil, err
		}
		file := strings.TrimSpace(string(out))
		valid := false
		for _, pattern := range patterns {
			if matched, _ := path.Match(pattern, file); matched && fs.ValidPath(file) {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fs.ErrNotExist
		}
		return func(ctx context.Context, offset, limit int64) (codexRolloutChunk, error) {
			command := cdHome + "file=" + shellQuote(file) + "\n" + fmt.Sprintf(`
				[ -f "$file" ] || exit 1
				size=$(wc -c < "$file") || exit 1
				offset=%d
				if [ "$offset" -gt "$size" ]; then offset=0; fi
				start=$offset
				minimum=$((size - %d))
				if [ "$start" -lt "$minimum" ]; then start=$minimum; fi
				if [ "$start" -eq "$size" ]; then printf '%%s\n\t%%s\n' "$start" "$start"; exit 0; fi
				complete=0
				last=$(od -An -tu1 -j "$((size - 1))" -N 1 "$file") || exit 1
				if [ "$((last + 0))" -eq 10 ]; then complete=1; fi
				skip=0
				if [ "$start" -gt "$offset" ]; then skip=1; fi
				printf '%%s\n' "$start"
				tail -c "+$((start + 1))" "$file" | head -c "$((size - start))" |
				LC_ALL=C awk -v pos="$start" -v complete="$complete" -v skip="$skip" %s`, offset, limit+1, shellQuote(codexRolloutFilter))
			out, err := run(ctx, command, codexRolloutTail+64)
			if err != nil {
				return codexRolloutChunk{}, err
			}
			header, data, found := bytes.Cut(out, []byte{'\n'})
			start, startErr := strconv.ParseInt(string(header), 10, 64)
			marker := bytes.LastIndexByte(data, '\t')
			if !found || startErr != nil || start < 0 || marker < 0 || len(data) > codexRolloutTail+1 {
				return codexRolloutChunk{}, fs.ErrInvalid
			}
			footer, records := data[marker:], data[:marker]
			next, err := strconv.ParseInt(strings.TrimSpace(string(footer)), 10, 64)
			if err != nil || next < start || next-start > limit+1 || !bytes.HasSuffix(footer, []byte{'\n'}) {
				return codexRolloutChunk{}, fs.ErrInvalid
			}
			return codexRolloutChunk{next: next, lines: records, skipped: start > offset}, nil
		}, nil
	}
}

func (r *wslAgentRunner) codexRollouts(workDir, home string) codexRolloutLocate {
	environment := []string{"WSLENV="}
	if home != "" {
		environment = []string{"WSLENV=CODEX_HOME/u", "CODEX_HOME=" + home}
	}
	return shellCodexRollouts(func(ctx context.Context, script string, limit int) ([]byte, error) {
		// Match the CLI launch's distro, non-login shell and directory. A
		// user's default shell startup files could resolve a different home.
		script = "cd " + shellQuote(workDir) + " || exit 1\n" + script
		cmd := wslCommand(ctx, "-d", r.distro, "--exec", "/bin/sh", "-c", script)
		cmd.Env = environment
		out, _, err := runProbeCommandStreamsLimit(ctx, cmd, limit)
		return out, err
	})
}

func (r *sshRunner) codexRollouts(workDir string) (codexRolloutLocate, func()) {
	probe, closeProbe := r.client.isolatedProbeCommand()
	locate := shellCodexRollouts(func(ctx context.Context, script string, limit int) ([]byte, error) {
		command := sshSessionPrefix() + "cd " + shellQuote(workDir) + " || exit 1\nexec sh -c " + shellQuote(script)
		return probe(ctx, command, limit)
	})
	return locate, closeProbe
}

type codexRolloutReader struct {
	patterns []string
	locate   codexRolloutLocate
	file     codexRolloutRead
	offset   int64
	latest   codexContextSample
	last     codexRolloutUsage
	skipped  bool
}

func (reader *codexRolloutReader) sample(ctx context.Context, since, until time.Time) codexContextSample {
	return reader.sampleWithLimit(ctx, since, until, codexRolloutTail)
}

func (reader *codexRolloutReader) sampleWithLimit(ctx context.Context, since, until time.Time, limit int64) codexContextSample {
	if reader.file == nil {
		file, err := reader.locate(ctx, reader.patterns)
		if err != nil {
			return reader.latest
		}
		reader.file = file
	}
	if ctx.Err() != nil {
		return reader.latest
	}
	chunk, err := reader.file(ctx, reader.offset, limit)
	if err != nil {
		reader.file = nil
		reader.offset = 0
		return reader.latest
	}
	reader.offset = chunk.next
	reader.skipped = reader.skipped || chunk.skipped
	for data := chunk.lines; len(data) > 0; {
		line, tail, found := bytes.Cut(data, []byte{'\n'})
		if !found {
			break
		}
		data = tail
		reader.consume(line, since, until)
	}
	return reader.latest
}

func (reader *codexRolloutReader) consume(line []byte, since, until time.Time) {
	if !bytes.Contains(line, []byte(`"token_count"`)) {
		return
	}
	usage := parseCodexContextSample(line)
	sample := usage.sample
	if sample.RecordedAt.IsZero() || (!until.IsZero() && sample.RecordedAt.After(until)) {
		return
	}
	// Codex repeats the last usage in rate limit updates. Cumulative counts
	// distinguish a fresh request with the same last input and output sizes.
	repeated := usage.last == reader.last.last && usage.total == reader.last.total && !reader.last.sample.RecordedAt.IsZero()
	reader.last = usage
	if sample.RecordedAt.Before(since) || sample.RecordedAt.Before(reader.latest.RecordedAt) ||
		(repeated && (reader.latest.RecordedAt.IsZero() || sample.Window == reader.latest.Window)) {
		return
	}
	reader.latest = sample
	reader.skipped = false
}

type codexTokenUsage struct {
	Input      int64 `json:"input_tokens"`
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
	Reasoning  int64 `json:"reasoning_output_tokens"`
	Total      int64 `json:"total_tokens"`
}

type codexRolloutUsage struct {
	sample codexContextSample
	last   codexTokenUsage
	total  codexTokenUsage
}

func parseCodexContextSample(line []byte) codexRolloutUsage {
	var event struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type string `json:"type"`
			Info *struct {
				Last   codexTokenUsage `json:"last_token_usage"`
				Total  codexTokenUsage `json:"total_token_usage"`
				Window int64           `json:"model_context_window"`
			} `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &event) != nil || event.Type != "event_msg" || event.Payload.Type != "token_count" || event.Payload.Info == nil || event.Timestamp.IsZero() {
		return codexRolloutUsage{}
	}
	info := event.Payload.Info
	if info.Last.Total <= 0 || info.Last.Input < 0 || info.Last.Input > info.Last.Total || info.Window < 0 {
		return codexRolloutUsage{}
	}
	return codexRolloutUsage{
		sample: codexContextSample{InputTokens: info.Last.Input, UsedTokens: info.Last.Total, Window: info.Window, RecordedAt: event.Timestamp.UTC()},
		last:   info.Last, total: info.Total,
	}
}

type codexContextSink interface {
	recordCodexContext(codexContextSample)
}

type codexContextObserver struct {
	AgentRunSink
	ctx       context.Context
	cancel    context.CancelFunc
	started   time.Time
	clockDiff time.Duration
	locate    codexRolloutLocate
	close     func()
	target    codexContextSink
	mu        sync.Mutex
	finishing chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
	detached  atomic.Bool
}

func observeCodexContext(ctx context.Context, sink AgentRunSink, locate codexRolloutLocate, closeSource func(), remoteClock bool) (AgentRunSink, func()) {
	if closeSource == nil {
		closeSource = func() {}
	}
	target, ok := sink.(codexContextSink)
	if !ok || locate == nil {
		return sink, closeSource
	}
	ctx, cancel := context.WithCancel(ctx)
	observer := &codexContextObserver{AgentRunSink: sink, ctx: ctx, cancel: cancel, locate: locate, close: closeSource, target: target, finishing: make(chan struct{})}
	if !remoteClock {
		observer.started = time.Now().UTC()
	}
	return observer, observer.finish
}

func (o *codexContextObserver) setLaunchClock(clock time.Time) {
	o.mu.Lock()
	if !o.started.IsZero() {
		o.mu.Unlock()
		return
	}
	o.started = clock
	o.clockDiff = time.Now().UTC().Sub(clock)
	o.mu.Unlock()
	// Preserve the clock anchor for historical fallback after a restart.
	o.AgentRunSink.Event(codexContextClockEvent, mustJSON(map[string]int64{"unix_ms": clock.UnixMilli()}))
}

func (o *codexContextObserver) SessionIdentified(id string) {
	o.AgentRunSink.SessionIdentified(id)
	threadID, err := uuid.Parse(id)
	if err != nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	select {
	case <-o.finishing:
		return
	default:
	}
	if o.done != nil || o.started.IsZero() {
		return
	}
	o.done = make(chan struct{})
	go o.watch(threadID)
}

func (o *codexContextObserver) watch(thread uuid.UUID) {
	defer close(o.done)
	defer o.close()
	reader := codexRolloutReader{locate: o.locate, patterns: codexRolloutPatterns(thread)}
	ticker := time.NewTicker(codexContextPoll)
	defer ticker.Stop()
	var last codexContextSample
	read := func(ctx context.Context, final bool) {
		ctx, cancel := context.WithTimeout(ctx, codexContextBudget)
		defer cancel()
		if ctx.Err() != nil {
			return
		}
		sample := reader.sample(ctx, o.started, time.Time{})
		if final && reader.skipped {
			recovery := codexRolloutReader{file: reader.file, locate: reader.locate, patterns: reader.patterns}
			if recovered := recovery.sampleWithLimit(ctx, o.started, time.Time{}, codexFinalTail); recovered.RecordedAt.After(sample.RecordedAt) {
				sample = recovered
			}
		}
		if sample.UsedTokens > 0 && sample != last && !o.detached.Load() {
			last = sample
			sample.RecordedAt = sample.RecordedAt.Add(o.clockDiff)
			o.target.recordCodexContext(sample)
		}
	}
	read(o.ctx, false)
	for {
		select {
		case <-ticker.C:
			read(o.ctx, false)
		case <-o.finishing:
			// The final token_count can be flushed after turn.completed.
			if !o.detached.Load() {
				read(context.WithoutCancel(o.ctx), true)
			}
			return
		}
	}
}

func (o *codexContextObserver) finish() {
	o.stopOnce.Do(func() {
		close(o.finishing)
		o.cancel()
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.done == nil {
			o.close()
		}
	})
	o.mu.Lock()
	done := o.done
	o.mu.Unlock()
	if done != nil {
		timer := time.NewTimer(2 * codexContextBudget)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			// Filesystem and credential callbacks can ignore cancellation.
			// Let the watcher close its source when it eventually returns.
			o.detached.Store(true)
		}
	}
}
