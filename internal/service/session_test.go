package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Jepson-Wang/mini_agent_backend/internal/agentclient"
	"github.com/Jepson-Wang/mini_agent_backend/internal/model"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/ptr"
	"github.com/Jepson-Wang/mini_agent_backend/internal/repository"
)

// ---- 任务派发 ----

// StartTask 建完任务必须把它发给 Agent。
func TestStartTask_DispatchesToAgent(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, ag *fakeAgent) {
		ctx := context.Background()
		u := seedUser(t, r)
		sess, err := s.Create(ctx, u, ptr.To("标题"))
		if err != nil {
			t.Fatalf("建会话: %v", err)
		}

		task, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("再来一单"), uniqueIdemKey())
		if err != nil {
			t.Fatalf("StartTask: %v", err)
		}
		assertDispatched(t, ag, task, "再来一单")
	})
}

// Create 只建会话:不建任务、不派发、不查配额。
//
// 建会话不再附带首个任务 —— 任务只能走 StartTask(带幂等键)。
// 配额管的是"建任务",所以这里给一个已经用满的配额,Create 照样成功。
func TestCreate_OnlyCreatesSession(t *testing.T) {
	r := withTx(t)
	ag := &fakeAgent{}
	// 配额已经用满:任何一次 Check 都会返回 ErrTaskQuotaExceeded。
	counter := &fakeCounter{n: 1}
	s := NewSessionService(r, ag, quotaWith(t, counter, 1, time.Hour))
	ctx := context.Background()
	u := seedUser(t, r)

	sess, err := s.Create(ctx, u, ptr.To("标题"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sess == nil || sess.SessionID == "" {
		t.Fatal("会话还是要建出来的")
	}
	if len(ag.started) != 0 {
		t.Errorf("不该派发,实际派了 %d 次", len(ag.started))
	}
	if counter.calls != 0 {
		t.Errorf("Create 不该查配额,实际查了 %d 次", counter.calls)
	}

	// 库里也确实没有这个会话的任务。
	tasks, err := r.Task.ListBySession(ctx, sess.SessionID, 10, 0)
	if err != nil {
		t.Fatalf("列任务: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("库里有 %d 条任务,期望 0", len(tasks))
	}
}

// 这条是整件事的关键:派发必须发生在任务落库之后。
//
// Agent 是同步的,它可能在几毫秒内就把 started 事件推回来,而那条事件
// 按 task_uid 去 UPDATE —— 任务没提交的话那一行对别的连接不可见,
// UPDATE 匹配不到,cas 返回 false(在它眼里只是"迟到的回调"),
// 任务就永远停在 pending 了。
//
// 验法:在假 Agent 的 StartTask 里,用**另一条连接**去查这个任务。
// 查得到 = 已经提交了;查不到 = StartTask 是在提交之前被调的。
//
// 这条**不能**用 withTx。withTx 把整个用例包在一个永不提交的事务里,
// 从别的连接看什么都看不见,断言会恒为假 —— 而要验的恰恰就是可见性。
// 代价是它真往库里写,所以自己收尾(t.Cleanup)。
func TestCreate_DispatchesAfterCommit(t *testing.T) {
	if testDB == nil {
		t.Skip("需要 TEST_DSN")
	}

	r := repository.New(testDB) // 不套外层事务
	ag := &fakeAgent{}
	s := NewSessionService(r, ag, nil)

	userID := seedUser(t, r)
	t.Cleanup(func() {
		// 顺序:任务 → 会话 → 用户,反着来会撞外键(将来加上的话)。
		testDB.Exec("DELETE FROM tasks WHERE user_id = ?", userID)
		testDB.Exec("DELETE FROM sessions WHERE user_id = ?", userID)
		testDB.Exec("DELETE FROM users WHERE id = ?", userID)
	})

	sess, err := s.Create(context.Background(), userID, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	var visibleElsewhere bool
	ag.onStart = func(req agentclient.StartTaskReq) {
		// 从连接池另取一条连接查 —— 只有提交过的数据才看得见。
		other := repository.New(testDB)
		if _, err := other.Task.GetByUID(context.Background(), req.TaskUID); err == nil {
			visibleElsewhere = true
		}
	}

	if _, err := s.StartTask(context.Background(), userID, sess.SessionID,
		ptr.To("跑一下"), uniqueIdemKey()); err != nil {
		t.Fatalf("StartTask: %v", err)
	}

	if len(ag.started) != 1 {
		t.Fatalf("派发了 %d 次,期望 1 次", len(ag.started))
	}
	if !visibleElsewhere {
		t.Error("派发时别的连接还查不到这个任务 —— " +
			"说明 StartTask 是在落库之前调的。Agent 推回来的 started 事件会打空,任务会永远停在 pending")
	}
}

// 派发失败要就地把任务标成 failed,不能留在 pending。
//
// 同步 Agent 只有这一次交接机会,交不出去就再没人会推动它。
// 留在 pending 的话,用户界面上是一个永远转圈的任务,还没人能解释为什么。
func TestCreate_DispatchFailureMarksTaskFailed(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, ag *fakeAgent) {
		ag.startErr = errors.New("connection refused: 10.0.0.7:50051")
		u := seedUser(t, r)

		sess, err := s.Create(context.Background(), u, nil)
		if err != nil {
			t.Fatalf("建会话: %v", err)
		}
		task, err := s.StartTask(context.Background(), u, sess.SessionID, ptr.To("跑一下"), uniqueIdemKey())
		// 任务确实建出来了,不该报错。
		if err != nil {
			t.Fatalf("派发失败不该让创建失败: %v", err)
		}
		if task.Status != model.TaskFailed {
			t.Errorf("Status = %q, 期望 %q", task.Status, model.TaskFailed)
		}
		if task.ErrorMsg == nil {
			t.Fatal("ErrorMsg 是 nil,用户看不到任何解释")
		}
		// 原因会回显给用户,不能带 gRPC 原文(里面是内网地址和端口)。
		for _, leak := range []string{"10.0.0.7", "50051", "connection refused"} {
			if strings.Contains(*task.ErrorMsg, leak) {
				t.Errorf("ErrorMsg 泄露了 %q: %q", leak, *task.ErrorMsg)
			}
		}

		// 返回的必须是重查之后那份,库里也得真的是 failed。
		got, err := r.Task.GetByUID(context.Background(), task.TaskUID)
		if err != nil {
			t.Fatalf("复查: %v", err)
		}
		if got.Status != model.TaskFailed {
			t.Errorf("库里 Status = %q", got.Status)
		}
	})
}

// 没注入 Agent 时任务照常建出来,停在 pending,只记 Warn。
// 和 TaskService 那边"没接上就只记日志"是同一个取向。
func TestCreate_NilAgentStillCreates(t *testing.T) {
	r := withTx(t)
	s := NewSessionService(r, nil, nil)
	u := seedUser(t, r)

	sess, err := s.Create(context.Background(), u, nil)
	if err != nil {
		t.Fatalf("建会话: %v", err)
	}
	task, err := s.StartTask(context.Background(), u, sess.SessionID, ptr.To("跑一下"), uniqueIdemKey())
	if err != nil {
		t.Fatalf("未注入 Agent 不该让创建失败: %v", err)
	}
	if task.Status != model.TaskPending {
		t.Errorf("Status = %q, 期望 %q", task.Status, model.TaskPending)
	}
}

// assertDispatched 验派发出去的那条请求。
func assertDispatched(t *testing.T, ag *fakeAgent, task *model.Task, wantInput string) {
	t.Helper()

	if len(ag.started) != 1 {
		t.Fatalf("派发了 %d 次,期望 1 次", len(ag.started))
	}
	got := ag.started[0]
	if got.TaskUID != task.TaskUID {
		t.Errorf("TaskUID = %q, 期望 %q", got.TaskUID, task.TaskUID)
	}
	if got.SessionID != task.SessionID {
		t.Errorf("SessionID = %q, 期望 %q", got.SessionID, task.SessionID)
	}
	if got.Input != wantInput {
		t.Errorf("Input = %q, 期望 %q", got.Input, wantInput)
	}
}

// TestSessionService
func TestSessionService_AllMethodsRejectOtherUsers(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, _ *fakeAgent) {
		ctx := context.Background()
		ownerID, sess, _ := seed(t, r)
		intruderID, _, _ := seed(t, r) // 另一个真实用户,不是随便编个 id

		calls := map[string]func() error{
			"SessionDetail": func() error {
				_, err := s.SessionDetail(ctx, intruderID, sess.SessionID)
				return err
			},
			"ModifyTheTitle": func() error {
				_, err := s.ModifyTheTitle(ctx, intruderID, sess.SessionID, ptr.To("被改了"))
				return err
			},
			"SoftDelete": func() error {
				return s.SoftDelete(ctx, intruderID, sess.SessionID)
			},
			"StartTask": func() error {
				_, err := s.StartTask(ctx, intruderID, sess.SessionID, ptr.To("插一条"), uniqueIdemKey())
				return err
			},
			"ListTasksWithSessionID": func() error {
				_, err := s.ListTasksWithSessionID(ctx, intruderID, sess.SessionID, 10, 0)
				return err
			},
		}
		for name, call := range calls {
			// 必须是 ErrSessionNotFound,不能是"无权限"。
			// 分得开的话,接口就成了 session_id 探测器。
			if err := call(); !errors.Is(err, model.ErrSessionNotFound) {
				t.Errorf("%s 拿别人的会话 = %v, 期望 ErrSessionNotFound", name, err)
			}
		}

		after, err := s.SessionDetail(ctx, ownerID, sess.SessionID)
		if err != nil {
			t.Fatalf("会话被删掉了: %v", err)
		}
		if after.Title == nil || *after.Title != "测试会话" {
			t.Errorf("标题被改成了 %v", after.Title)
		}
		tasks, err := s.ListTasksWithSessionID(ctx, ownerID, sess.SessionID, 10, 0)
		if err != nil {
			t.Fatalf("列任务: %v", err)
		}
		if len(tasks) != 1 { // seed 建的那一条
			t.Errorf("任务数 = %d, 期望 1 —— 有人往别人的会话里插进去了", len(tasks))
		}
	})
}

