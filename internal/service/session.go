package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/Jepson-Wang/mini_agent_backend/internal/agentclient"
	"github.com/Jepson-Wang/mini_agent_backend/internal/model"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/trace"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/ulid"
	"github.com/Jepson-Wang/mini_agent_backend/internal/repository"
)

// listLimitDefault 是列表接口的默认页大小。
// 上限由仓库层的 maxListLimit 兜着,这里只管"没传"的情况。
const listLimitDefault = 20

type SessionService struct {
	repo  *repository.Repository
	agent agentclient.Client

	// quota 可以是 nil(表示这个部署不限额)。Check 是 nil 安全的,
	// 所以 StartTask 里不用判空。
	quota *TaskQuota
}

// NewSessionService 组装会话服务。
//
// ag 是任务派发用的 Agent 客户端。传 nil 表示这个部署不派发任务:
// 任务照常建出来,但会一直停在 pending,只记一条 Warn。
// 和 TaskService 那边同一个取向 —— 库里的记录才是权威,派发是之后的事。
// quota 传 nil 表示不限额,见 TaskQuota.Check。
func NewSessionService(repo *repository.Repository, ag agentclient.Client,
	quota *TaskQuota) *SessionService {

	return &SessionService{repo: repo, agent: ag, quota: quota}
}

// Create 只建一个空会话。
//
// 建会话不再附带首个任务:任务只能走 StartTask(POST /sessions/:id/tasks,
// 带幂等键、直接返回事件流)。所以这里没有配额检查 —— 配额管的是"建任务",
// 建一个空会话不花钱、不占 Agent。
func (s *SessionService) Create(ctx context.Context, userID int64,
	title *string) (*model.Session, error) {

	return s.repo.Session.Create(ctx, userID, title) // 已翻译成 ErrUserNotFound / ErrSessionExists
}

// dispatch 把任务交给 Agent 去跑,返回派发之后的任务。
//
// **必须在事务提交之后调用。** Agent 是同步的,它可能在几毫秒内就把
// started 事件推回来,而那条事件是按 task_uid 去 UPDATE 的 ——
// 事务还没提交的话那一行对别的连接根本不可见,UPDATE 匹配不到任何行,
// cas 返回 false(这在它眼里是"迟到的回调",不是错误),
// 于是任务永远停在 pending。这种 bug 只在 Agent 快、库慢的时候出现,
// 本地几乎复现不出来。
//
// 派发失败就地标记 failed,不是留在 pending:同步 Agent 只有这一次
// 交接机会,交不出去就再也没人会推动它了。留在 pending 的话,
// 用户界面上就是一个永远转圈的任务,而且没有任何地方能解释为什么。
func (s *SessionService) dispatch(ctx context.Context, task *model.Task) *model.Task {
	traceID := trace.FromContext(ctx)

	if s.agent == nil {
		slog.Warn("未注入 Agent 客户端,任务只建了记录没有派发",
			"task_uid", task.TaskUID, "trace_id", traceID)
		return task
	}

	var input string
	if task.Input != nil {
		input = *task.Input
	}

	err := s.agent.StartTask(ctx, agentclient.StartTaskReq{
		TaskUID:   task.TaskUID,
		SessionID: task.SessionID,
		Input:     input,
		TraceID:   traceID,
	})
	if err == nil {
		return task
	}

	slog.Error("派发任务给 Agent 失败,标记为失败",
		"task_uid", task.TaskUID, "trace_id", traceID, "error", err)

	// 给用户看的原因是一句固定文案,不带 err 原文。
	// agentclient 那边已经把 gRPC 的地址和 message 断掉了,这里再兜一层:
	// error_msg 是会跟着任务详情回显出去的,不能让下游的错误文本
	// 变成对外契约的一部分。
	msg := agentFailureReason(translateAgentErr(err))
	applied, markErr := s.repo.Task.MarkFailed(ctx, task.TaskUID, &msg)
	if markErr != nil {
		// 记录已经在库里了,标记失败又失败 —— 只能记下来,
		// 任务会停在 pending。不往上抛:任务确实建成功了。
		slog.Error("派发失败后标记任务失败也失败了",
			"task_uid", task.TaskUID, "trace_id", traceID, "error", markErr)
		return task
	}
	if !applied {
		// 没匹配到行说明状态已经被推动过了(极少见:StartTask 报错但
		// 流其实建起来了,事件先落了地)。以库里的为准。
		slog.Warn("派发失败但任务状态已被改动,不覆盖",
			"task_uid", task.TaskUID, "trace_id", traceID)
	}

	// 重查一次,别把 UPDATE 之前那份过期数据交给客户端。
	fresh, err := s.repo.Task.GetByUID(ctx, task.TaskUID)
	if err != nil {
		slog.Error("派发失败后重查任务失败",
			"task_uid", task.TaskUID, "trace_id", traceID, "error", err)
		return task
	}
	return fresh
}

