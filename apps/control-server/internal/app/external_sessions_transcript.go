package app

// 终端原生会话的解析层：把 Claude Code 的 transcript 行还原成
// 「按轮次分组的消息 + 原始事件」。preview（只读）和 adopt（物化）共用同一份解析结果，
// 保证两边看到的内容完全一致。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// externalMaxParsedLines 是单份 transcript 的解析上限：17MB 会话约 1 万行，
// 300k 行（数百 MB）已经远超正常会话，继续读只会让预览/认领拖垮服务端。
const externalMaxParsedLines = 300_000

// externalMaxTranscriptBytes 是单份 transcript 的硬上限：正常会话最大 20MB 量级，
// 512MB 已经远超合理范围，继续解析只会把服务端拖到 OOM。
const externalMaxTranscriptBytes = 512 << 20

var errExternalTranscriptTooLarge = errors.New("external transcript is too large")

type externalTranscriptMessage struct {
	Role      string
	Content   string
	CreatedAt time.Time
}

type externalTranscriptEvent struct {
	Type      string
	Payload   json.RawMessage
	CreatedAt time.Time
}

type externalTranscriptTurn struct {
	Messages  []externalTranscriptMessage
	Events    []externalTranscriptEvent
	StartedAt time.Time
	EndedAt   time.Time
}

func (turn *externalTranscriptTurn) noteTime(at time.Time) {
	if at.IsZero() {
		return
	}
	if turn.StartedAt.IsZero() {
		turn.StartedAt = at
	}
	turn.EndedAt = at
}

func (turn *externalTranscriptTurn) empty() bool {
	return len(turn.Messages) == 0 && len(turn.Events) == 0
}

// parseExternalClaudeTranscript 流式解析 transcript。规则与 docs/59 §6.3 一致：
// 跳过 sidechain、注入文本与 compact 摘要；assistant 的 Agent/Task 工具块被剔除。
func parseExternalClaudeTranscript(ctx context.Context, sourcePath string) ([]externalTranscriptTurn, bool, error) {
	file, err := os.Open(sourcePath)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	if info, statErr := file.Stat(); statErr == nil && info.Size() > externalMaxTranscriptBytes {
		return nil, false, errExternalTranscriptTooLarge
	}

	reader := bufio.NewReaderSize(file, 1<<20)
	turns := make([]externalTranscriptTurn, 0, 16)
	current := &externalTranscriptTurn{}
	assistantIndex := make(map[string]int)
	lastTimestamp := time.Time{}
	lineNumber := 0

	for {
		if lineNumber%1024 == 0 && ctx.Err() != nil {
			return turns, false, ctx.Err()
		}
		line, tooLong, readErr := readLimitedLine(reader, externalMaxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return turns, false, readErr
		}
		if tooLong {
			// 超长行已按块丢弃，不保留内存；只记一行。
			lineNumber++
		} else if len(line) > 0 {
			lineNumber++
			if lineNumber > externalMaxParsedLines {
				if !current.empty() {
					turns = append(turns, *current)
				}
				return turns, true, nil
			}
			lastTimestamp = parseExternalTranscriptLine(line, current, assistantIndex, lastTimestamp, &turns)
		}
		if readErr != nil {
			break
		}
	}
	if !current.empty() {
		turns = append(turns, *current)
	}
	return turns, false, nil
}

// readLimitedLine 按块读取一行，超过 max 后只排空到换行，不再累积内存。
// bufio.Reader.ReadBytes 会把整行拼进一个切片，单行极大时先分配再丢弃；这里用
// ReadSlice 的分块语义避免这一点。
func readLimitedLine(reader *bufio.Reader, max int) ([]byte, bool, error) {
	var buffer []byte
	tooLong := false
	for {
		fragment, err := reader.ReadSlice('\n')
		if !tooLong && len(buffer)+len(fragment) > max {
			tooLong = true
			buffer = nil
		}
		if !tooLong {
			buffer = append(buffer, fragment...)
		}
		if err == nil {
			return buffer, tooLong, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			if len(buffer) == 0 && !tooLong {
				return nil, false, io.EOF
			}
			return buffer, tooLong, io.EOF
		}
		return buffer, tooLong, err
	}
}

// parseExternalTranscriptLine 返回该行之后的最新时间戳，供缺时间戳的行复用。
func parseExternalTranscriptLine(line []byte, current *externalTranscriptTurn, assistantIndex map[string]int, lastTimestamp time.Time, turns *[]externalTranscriptTurn) time.Time {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return lastTimestamp
	}
	var envelope externalTranscriptEnvelope
	if err := json.Unmarshal(line, &envelope); err != nil {
		return lastTimestamp
	}
	at := lastTimestamp
	if parsed := externalTranscriptTimestamp(envelope.Timestamp); !parsed.IsZero() {
		at = parsed
		lastTimestamp = at
	}
	if envelope.IsSidechain {
		return lastTimestamp
	}
	switch envelope.Type {
	case "user":
		text, hasToolResult := externalUserText(envelope.Message)
		if hasToolResult {
			current.noteTime(at)
			current.Events = append(current.Events, externalTranscriptEvent{Type: "user", Payload: append(json.RawMessage(nil), line...), CreatedAt: at})
			return lastTimestamp
		}
		if envelope.IsMeta || envelope.IsCompactSummary || envelope.IsVisibleInTranscriptOnly {
			return lastTimestamp
		}
		if strings.TrimSpace(text) == "" || isExternalInjectedText(text) {
			return lastTimestamp
		}
		// 一条真实提示词开启新一轮；之前的内容（如果有）先收口。
		if !current.empty() {
			*turns = append(*turns, *current)
		}
		*current = externalTranscriptTurn{}
		assistantIndex = resetExternalAssistantIndex(assistantIndex)
		current.noteTime(at)
		current.Messages = append(current.Messages, externalTranscriptMessage{Role: "user", Content: text, CreatedAt: at})
		return lastTimestamp
	case "assistant":
		current.noteTime(at)
		payload := stripExternalAgentToolUses(line)
		current.Events = append(current.Events, externalTranscriptEvent{Type: "assistant", Payload: payload, CreatedAt: at})
		text := externalAssistantText(envelope.Message)
		if strings.TrimSpace(text) == "" {
			return lastTimestamp
		}
		messageID := externalAssistantMessageID(envelope.Message)
		if messageID != "" {
			if index, ok := assistantIndex[messageID]; ok {
				current.Messages[index].Content = strings.TrimSpace(current.Messages[index].Content + "\n" + text)
				return lastTimestamp
			}
		}
		current.Messages = append(current.Messages, externalTranscriptMessage{Role: "assistant", Content: text, CreatedAt: at})
		if messageID != "" {
			assistantIndex[messageID] = len(current.Messages) - 1
		}
		return lastTimestamp
	}
	return lastTimestamp
}

