package app

import (
	"context"
	"database/sql"
	"encoding/json"

	"strings"
	"sync"
)

// sqlQueryer 是 *sql.DB 与 *sql.Tx 的最小公共查询接口，供跨 DB/事务复用的查询辅助使用。
type sqlQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type assistantTextSink struct {
	mu     sync.Mutex
	text   strings.Builder
	onText func(string)
}

func (sink *assistantTextSink) Event(string, json.RawMessage) {}
func (sink *assistantTextSink) AssistantText(content, _ string) {
	if strings.TrimSpace(content) == "" {
		return
	}
	sink.mu.Lock()
	sink.text.WriteString(content)
	sink.mu.Unlock()
	if sink.onText != nil {
		sink.onText(content)
	}
}
func (sink *assistantTextSink) SessionIdentified(string) {}
func (sink *assistantTextSink) SessionInitialized()      {}

func (sink *assistantTextSink) String() string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return sink.text.String()
}
