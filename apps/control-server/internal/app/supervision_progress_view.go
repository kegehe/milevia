package app

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// supervisionProgress 是“现在在做什么”的权威快照，供界面显示实时进度。
//
// 为什么不能由前端猜：一次调度思考或一个实施回合可以安静地跑十几分钟，过程列表在
// 这期间可能一行都不涨；只看“最后一条事件”的话，把调度思考误报成卡死和把卡死误报成
// 正在执行，两种错误都会让用户做出错误决定（去点停止、或者干等）。阶段与起点只有
// 服务端知道——它们分别躺在 supervision_decisions、supervision_role_jobs 和
// supervision_wait_state 里，前端拿不到。
type supervisionProgress struct {
	// StartedAt 是会话第一次真正开始执行的时间（最早一条 session.started），
	// 不是草稿创建时间。事件会滚出最近 150 条窗口，所以单独查。
	StartedAt *time.Time `json:"startedAt,omitempty"`
	// Phase 取 scheduler / implementation / verification / review（角色作业的 kind 原样带入）
	// 或 waiting / idle。
	Phase string `json:"phase"`
	// PhaseStartedAt 是当前这一步的开始时间，界面据此显示“已 4 分 12 秒”。
	PhaseStartedAt *time.Time `json:"phaseStartedAt,omitempty"`
	// TaskID 是当前正在执行的任务，界面用来回答“到底在做哪一项”。
	TaskID string `json:"taskId,omitempty"`
	// LastProgressAt 是最近一次有新动静的时间：领域事件（排除心跳）、证据落库、
	// 角色会话里的新消息。等待期间它反映的是“复查还在跑”，界面据此换用“上次复查”文案。
	LastProgressAt *time.Time `json:"lastProgressAt,omitempty"`
}

const (
	supervisionPhaseScheduler = "scheduler"
	supervisionPhaseWaiting   = "waiting"
	supervisionPhaseIdle      = "idle"
)

// supervisionProgressTx 只读、只用索引命中的查询；它挂在详情接口上，每 2 秒会被调用一次。
func supervisionProgressTx(ctx context.Context, q sqlQueryer, ss supervisionSession, wait *supervisionWait) (supervisionProgress, error) {
	progress := supervisionProgress{Phase: supervisionPhaseIdle}
	markProgress := func(at time.Time) {
		if progress.LastProgressAt == nil || at.After(*progress.LastProgressAt) {
			value := at
			progress.LastProgressAt = &value
		}
	}

	var started time.Time
	if err := q.QueryRowContext(ctx, `select created_at from supervision_events where session_id=? and type='session.started' order by seq limit 1`, ss.ID).Scan(&started); err == nil {
		progress.StartedAt = &started
	} else if !errors.Is(err, sql.ErrNoRows) {
		return progress, err
	}

	// 阶段优先级：正在跑的角色作业 > 调度决策 > 等待复查 > 空闲。
	// 角色作业是真正占用墙钟的 CLI 回合；两者可能短暂同时存在（排队作业会带一条
	// pending 决策），优先级让结果仍然正确。
	var kind, taskID string
	var jobAt time.Time
	if err := q.QueryRowContext(ctx, `select kind,task_id,created_at from supervision_role_jobs where session_id=? and state in ('queued','running') order by created_at desc limit 1`, ss.ID).Scan(&kind, &taskID, &jobAt); err == nil {
		progress.Phase, progress.PhaseStartedAt, progress.TaskID = kind, &jobAt, taskID
	} else if !errors.Is(err, sql.ErrNoRows) {
		return progress, err
	}

	if progress.Phase == supervisionPhaseIdle {
		var decisionAt time.Time
		if err := q.QueryRowContext(ctx, `select created_at from supervision_decisions where session_id=? and state in ('pending','running','proposed') order by created_at desc,id desc limit 1`, ss.ID).Scan(&decisionAt); err == nil {
			progress.Phase, progress.PhaseStartedAt = supervisionPhaseScheduler, &decisionAt
		} else if !errors.Is(err, sql.ErrNoRows) {
			return progress, err
		}
	}

	if progress.Phase == supervisionPhaseIdle && wait != nil {
		progress.Phase = supervisionPhaseWaiting
	}

	// 心跳不是进展：等待复查（scheduler.waiting）、租约续期（scheduler.lease）。
	// 算进去会让“上次进展”永远是几十秒前，界面就再也提示不了真正的停滞。
	// 注意 scheduler.wait_recheck / context.captured 属于复查轮次本身，保留它们：
	// 等待阶段界面会把这一项标成“上次复查”，正好用来说明轮询还活着。
	var at time.Time
	if err := q.QueryRowContext(ctx, `select created_at from supervision_events where session_id=? and type not in ('scheduler.waiting','scheduler.lease') order by seq desc limit 1`, ss.ID).Scan(&at); err == nil {
		markProgress(at)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return progress, err
	}

	if err := q.QueryRowContext(ctx, `select created_at from supervision_evidence where session_id=? order by rowid desc limit 1`, ss.ID).Scan(&at); err == nil {
		markProgress(at)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return progress, err
	}

	// 角色会话里的新消息是“还在输出”的最早信号：回合内不会有领域事件，但助手消息会持续落库。
	// 只取最近一个关联会话，命中 (conversation_id, created_at desc) 索引。
	var conversationID string
	if err := q.QueryRowContext(ctx, `select conversation_id from supervision_run_links where session_id=? order by created_at desc limit 1`, ss.ID).Scan(&conversationID); err == nil && conversationID != "" {
		if err := q.QueryRowContext(ctx, `select created_at from messages where conversation_id=? order by created_at desc limit 1`, conversationID).Scan(&at); err == nil {
			markProgress(at)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return progress, err
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return progress, err
	}

	return progress, nil
}