// ---- 幂等 ----

// 同键重放返回同一个任务,而且只派发一次。
//
// 这是"断线重连不会重复建任务"的全部保证:第二次 POST 带着同一个键来,
// 拿到的必须是第一次建出来的那个任务,Agent 不能再被派一次(否则一个问题
// 会被执行两遍,烧两轮 LLM、重复调有副作用的工具)。
func TestStartTask_SameKeyReturnsSameTaskAndDispatchesOnce(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, ag *fakeAgent) {
		ctx := context.Background()
		u := seedUser(t, r)
		sess, err := s.Create(ctx, u, nil)
		if err != nil {
			t.Fatalf("建会话: %v", err)
		}

		first, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("订票"), "key-a")
		if err != nil {
			t.Fatalf("第一次: %v", err)
		}
		second, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("订票"), "key-a")
		if err != nil {
			t.Fatalf("重放: %v", err)
		}

		if second.TaskUID != first.TaskUID {
			t.Errorf("重放拿到的 task_uid = %s, 期望原任务 %s", second.TaskUID, first.TaskUID)
		}
		if len(ag.started) != 1 {
			t.Errorf("派发了 %d 次, 期望只有第一次那 1 次", len(ag.started))
		}
		tasks, err := r.Task.ListBySession(ctx, sess.SessionID, 10, 0)
		if err != nil {
			t.Fatalf("列任务: %v", err)
		}
		if len(tasks) != 1 {
			t.Errorf("库里有 %d 个任务, 期望 1", len(tasks))
		}
	})
}