// resetExternalAssistantIndex 清空合并表：先前的索引指向上一轮的消息切片。
func resetExternalAssistantIndex(index map[string]int) map[string]int {
	for key := range index {
		delete(index, key)
	}
	return index
}

func externalAssistantMessageID(message json.RawMessage) string {
	if len(message) == 0 {
		return ""
	}
	var envelope struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(message, &envelope) != nil {
		return ""
	}
	return envelope.ID
}

// stripExternalAgentToolUses 去掉顶层 Agent/Task 工具块。
//
// 子代理链路在 v1 不物化（sidechain 全跳过），如果保留这些块，前端的
// buildAgentExecutions 会建出永远拿不到日志的子代理节点，最终显示成「未完成子代理」。
func stripExternalAgentToolUses(line []byte) json.RawMessage {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(line, &envelope) != nil {
		return append(json.RawMessage(nil), line...)
	}
	rawMessage, ok := envelope["message"]
	if !ok {
		return append(json.RawMessage(nil), line...)
	}
	var message map[string]json.RawMessage
	if json.Unmarshal(rawMessage, &message) != nil {
		return append(json.RawMessage(nil), line...)
	}
	var blocks []json.RawMessage
	if json.Unmarshal(message["content"], &blocks) != nil || len(blocks) == 0 {
		return append(json.RawMessage(nil), line...)
	}
	filtered := make([]json.RawMessage, 0, len(blocks))
	changed := false
	for _, block := range blocks {
		var head struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(block, &head) == nil && head.Type == "tool_use" && (head.Name == "Agent" || head.Name == "Task") {
			changed = true
			continue
		}
		filtered = append(filtered, block)
	}
	if !changed {
		return append(json.RawMessage(nil), line...)
	}
	encodedBlocks, err := json.Marshal(filtered)
	if err != nil {
		return append(json.RawMessage(nil), line...)
	}
	message["content"] = encodedBlocks
	encodedMessage, err := json.Marshal(message)
	if err != nil {
		return append(json.RawMessage(nil), line...)
	}
	envelope["message"] = encodedMessage
	encoded, err := json.Marshal(envelope)
	if err != nil {
		return append(json.RawMessage(nil), line...)
	}
	return encoded
}

// ---- 预览用扁平视图 --------------------------------------------------------

type externalPreviewItem struct {
	kind    string
	message *Message
	event   *Event
	at      time.Time
}

func buildExternalPreviewItems(session ExternalSession, turns []externalTranscriptTurn) []externalPreviewItem {
	items := make([]externalPreviewItem, 0, 128)
	for turnIndex, turn := range turns {
		runID := fmt.Sprintf("external-run-%s-%d", session.AgentSessionID, turnIndex)
		for messageIndex, message := range turn.Messages {
			items = append(items, externalPreviewItem{
				kind: "message",
				at:   message.CreatedAt,
				message: &Message{
					ID:             fmt.Sprintf("external-msg-%s-%06d-%06d", session.AgentSessionID, turnIndex, messageIndex),
					ConversationID: session.ID,
					RunID:          runID,
					Role:           message.Role,
					Content:        message.Content,
					CreatedAt:      message.CreatedAt,
				},
			})
		}
		for eventIndex, event := range turn.Events {
			items = append(items, externalPreviewItem{
				kind: "event",
				at:   event.CreatedAt,
				event: &Event{
					ID:             fmt.Sprintf("external-evt-%s-%06d-%06d", session.AgentSessionID, turnIndex, eventIndex),
					ConversationID: session.ID,
					RunID:          runID,
					Type:           event.Type,
					Payload:        event.Payload,
					CreatedAt:      event.CreatedAt,
				},
			})
		}
	}
	// 稳定排序：同一毫秒内消息排在事件前，保证工具卡片锚点不漂。
	sort.SliceStable(items, func(left, right int) bool {
		lt, rt := items[left].at, items[right].at
		if lt.Equal(rt) {
			if items[left].kind != items[right].kind {
				return items[left].kind == "message"
			}
			return externalPreviewID(items[left]) < externalPreviewID(items[right])
		}
		return lt.Before(rt)
	})
	return items
}

func externalPreviewID(item externalPreviewItem) string {
	if item.message != nil {
		return item.message.ID
	}
	if item.event != nil {
		return item.event.ID
	}
	return ""
}