// ListSessionsByUserID 根据用户 ID 返回 session 列表,带分页。
//
// 这个方法天然没有越权问题:user_id 是 WHERE 条件的一部分,
// 不是拿来事后比对的。所有列表接口都该长这样。
func (s *SessionService) ListSessionsByUserID(ctx context.Context, userID int64,
	limit, offset int) ([]model.Session, error) {

	return s.repo.Session.ListByUser(ctx, userID, limit, offset)
}

// SessionDetail 返回属于该用户的会话详情。
func (s *SessionService) SessionDetail(ctx context.Context, userID int64,
	sessionID string) (*model.Session, error) {

	return s.mustOwn(ctx, userID, sessionID)
}

// ModifyTheTitle 改标题。title 传 nil 表示清空。
func (s *SessionService) ModifyTheTitle(ctx context.Context, userID int64,
	sessionID string, title *string) (*model.Session, error) {

	if _, err := s.mustOwn(ctx, userID, sessionID); err != nil {
		return nil, err
	}

	ss, err := s.repo.Session.UpdateTheTitle(ctx, sessionID, title)
	if err != nil {
		// %s 不是 %d —— session_id 是 26 位字符串。
		return nil, fmt.Errorf("更新会话 %s 的标题: %w", sessionID, err)
	}
	return ss, nil
}

// SoftDelete 软删除属于该用户的会话。
func (s *SessionService) SoftDelete(ctx context.Context, userID int64, sessionID string) error {
	if _, err := s.mustOwn(ctx, userID, sessionID); err != nil {
		return err
	}

	// 包装必须放在 if err != nil 里面。写成
	//   err := ...; return fmt.Errorf("...: %w", err)
	// 的话,err 为 nil 时也会造出一个非 nil 的 error,
	// 于是这个方法**永远返回失败** —— 而且编译器不会说什么。
	if err := s.repo.Session.SoftDelete(ctx, sessionID); err != nil {
		return fmt.Errorf("软删除会话 %s: %w", sessionID, err)
	}
	return nil
}