// 同键但输入或会话不同 → ErrIdempotencyKeyReused,而且不能多建任务、不能多派发。
//
// 只认键不比内容的话,客户端拿同一个键发了另一个问题,会悄悄拿到上一个问题的流 ——
// 用户以为是新问题的回答,实际是旧的,比报错更难发现。
func TestStartTask_SameKeyDifferentRequestIsRejected(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, ag *fakeAgent) {
		ctx := context.Background()
		u := seedUser(t, r)
		sessA, err := s.Create(ctx, u, nil)
		if err != nil {
			t.Fatalf("建会话 A: %v", err)
		}
		sessB, err := s.Create(ctx, u, nil)
		if err != nil {
			t.Fatalf("建会话 B: %v", err)
		}
		if _, err := s.StartTask(ctx, u, sessA.SessionID, ptr.To("原问题"), "key-b"); err != nil {
			t.Fatalf("第一次: %v", err)
		}

		if _, err := s.StartTask(ctx, u, sessA.SessionID, ptr.To("换了个问题"), "key-b"); !errors.Is(err, model.ErrIdempotencyKeyReused) {
			t.Errorf("同键不同输入: 期望 ErrIdempotencyKeyReused, 实际 %v", err)
		}
		if _, err := s.StartTask(ctx, u, sessB.SessionID, ptr.To("原问题"), "key-b"); !errors.Is(err, model.ErrIdempotencyKeyReused) {
			t.Errorf("同键不同会话: 期望 ErrIdempotencyKeyReused, 实际 %v", err)
		}

		if len(ag.started) != 1 {
			t.Errorf("派发了 %d 次, 期望 1", len(ag.started))
		}
		tasks, _ := r.Task.ListBySession(ctx, sessA.SessionID, 10, 0)
		if len(tasks) != 1 {
			t.Errorf("会话 A 有 %d 个任务, 期望 1", len(tasks))
		}
	})
}

