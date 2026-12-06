package model

import "time"

// Task 任务
type Task struct {
	ID        int64   `gorm:"primaryKey;autoIncrement"`
	TaskUID   string  `gorm:"type:char(26);not null;uniqueIndex:uk_tasks_uid"`
	SessionID string  `gorm:"type:char(26);not null;index:idx_tasks_session_created,priority:1"`
	UserID    int64   `gorm:"not null;index:idx_tasks_user_created,priority:1;uniqueIndex:uk_tasks_user_idem,priority:1"` // 冗余,鉴权/配额免 join;同时是幂等唯一索引的第一列
	Status    string  `gorm:"type:varchar(16);not null;default:pending;index:idx_tasks_status_updated,priority:1"`
	Input     *string `gorm:"type:text"` // 可空
	ErrorMsg  *string `gorm:"type:text"` // 可空:成功的任务这里就是 NULL,不是空串

	// IdempotencyKey 是建任务时客户端带来的幂等键(POST /sessions/:id/tasks 必填)。
	//
	// ★ 唯一索引是 (user_id, idempotency_key),键的作用域是**用户**不是会话:
	// 同一个键换了会话重放,要能被认出来并报 ErrIdempotencyKeyReused,
	// 而不是悄悄在另一个会话里再建一个任务。
	//
	// 可空指针:老数据(这一列加上之前建的任务)是 NULL。PG 的唯一索引允许多个 NULL,
	// 所以老数据不受影响,也不用回填。键永久有效,没有过期清理(见 CLAUDE.md 已知限制)。
	IdempotencyKey *string `gorm:"type:varchar(64);uniqueIndex:uk_tasks_user_idem,priority:2"`

	// Output 是 Agent 跑完给出的最终答复,只有 succeeded 的任务才有。
	//
	// 在此之前这个值是**被丢掉的** —— Agent 的 finished 事件里带着它,
	// 而 TaskEventHandler 只取了状态。于是"任务成功了"能查到,
	// "它到底答了什么"查不到,任何对话界面都没法做。
	//
	// 和 ErrorMsg 一样是可空 text,写入方必须限长(见 service.maxEventOutput):
	// text 在数据库这边没有上限,而这一列会跟着任务详情回显给用户。
	Output *string `gorm:"type:text"`

	// CancelReason 是用户点取消时填的理由,可空(没填就是 NULL,不是空串)。
	// 限长和 dto.CancelTaskReasonReq 的 max 对齐,超了会被 handler 挡在门外。
	CancelReason *string `gorm:"type:varchar(200)"`

	StartedAt  *time.Time
	FinishedAt *time.Time
	CreatedAt  time.Time `gorm:"not null;default:now();index:idx_tasks_session_created,priority:2,sort:desc;index:idx_tasks_user_created,priority:2,sort:desc"`
	UpdatedAt  time.Time `gorm:"not null;default:now();index:idx_tasks_status_updated,priority:2"`
}

func (Task) TableName() string { return "tasks" }

// 任务状态。落库是 varchar(16),别往里加更长的值。
//
// pending / running 是中间态,succeeded / failed / canceled 是终态。
// 「终态不再变」是整个状态机唯一的硬规则 —— repository 那几个 Mark* 方法
// 用一条带 status IN (...) 的 UPDATE 来兑现它,迟到的回调自然就落空了。
const (
	TaskPending   = "pending"
	TaskRunning   = "running"
	TaskSucceeded = "succeeded"
	TaskFailed    = "failed"
	TaskCanceled  = "canceled"
)

// IsTerminal 报告 status 是不是终态。
//
// 未知状态按「非终态」处理:真出现了库里存着没登记的值这种事,
// 让它还能被推动、被取消,好过卡死在那儿谁也动不了。
func IsTerminal(status string) bool {
	switch status {
	case TaskSucceeded, TaskFailed, TaskCanceled:
		return true
	default:
		return false
	}
}