// StartTask 在指定会话下建任务并派发,幂等键相同的重放直接返回原任务。
//
// 顺序是硬的:
//
//  1. mustOwn —— 归属校验最先。别人的会话在这里就是 404,
//     后面的"键冲突 / 配额超限"都不会泄露给非主人。
//  2. GetByIdemKey —— **查到就是重放**:校验会话和输入一致后原样返回,
//     不查配额、不再派发。断线重连(同键重新 POST)走的就是这条,
//     它只是想续上同一个任务的流,不该被配额挡住,更不该再起一个任务。
//  3. 查不到才 quota.Check → 建任务 → 派发。
//
// ★ 并发同键靠唯一索引 uk_tasks_user_idem 仲裁,不靠先查后写:两个请求可能同时
// 在第 2 步查不到,然后都去 INSERT,输的那个拿到 ErrTaskExists。此时再回查一次,
// 按第 2 步处理 —— 赢家已经落库了,一定查得到。先查后写不加锁是有缝的,
// 唯一约束才是真正的闸(八股:幂等靠唯一键 + 冲突回查,不靠应用层判断)。
//
// ★ 重放时 SessionID 和 Input 必须都一致,否则 ErrIdempotencyKeyReused(409)。
// 只认键不比内容的话,客户端拿同一个键发了另一个请求,会悄悄拿到上一个任务的流,
// 用户以为是新问题的回答,实际是旧问题的 —— 这种错位比报错更难发现。
func (s *SessionService) StartTask(ctx context.Context, userID int64,
	sessionID string, input *string, idemKey string) (*model.Task, error) {

	if _, err := s.mustOwn(ctx, userID, sessionID); err != nil {
		return nil, err
	}

	existing, err := s.repo.Task.GetByIdemKey(ctx, userID, idemKey)
	switch {
	case err == nil:
		return replayTask(existing, sessionID, input)
	case !errors.Is(err, model.ErrTaskNotFound):
		return nil, err
	}

	// 归属校验之后再查配额:配额超限这条信息只该给会话真正的主人。
	// 反过来的话,拿别人的 session_id 撞一下就能从"配额超限"和"会话不存在"
	// 的差别里判断出这个 ID 是不是真的存在。
	if err := s.quota.Check(ctx, userID); err != nil {
		return nil, err
	}

	taskUID, err := ulid.New()
	if err != nil {
		return nil, err
	}
	key := idemKey
	task := &model.Task{
		TaskUID: taskUID, SessionID: sessionID, UserID: userID,
		Input: input, IdempotencyKey: &key,
	}
	if err := s.repo.Task.Create(ctx, task); err != nil {
		if !errors.Is(err, model.ErrTaskExists) {
			return nil, err
		}
		// 撞了唯一索引:要么是并发同键(正常路径),要么是 task_uid 撞了(内部故障)。
		// 回查一次区分:查得到 = 同键的赢家,按重放处理;查不到 = 原样把错误交出去。
		existing, getErr := s.repo.Task.GetByIdemKey(ctx, userID, idemKey)
		if getErr != nil {
			return nil, getErr
		}
		return replayTask(existing, sessionID, input)
	}

	// Create 是单条写入,走到这里已经落库了,可以派发。
	return s.dispatch(ctx, task), nil
}

// replayTask 校验一次重放和原任务是不是同一个请求,是就返回原任务。
//
// 比的是归一化之后的字符串(nil 当空串):handler 已经 TrimSpace 过,
// 库里存的也是归一化后的值,两边口径一致才不会把同一个请求误判成冲突。
func replayTask(existing *model.Task, sessionID string, input *string) (*model.Task, error) {
	if existing.SessionID != sessionID || derefStr(existing.Input) != derefStr(input) {
		return nil, model.ErrIdempotencyKeyReused
	}
	return existing, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ListTasksWithSessionID 列出会话下的任务。
func (s *SessionService) ListTasksWithSessionID(ctx context.Context, userID int64,
	sessionID string, limit, offset int) ([]model.Task, error) {

	if _, err := s.mustOwn(ctx, userID, sessionID); err != nil {
		return nil, err
	}

	// TaskRepo.ListBySession 不像 SessionRepo.ListByUser 那样自己夹上限,
	// 所以这里必须夹住:limit<=0 会变成"不写 LIMIT 子句",也就是全表。
	switch {
	case limit <= 0:
		limit = listLimitDefault
	case limit > 100:
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	return s.repo.Task.ListBySession(ctx, sessionID, limit, offset)
}

// mustOwn 取出会话并确认它属于 userID。
//
// 不是本人的会话一律返回 model.ErrSessionNotFound,不返回"无权限"。
// 403 和 404 分开的话,这个接口就成了一台 session_id 探测器 ——
// 拿到 403 说明这个 ID 真实存在,拿到 404 说明不存在。对外必须是同一个结果。
//
// 归属校验放在这一层,不放 handler:handler 里出现 if x.UserID != userID
// 就是层错了(见 CLAUDE.md 的分层约定)。
func (s *SessionService) mustOwn(ctx context.Context, userID int64, sessionID string) (*model.Session, error) {
	// 参数非法也归到 NotFound。单独给一个"参数错误"会让调用方能区分
	// "ID 格式不对"和"ID 不属于我",格式那关 handler 已经把过了。
	if userID <= 0 || sessionID == "" {
		return nil, model.ErrSessionNotFound
	}

	sess, err := s.repo.Session.GetByID(ctx, sessionID)
	if err != nil {
		return nil, err // 已翻译成 model.ErrSessionNotFound
	}
	if sess.UserID != userID {
		return nil, model.ErrSessionNotFound
	}
	return sess, nil
}