// 重放不检查配额。
//
// 断线重连只是想续上同一个任务的流,不该被配额挡住 —— 配额管的是"建",
// 重放没有建。验法:第一次放行(配额没满),然后把配额拨成已满,重放必须仍然成功。
func TestStartTask_ReplaySkipsQuota(t *testing.T) {
	r := withTx(t)
	ag := &fakeAgent{}
	counter := &fakeCounter{n: 0}
	s := NewSessionService(r, ag, quotaWith(t, counter, 1, time.Hour))
	ctx := context.Background()
	u := seedUser(t, r)
	sess, err := s.Create(ctx, u, nil)
	if err != nil {
		t.Fatalf("建会话: %v", err)
	}

	first, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("订票"), "key-q")
	if err != nil {
		t.Fatalf("第一次: %v", err)
	}
	callsAfterFirst := counter.calls

	counter.n = 1 // 配额现在满了
	again, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("订票"), "key-q")
	if err != nil {
		t.Fatalf("配额已满时的重放应当成功, 实际: %v", err)
	}
	if again.TaskUID != first.TaskUID {
		t.Errorf("重放拿到 %s, 期望 %s", again.TaskUID, first.TaskUID)
	}
	if counter.calls != callsAfterFirst {
		t.Errorf("重放查了配额(%d -> %d 次)", callsAfterFirst, counter.calls)
	}

	// 对照:换一个新键就该被配额挡住,证明上面不是因为配额根本没生效。
	if _, err := s.StartTask(ctx, u, sess.SessionID, ptr.To("订票"), "key-q2"); !errors.Is(err, model.ErrTaskQuotaExceeded) {
		t.Errorf("新键应当被配额挡住, 实际 %v", err)
	}
}

// 归属校验排在幂等判断之前:别人拿着我的会话 ID 和键来,只能得到 404,
// 看不到"这个键已经用过"(那等于从键的冲突里探测会话是否存在)。
func TestStartTask_OwnershipBeforeIdempotency(t *testing.T) {
	withSessionSvc(t, func(t *testing.T, s *SessionService, r *repository.Repository, ag *fakeAgent) {
		ctx := context.Background()
		owner := seedUser(t, r)
		intruder := seedUser(t, r)
		sess, err := s.Create(ctx, owner, nil)
		if err != nil {
			t.Fatalf("建会话: %v", err)
		}
		if _, err := s.StartTask(ctx, owner, sess.SessionID, ptr.To("x"), "key-o"); err != nil {
			t.Fatalf("第一次: %v", err)
		}

		if _, err := s.StartTask(ctx, intruder, sess.SessionID, ptr.To("x"), "key-o"); !errors.Is(err, model.ErrSessionNotFound) {
			t.Errorf("期望 ErrSessionNotFound, 实际 %v", err)
		}
	})
}

// syncAgent 是线程安全的假 Agent,只数派发次数。
// fakeAgent 的 started 切片没有锁,并发用例不能用它。
type syncAgent struct {
	fakeAgent
	mu sync.Mutex
	n  int
}

func (a *syncAgent) StartTask(_ context.Context, _ agentclient.StartTaskReq) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	return nil
}

// 并发同键:两个请求同时查不到、同时 INSERT,唯一索引只放一个进去,
// 输的那个走 ErrTaskExists → 回查 → 按重放处理。结果必须是:
// 所有调用拿到同一个任务、只派发一次、库里只有一行。
//
// 这条要真的有两个连接同时写,所以不能用 withTx(单事务 = 单连接,
// 而且约束冲突会让事务进入 25P02)。真往库里写,自己收尾。
func TestStartTask_ConcurrentSameKey(t *testing.T) {
	if testDB == nil {
		t.Skip("需要 TEST_DSN")
	}

	r := repository.New(testDB)
	ag := &syncAgent{}
	s := NewSessionService(r, ag, nil)
	ctx := context.Background()

	userID := seedUser(t, r)
	t.Cleanup(func() {
		testDB.Exec("DELETE FROM tasks WHERE user_id = ?", userID)
		testDB.Exec("DELETE FROM sessions WHERE user_id = ?", userID)
		testDB.Exec("DELETE FROM users WHERE id = ?", userID)
	})
	sess, err := s.Create(ctx, userID, nil)
	if err != nil {
		t.Fatalf("建会话: %v", err)
	}

	const workers = 8
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
		uids  = make([]string, workers)
		errs  = make([]error, workers)
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start // 一起放跑,尽量撞在同一个窗口里
			task, err := s.StartTask(ctx, userID, sess.SessionID, ptr.To("并发"), "key-conc")
			errs[i] = err
			if task != nil {
				uids[i] = task.TaskUID
			}
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	for i := 1; i < workers; i++ {
		if uids[i] != uids[0] {
			t.Fatalf("worker %d 拿到 %s, worker 0 拿到 %s —— 并发同键建出了不同的任务", i, uids[i], uids[0])
		}
	}
	ag.mu.Lock()
	n := ag.n
	ag.mu.Unlock()
	if n != 1 {
		t.Errorf("派发了 %d 次, 期望 1", n)
	}
	var rows int64
	testDB.Raw("SELECT COUNT(*) FROM tasks WHERE user_id = ?", userID).Scan(&rows)
	if rows != 1 {
		t.Errorf("库里有 %d 行任务, 期望 1", rows)
	}
}
