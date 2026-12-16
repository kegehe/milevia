package app

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

func supervisionTextPrefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// 摘要只用于模型观察；原文和完整证据始终保留于数据库及过程接口。
func supervisionModelJSON(raw json.RawMessage) json.RawMessage {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return raw
	}
	var compact func(any) any
	compact = func(v any) any {
		switch item := v.(type) {
		case string:
			if len(item) > 4096 {
				return supervisionTextPrefix(item, 4096) + "\n[资料摘录已截断，完整内容保留于原始执行记录，不能当作完整证据]"
			}
		case []any:
			for i := range item {
				item[i] = compact(item[i])
			}
		case map[string]any:
			for key, child := range item {
				item[key] = compact(child)
			}
		}
		return v
	}
	return mustJSON(compact(value))
}

// 实施结果中的完整文件正文已经应用到工作区；观察只需要改动路径，避免每次决策
// 重复携带已经落盘的整份源码。
func supervisionCompactImplementationEdits(value any) any {
	object, ok := value.(map[string]any)
	if !ok {
		return value
	}
	edits, ok := object["edits"].([]any)
	if !ok {
		return value
	}
	compact := make([]any, 0, len(edits))
	for _, raw := range edits {
		edit, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		item := map[string]any{}
		if path, ok := edit["path"]; ok {
			item["path"] = path
		}
		if deleted, ok := edit["delete"]; ok {
			item["delete"] = deleted
		}
		compact = append(compact, item)
	}
	object["edits"] = compact
	return object
}

func supervisionModelRoleResult(kind string, raw json.RawMessage) json.RawMessage {
	value := supervisionModelJSON(raw)
	if kind != "implementation" {
		return value
	}
	var parsed any
	if json.Unmarshal(value, &parsed) != nil {
		return value
	}
	return mustJSON(supervisionCompactImplementationEdits(parsed))
}

func supervisionModelEventPayload(eventType string, raw json.RawMessage, checkResults map[string]json.RawMessage) json.RawMessage {
	value := supervisionModelJSON(raw)
	if eventType == "verification.completed" {
		var payload map[string]json.RawMessage
		var executionID string
		if json.Unmarshal(value, &payload) == nil && json.Unmarshal(payload["executionId"], &executionID) == nil {
			if details, ok := checkResults[executionID]; ok && bytes.Equal(payload["result"], details) {
				delete(payload, "result")
				return mustJSON(payload)
			}
		}
		return value
	}
	var payload map[string]any
	if json.Unmarshal(value, &payload) != nil {
		return value
	}
	if role, _ := payload["role"].(string); role != "implementation" {
		return value
	}
	if result, ok := payload["result"]; ok {
		payload["result"] = supervisionCompactImplementationEdits(result)
		return mustJSON(payload)
	}
	return value
}

func supervisionTaskSummary(raw json.RawMessage, descriptionLimit int) json.RawMessage {
	var value map[string]any
	if json.Unmarshal(raw, &value) != nil {
		return raw
	}
	if description, ok := value["description"].(string); ok && len(description) > descriptionLimit {
		value["description"] = supervisionTextPrefix(description, descriptionLimit)
		value["descriptionTruncated"] = true
		value["readFullTask"] = "使用read_context并携带taskId读取任务完整原文，禁止根据截断内容擅自减少需求"
	}
	return mustJSON(value)
}
