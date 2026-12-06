package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Jepson-Wang/mini_agent_backend/internal/config"
	"github.com/Jepson-Wang/mini_agent_backend/internal/handler"
	"github.com/Jepson-Wang/mini_agent_backend/internal/model"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/ptr"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/response"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/sse"
)

// sseSID 是这条流对应的会话。
const sseSID = "01J8ZQXK7P2222222222222222"

// sseTaskUID 是被建出来的那个任务。sseEvent 造的事件都属于它。
const sseTaskUID = "01J8ZQXK7P3333333333333333"

// sseOtherTaskUID 是同一会话里的另一个任务:它的事件不许串进这条流。
const sseOtherTaskUID = "01J8ZQXK7P4444444444444444"

// ssePath 是建任务并开流的路径。
const ssePath = "/api/v1/sessions/" + sseSID + "/tasks"

// sseBody 是默认的请求体。
const sseBody = `{"input":"帮我订张票"}`

// sseOwner 是这个会话的主人(user id)。
const sseOwner = 7

// sseNilServiceCalls 记「在 nil 接收者上被调用过」的次数。
//
// 用来区分两件在响应体上**一模一样**的事:
//   - handler 干净地挡住了没接好的依赖(回 50000 + 一条「未注入 service」的日志);
//   - handler 放它过去,依赖在 nil 指针上炸,被 Recovery 兜成 50000。
//
// 两者的响应体完全一样(Recovery 和 notWired 都调 response.Fail(CodeInternal)),
// 光看响应分不出来 —— 所以只能从「有没有真的调到那个依赖」上分。
var sseNilServiceCalls atomic.Int32

// fakeSSEStream 是 handler.SSEStreamService 的假实现。
//
// 它按 afterID 过滤、按 limit 截断,行为和仓库层一致 ——
// 续传那条用例靠的就是这个语义。
type fakeSSEStream struct {
	mu sync.Mutex

	// ownerUserID 是会话的主人。别的人来访问一律 NotFound。
	ownerUserID int64
	// ownErr 非空时归属校验直接返回它(模拟仓库层故障)。
	ownErr error
	// listErr 非空时读事件直接返回它。
	listErr error

	// brokenRepo 模拟「仓库层的增量读坏了」:无视 afterID,总是返回最早那条。
	//
	// 用来验那个「游标没推进就停」的守卫。没有它,仓库一坏就是查库死循环。
	brokenRepo bool

	events []model.TaskEvent

	// status 是任务当前状态,GetTask 返回它。空串按 running 处理。
	status string
	// getErr 非空时 GetTask 直接返回它。
	getErr error

	// afterList 在 ListTaskEvents 每次**返回结果之后**同步调用一次(调用后清掉)。
	// 用来精确地在"读完事件"和"读状态"之间塞进新事件和终态 ——
	// 验 pump 的先后顺序。
	afterList func()

	// listCalls 记 ListTaskEvents 被调了几次。
	//
	// 用来看**查询次数**而不只是查询结果 —— 兜底轮询的开销模型是
	// 「连接数 × 频率」,它是个性能特征,不看次数看不出来。
	listCalls int
}

// listCount 返回 ListTaskEvents 的调用次数。
func (f *fakeSSEStream) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func (f *fakeSSEStream) MustOwnSession(_ context.Context, userID int64, sessionID string) error {
	if f == nil {
		// 走到这里说明 handler 没能挡住「接口里装着一个 nil 指针」这种接线错误,
		// 于是依赖在 nil 指针上被调了 —— 那正是要防的事。
		sseNilServiceCalls.Add(1)
		return errFake
	}
	if f.ownErr != nil {
		return f.ownErr
	}
	if sessionID != sseSID {
		return model.ErrSessionNotFound
	}
	if userID != f.ownerUserID {
		// 不是你的 —— 必须和「不存在」是同一个错误。
		return model.ErrSessionNotFound
	}
	return nil
}

func (f *fakeSSEStream) ListTaskEvents(_ context.Context, taskUID string,
	afterID int64, limit int) ([]model.TaskEvent, error) {

	if f == nil {
		sseNilServiceCalls.Add(1)
		return nil, errFake
	}
	out, hook, err := f.list(taskUID, afterID, limit)
	if hook != nil {
		hook() // 锁已经放开:hook 里可以再调 add / setStatus
	}
	return out, err
}

func (f *fakeSSEStream) list(taskUID string, afterID int64, limit int) ([]model.TaskEvent, func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, nil, f.listErr
	}
	var out []model.TaskEvent
	for _, ev := range f.events {
		if ev.TaskUID != taskUID {
			continue
		}
		if !f.brokenRepo && ev.ID <= afterID {
			continue
		}
		out = append(out, ev)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	hook := f.afterList
	f.afterList = nil
	return out, hook, nil
}

func (f *fakeSSEStream) GetTask(_ context.Context, taskUID string) (*model.Task, error) {
	if f == nil {
		sseNilServiceCalls.Add(1)
		return nil, errFake
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	status := f.status
	if status == "" {
		status = model.TaskRunning
	}
	return &model.Task{
		TaskUID: taskUID, SessionID: sseSID, UserID: sseOwner,
		Status: status, Input: ptr.To("帮我订张票"), CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}, nil
}

// setStatus 改任务状态(模拟 TaskEventHandler 推进状态)。
func (f *fakeSSEStream) setStatus(status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// fakeStarter 是 handler.TaskStarter 的假实现,**按幂等键记账**:
// 同一个键第二次来只返回原任务、不算"新建"。行为和 service.SessionService.StartTask 对齐。
type fakeStarter struct {
	mu sync.Mutex

	// err 非空时 StartTask 直接返回它。
	err error

	calls   int // StartTask 被调了几次(含重放)
	created int // 其中真正新建了任务的次数
	keys    map[string]string

	gotUserID int64
	gotSID    string
	gotInput  *string
	gotKey    string
}

func (f *fakeStarter) StartTask(_ context.Context, userID int64, sessionID string,
	input *string, idemKey string) (*model.Task, error) {

	if f == nil {
		sseNilServiceCalls.Add(1)
		return nil, errFake
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.gotUserID, f.gotSID, f.gotInput, f.gotKey = userID, sessionID, input, idemKey
	if f.err != nil {
		return nil, f.err
	}
	if f.keys == nil {
		f.keys = map[string]string{}
	}
	if _, seen := f.keys[idemKey]; !seen {
		f.keys[idemKey] = sseTaskUID
		f.created++
	}
	return &model.Task{
		TaskUID: f.keys[idemKey], SessionID: sessionID, UserID: userID,
		Status: model.TaskPending, Input: input, CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}, nil
}

func (f *fakeStarter) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// add 追加一条事件。
func (f *fakeSSEStream) add(ev model.TaskEvent) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
}

// lockedRecorder 给 httptest.ResponseRecorder 加一把锁。
//
// httptest.ResponseRecorder **不是并发安全的**:SSE handler 在一个 goroutine 里写,
// 测试在另一个 goroutine 里读,直接用会 data race。
type lockedRecorder struct {
	mu  sync.Mutex
	rec *httptest.ResponseRecorder
}

func (r *lockedRecorder) Header() http.Header { return r.rec.Header() }

func (r *lockedRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Write(p)
}

func (r *lockedRecorder) WriteHeader(code int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.WriteHeader(code)
}

func (r *lockedRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rec.Flush()
}

func (r *lockedRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Body.String()
}

func (r *lockedRecorder) code() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Code
}

func (r *lockedRecorder) header() http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rec.Header().Clone()
}

// sseConn 是一条正在跑的 SSE 连接。
type sseConn struct {
	rec    *lockedRecorder
	done   chan struct{}
	cancel context.CancelFunc
}

// waitBody 等到响应体里出现 want 为止。
func (c *sseConn) waitBody(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(c.rec.body(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待 %q 超时,实际收到:\n%s", want, c.rec.body())
}

// waitHub 等到 hub 里的订阅数变成 want。
func waitHub(t *testing.T, hub *sse.Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if hub.Count() == want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待订阅数变成 %d 超时,当前 %d", want, hub.Count())
}

// close 断开连接,并等 handler 真的退出。
func (c *sseConn) close(t *testing.T) {
	t.Helper()
	c.cancel()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatal("SSE handler 没有在客户端断开后退出")
	}
}

// sseCfg 是测试用的 SSE 配置:心跳和轮询都调短,免得用例干等。
func sseCfg() config.SSE {
	return config.SSE{
		PollInterval:      20 * time.Millisecond,
		Heartbeat:         40 * time.Millisecond,
		MaxConnPerSession: 2,
		MaxConnTotal:      100,
		MaxConnPerUser:    20,
		ReplayLimit:       200,
		MaxReplayPerDrain: 1000,
	}
}

// sseRouter 装一条带 SSE 的路由。
func sseRouter(svc handler.SSEStreamService, starter handler.TaskStarter, hub *sse.Hub,
	cfg config.SSE, shutdown <-chan struct{}) *gin.Engine {

	return handler.NewRouter(handler.Deps{
		SSEStream:   svc,
		TaskStarter: starter,
		SSEHub:      hub,
		SSEConfig:   cfg,
		Shutdown:    shutdown,
		Verifier:    fakeTokenVerifier{userID: sseOwner},
	})
}

// sseKey 是测试默认用的幂等键。
const sseKey = "key-1"

// newPost 造一个带登录态、带默认幂等键的 POST 请求。headers 里的值盖住默认值;
// 值为空串表示**不带**这个头。
func newPost(ctx context.Context, path, body string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer whatever")
	req.Header.Set("Idempotency-Key", sseKey)
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	return req
}

// doPost 发一个会在握手阶段就结束的请求(失败路径),同步返回。
func doPost(r *gin.Engine, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, newPost(context.Background(), path, body, headers))
	return w
}

// connect 开一条 SSE 连接(POST 建任务并开流)。
//
// 请求在另一个 goroutine 里跑:任务没到终态时 handler 不会自己结束,
// 只有客户端断开(cancel)才会。
func connect(t *testing.T, r *gin.Engine, headers map[string]string) *sseConn {
	t.Helper()
	return connectWith(t, r, ssePath, sseBody, headers)
}

func connectWith(t *testing.T, r *gin.Engine, path, body string, headers map[string]string) *sseConn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := newPost(ctx, path, body, headers)
	rec := &lockedRecorder{rec: httptest.NewRecorder()}
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.ServeHTTP(rec, req)
	}()
	return &sseConn{rec: rec, done: done, cancel: cancel}
}

// waitDone 等 handler 自己返回(任务到终态后服务端关流)。
func (c *sseConn) waitDone(t *testing.T) {
	t.Helper()
	select {
	case <-c.done:
	case <-time.After(3 * time.Second):
		t.Fatalf("handler 没有自己返回,当前收到:\n%s", c.rec.body())
	}
}

// frames 返回目前收到的所有非心跳帧。
func (c *sseConn) frames() []sseFrame {
	var out []sseFrame
	for _, f := range parseSSE(c.rec.body()) {
		if f.Comment == "" {
			out = append(out, f)
		}
	}
	return out
}

// sseFrame 是一条解析出来的 SSE 帧。
type sseFrame struct {
	ID    string
	Event string
	Data  string
	// Comment 是注释行(心跳)。有它就说明这一帧是心跳。
	Comment string
}

// parseSSE 把响应体拆成帧。
//
// 帧之间是空行,末尾也是空行 —— 按 "\n\n" 切正好。
func parseSSE(body string) []sseFrame {
	var out []sseFrame
	for _, chunk := range strings.Split(body, "\n\n") {
		if chunk == "" {
			continue
		}
		var f sseFrame
		for _, line := range strings.Split(chunk, "\n") {
			switch {
			case strings.HasPrefix(line, "id: "):
				f.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				f.Event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				f.Data = strings.TrimPrefix(line, "data: ")
			case strings.HasPrefix(line, ":"):
				f.Comment = line
			}
		}
		out = append(out, f)
	}
	return out
}

// eventFrame 找出第一条带指定事件名的帧。
func eventFrame(t *testing.T, body, event string) sseFrame {
	t.Helper()
	for _, f := range parseSSE(body) {
		if f.Event == event {
			return f
		}
	}
	t.Fatalf("没有找到 event=%s 的帧,实际收到:\n%s", event, body)
	return sseFrame{}
}

func sseEvent(id int64, typ, payload string) model.TaskEvent {
	return model.TaskEvent{
		ID:        id,
		TaskUID:   sseTaskUID,
		SessionID: sseSID,
		Seq:       id,
		Type:      typ,
		Payload:   payload,
		CreatedAt: time.Now(),
	}
}

// errFake 是一个假的库错误。
var errFake = errors.New("库炸了")

// frameNames 返回帧序列的事件名,方便一眼断言顺序。
func frameNames(frames []sseFrame) []string {
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, f.Event)
	}
	return out
}

// ---- 握手阶段:失败必须走统一外壳,而且不能留下任务 ----

// 没带令牌就是 401,而且 service 一次都不能被调用。
func TestSSE_RequiresAuth(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(svc, st, hub, sseCfg(), nil)

	req := httptest.NewRequest(http.MethodPost, ssePath, strings.NewReader(sseBody))
	req.Header.Set("Idempotency-Key", sseKey)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := decode(t, w); got.Code != response.CodeUnauthorized {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeUnauthorized, w.Body.String())
	}
	if st.callCount() != 0 {
		t.Errorf("未认证的请求走到了 StartTask")
	}
	if hub.Count() != 0 {
		t.Errorf("未认证的请求不该留下订阅,当前 %d", hub.Count())
	}
}

// 旧的会话级 GET /sessions/:id/stream 已经删了:路由不存在,不是 405 也不是流。
func TestSSE_OldGetStreamRouteIsGone(t *testing.T) {
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/"+sseSID+"/stream", nil)
	req.Header.Set("Authorization", "Bearer whatever")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if got := decode(t, w); got.Code != response.CodeNotFound {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeNotFound, w.Body.String())
	}
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Error("旧的 GET 流路由居然还在吐 event-stream")
	}
}

// **Idempotency-Key 缺失或非法 → 40000,fields 里用头名当键,StartTask 一次都不能被调用。**
//
// 必填:断线重连靠它认出"同一个请求"。放过一个没键的请求,
// 就等于给了客户端一条"断线必重复建任务"的路。
func TestSSE_IdempotencyKeyMissingOrInvalid(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  string // 空串 = 不带这个头
	}{
		{"缺失", ""},
		{"含空格", "has space"},
		{"含制表符", "a\tb"},
		{"含非 ASCII", "键-1"},
		{"65 个字符", strings.Repeat("a", 65)},
		{"只有空格", " "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeSSEStream{ownerUserID: sseOwner}
			st := &fakeStarter{}
			hub := sse.NewHub()
			r := sseRouter(svc, st, hub, sseCfg(), nil)

			w := doPost(r, ssePath, sseBody, map[string]string{"Idempotency-Key": tc.key})

			if got := decode(t, w); got.Code != response.CodeInvalidParam {
				t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeInvalidParam, w.Body.String())
			}
			if w.Code != http.StatusBadRequest {
				t.Errorf("HTTP 状态 = %d, 期望 400", w.Code)
			}
			if _, ok := fieldsOf(t, w)["Idempotency-Key"]; !ok {
				t.Errorf("fields 里没有 Idempotency-Key: %s", w.Body.String())
			}
			if st.callCount() != 0 {
				t.Error("非法的键不该走到 StartTask")
			}
		})
	}
}

// 合法的键:1 个字符、64 个字符、所有可见 ASCII 符号 —— 都放行。
func TestSSE_IdempotencyKeyBoundariesAccepted(t *testing.T) {
	for _, key := range []string{"a", strings.Repeat("k", 64), `!"#$%&'()*+,-./:;<=>?@[\]^_{|}~`} {
		svc := &fakeSSEStream{ownerUserID: sseOwner, status: model.TaskSucceeded}
		st := &fakeStarter{}
		r := sseRouter(svc, st, sse.NewHub(), sseCfg(), nil)

		conn := connect(t, r, map[string]string{"Idempotency-Key": key})
		conn.waitDone(t) // 终态任务:task + end 之后自己返回

		if st.callCount() != 1 || st.gotKey != key {
			t.Errorf("key=%q: StartTask 被调 %d 次,收到的键 %q", key, st.callCount(), st.gotKey)
		}
	}
}

// 建任务时 input 必填:缺失、null、空串、纯空白都是 40000,StartTask 不被调用。
//
// 只写 required 挡不住空串:Input 是 *string,required 对指针只判 nil ——
// 少了 notblank,{"input":""} 会一路建出一个空任务派给 Agent 空跑一轮。
func TestSSE_RequiresInput(t *testing.T) {
	for _, body := range []string{`{}`, `{"input":null}`, `{"input":""}`, `{"input":"   "}`, `not json`} {
		svc := &fakeSSEStream{ownerUserID: sseOwner}
		st := &fakeStarter{}
		r := sseRouter(svc, st, sse.NewHub(), sseCfg(), nil)

		w := doPost(r, ssePath, body, nil)
		if got := decode(t, w); got.Code != response.CodeInvalidParam {
			t.Errorf("body=%s: code = %d, 期望 %d", body, got.Code, response.CodeInvalidParam)
		}
		if st.callCount() != 0 {
			t.Errorf("body=%s: 不该走到 StartTask", body)
		}
	}
}

// StartTask 收到的参数:身份来自令牌,input 去掉首尾空白,键原样。
func TestSSE_StartTaskReceivesNormalizedArgs(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner, status: model.TaskSucceeded}
	st := &fakeStarter{}
	r := sseRouter(svc, st, sse.NewHub(), sseCfg(), nil)

	conn := connectWith(t, r, ssePath, `{"input":"  再订一张  "}`, map[string]string{"Idempotency-Key": "k-42"})
	conn.waitDone(t)

	if st.gotUserID != sseOwner {
		t.Errorf("userID = %d, 期望来自令牌的 %d", st.gotUserID, sseOwner)
	}
	if st.gotSID != sseSID {
		t.Errorf("sessionID = %q", st.gotSID)
	}
	if st.gotInput == nil || *st.gotInput != "再订一张" {
		t.Errorf("input = %v, 期望去掉首尾空白", st.gotInput)
	}
	if st.gotKey != "k-42" {
		t.Errorf("key = %q", st.gotKey)
	}
}

// **别人的会话 → 404,不是 403,而且不会建任务。**
//
// 分开的话这个接口就成了 session_id 探测器:拿到 403 说明这个 ID 真实存在。
func TestSSE_OtherUsersSessionLooksMissing(t *testing.T) {
	// 路由上的令牌代表 sseOwner,而会话的主人不是他。
	svc := &fakeSSEStream{ownerUserID: 999}
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(svc, st, hub, sseCfg(), nil)

	w := doPost(r, ssePath, sseBody, nil)

	got := decode(t, w)
	if got.Code != response.CodeNotFound {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeNotFound, w.Body.String())
	}
	if w.Code != http.StatusNotFound {
		t.Errorf("HTTP 状态 = %d, 期望 404", w.Code)
	}
	if strings.Contains(w.Body.String(), "403") {
		t.Errorf("响应里出现了 403: %s", w.Body.String())
	}
	if st.callCount() != 0 {
		t.Error("归属校验没过却走到了 StartTask —— 别人的会话里被建出了任务")
	}
	if hub.Count() != 0 {
		t.Errorf("归属校验没过就不该留下订阅,当前 %d", hub.Count())
	}
}

// session_id 格式不对 → 40000,统一外壳。
func TestSSE_BadSessionID(t *testing.T) {
	st := &fakeStarter{}
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, st, sse.NewHub(), sseCfg(), nil)

	w := doPost(r, "/api/v1/sessions/xxx/tasks", sseBody, nil)

	if got := decode(t, w); got.Code != response.CodeInvalidParam {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeInvalidParam, w.Body.String())
	}
	if st.callCount() != 0 {
		t.Error("格式不对的会话 ID 不该走到 StartTask")
	}
}

// StartTask 的业务错误走统一外壳:键冲突 409 / 配额 429 / 会话不存在 404,
// 而且没有订阅被留下。
func TestSSE_StartTaskErrorsUseEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		code   int
		status int
	}{
		{"键冲突", model.ErrIdempotencyKeyReused, response.CodeIdempotencyConflict, http.StatusConflict},
		{"配额", model.ErrTaskQuotaExceeded, response.CodeQuotaExceeded, http.StatusTooManyRequests},
		{"会话不存在", model.ErrSessionNotFound, response.CodeNotFound, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hub := sse.NewHub()
			st := &fakeStarter{err: tc.err}
			r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, st, hub, sseCfg(), nil)

			w := doPost(r, ssePath, sseBody, nil)

			if got := decode(t, w); got.Code != tc.code {
				t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, tc.code, w.Body.String())
			}
			if w.Code != tc.status {
				t.Errorf("HTTP 状态 = %d, 期望 %d", w.Code, tc.status)
			}
			if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
				t.Error("握手失败却已经写了 event-stream 响应头")
			}
			if hub.Count() != 0 {
				t.Errorf("握手失败不该留下订阅,当前 %d", hub.Count())
			}
		})
	}
}

// 依赖没注入 → 500,不是 404,也不能 panic。
//
// 路由照常注册是有意的:"接口不存在"和"接口没接好"是两回事。
func TestSSE_NilDepsFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		deps handler.Deps
	}{
		{"SSEStream 为 nil", handler.Deps{
			TaskStarter: &fakeStarter{}, SSEHub: sse.NewHub(), SSEConfig: sseCfg(),
		}},
		{"TaskStarter 为 nil", handler.Deps{
			SSEStream: &fakeSSEStream{ownerUserID: sseOwner}, SSEHub: sse.NewHub(), SSEConfig: sseCfg(),
		}},
		// hub 没了连接数上限就算不出来,那等于没有上限。
		{"SSEHub 为 nil", handler.Deps{
			SSEStream: &fakeSSEStream{ownerUserID: sseOwner}, TaskStarter: &fakeStarter{}, SSEConfig: sseCfg(),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.deps.Verifier = fakeTokenVerifier{userID: sseOwner}
			w := doPost(handler.NewRouter(tc.deps), ssePath, sseBody, nil)

			if got := decode(t, w); got.Code != response.CodeInternal {
				t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeInternal, w.Body.String())
			}
		})
	}
}

// **接口里装着一个 nil 指针 → 500,不是 panic。**
//
// Deps.SSEStream / TaskStarter 是接口字段。接线方写
// `SSEStream: (*service.TaskEventService)(nil)` 时,接口本身不是 nil,
// `== nil` 判不出来 —— 一调方法就在 nil 指针上炸。
//
// ★ 断言不能只看响应码:Recovery 和 notWired 都回 `response.Fail(CodeInternal)`,
// **响应体一模一样**,光看码分不出「干净地拒绝」和「炸了之后被兜住」。
// 所以这条断言的是「那个没接好的依赖一次都不该被调用」。
func TestSSE_TypedNilDepsFailClosed(t *testing.T) {
	var nilStream *fakeSSEStream // 有类型、无值
	var nilStarter *fakeStarter  // 有类型、无值

	for _, tc := range []struct {
		name    string
		stream  handler.SSEStreamService
		starter handler.TaskStarter
	}{
		{"SSEStream", nilStream, &fakeStarter{}},
		{"TaskStarter", &fakeSSEStream{ownerUserID: sseOwner}, nilStarter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sseNilServiceCalls.Store(0)
			r := sseRouter(tc.stream, tc.starter, sse.NewHub(), sseCfg(), nil)

			w := doPost(r, ssePath, sseBody, nil)

			if got := decode(t, w); got.Code != response.CodeInternal {
				t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeInternal, w.Body.String())
			}
			if got := sseNilServiceCalls.Load(); got != 0 {
				t.Errorf("没接好的依赖被调用了 %d 次 —— 它会被 nil 指针炸掉,再被 Recovery 兜成 500,"+
					"看起来像服务故障,实际是接线 bug", got)
			}
		})
	}
}

// ---- 连接数上限:被拒的请求不能留下孤儿任务 ----

// 每会话的连接数上限 → 50302,**而且 StartTask 没有被第二次调用**。
//
// ★ 这是整个握手顺序里最容易被"顺手调整"的一条:上限检查必须在 StartTask 之前。
// 反过来的话,被拒的请求已经建了任务、花了配额、起了一整轮 LLM 循环,
// 却没有任何连接在看它 —— 一个孤儿任务,用户还以为请求失败了、会再发一次。
func TestSSE_PerSessionConnectionLimit_NoOrphanTask(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxConnPerSession = 1
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(svc, st, hub, cfg, nil)

	first := connect(t, r, nil)
	defer first.close(t)
	waitHub(t, hub, 1)
	if st.callCount() != 1 {
		t.Fatalf("第一条连接该调 StartTask 1 次, 实际 %d", st.callCount())
	}

	// 第二条连接(另一个键)就该被拒。
	w := doPost(r, ssePath, sseBody, map[string]string{"Idempotency-Key": "key-2"})

	got := decode(t, w)
	if got.Code != response.CodeSSEOverloaded {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeSSEOverloaded, w.Body.String())
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("HTTP 状态 = %d, 期望 503", w.Code)
	}
	if st.callCount() != 1 {
		t.Errorf("被拒的请求调用了 StartTask(总共 %d 次)—— 留下了一个没人看的孤儿任务", st.callCount())
	}
	if st.created != 1 {
		t.Errorf("created = %d, 期望 1", st.created)
	}
}

// 全局连接数上限 → 50302,同样不能调 StartTask。
func TestSSE_GlobalConnectionLimit_NoOrphanTask(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxConnTotal = 1
	cfg.MaxConnPerSession = 5
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, st, hub, cfg, nil)

	first := connect(t, r, nil)
	defer first.close(t)
	waitHub(t, hub, 1)

	w := doPost(r, ssePath, sseBody, map[string]string{"Idempotency-Key": "key-2"})

	if got := decode(t, w); got.Code != response.CodeSSEOverloaded {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeSSEOverloaded, w.Body.String())
	}
	if st.callCount() != 1 {
		t.Errorf("被拒的请求调用了 StartTask(总共 %d 次)", st.callCount())
	}
}

// **单用户连接数上限 → 50302。**
//
// 只有「每会话」和「全局」两个闸的话,一个账号拥有 N 个会话就能开
// N × MaxConnPerSession 条连接,把全局预算吃光,别的用户全部连不上。
// 这条把「每会话」的上限调大,好让拒绝的的确来自单用户那一级。
func TestSSE_PerUserConnectionLimit_NoOrphanTask(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxConnPerSession = 5
	cfg.MaxConnPerUser = 1
	cfg.MaxConnTotal = 100
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, st, hub, cfg, nil)

	first := connect(t, r, nil)
	defer first.close(t)
	waitHub(t, hub, 1)

	w := doPost(r, ssePath, sseBody, map[string]string{"Idempotency-Key": "key-2"})

	if got := decode(t, w); got.Code != response.CodeSSEOverloaded {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeSSEOverloaded, w.Body.String())
	}
	if st.callCount() != 1 {
		t.Errorf("被拒的请求调用了 StartTask(总共 %d 次)", st.callCount())
	}
}

// **归属校验在连接数上限之前**。
//
// 顺序反过来(先看上限)的话,别人的会话在被占满时会回 503 而不是 404 ——
// 那等于告诉别人这个 session_id 真实存在。
func TestSSE_OwnershipCheckedBeforeConnectionLimit(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxConnPerSession = 1
	// 会话的主人是 999,而令牌代表 7。
	svc := &fakeSSEStream{ownerUserID: 999}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, cfg, nil)

	// 先占掉唯一的那个名额(用会话主人自己的令牌)。
	owner := handler.NewRouter(handler.Deps{
		SSEStream:   &fakeSSEStream{ownerUserID: 999},
		TaskStarter: &fakeStarter{},
		SSEHub:      hub,
		SSEConfig:   cfg,
		Verifier:    fakeTokenVerifier{userID: 999},
	})
	first := connect(t, owner, nil)
	defer first.close(t)
	waitHub(t, hub, 1)

	// 现在用另一个用户的身份来连:必须是 404,不能是 503。
	w := doPost(r, ssePath, sseBody, nil)

	if got := decode(t, w); got.Code != response.CodeNotFound {
		t.Fatalf("code = %d, 期望 %d (body=%s)", got.Code, response.CodeNotFound, w.Body.String())
	}
}

// ---- 流阶段 ----

// 成功 → 200,响应头是 text/event-stream,**首帧是 task**:没有 id 行,data 是任务。
func TestSSE_FirstFrameIsTask(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(7, "thinking", "我在想想"))
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 7")

	if conn.rec.code() != http.StatusOK {
		t.Errorf("HTTP 状态 = %d, 期望 200", conn.rec.code())
	}
	hd := conn.rec.header()
	if got := hd.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if hd.Get("Cache-Control") != "no-cache" {
		t.Errorf("Cache-Control = %q", hd.Get("Cache-Control"))
	}
	// X-Accel-Buffering 少了这条,nginx 会攒着一起发,实时性就没了。
	if hd.Get("X-Accel-Buffering") != "no" {
		t.Errorf("X-Accel-Buffering = %q, 期望 no", hd.Get("X-Accel-Buffering"))
	}

	frames := conn.frames()
	if len(frames) < 2 {
		t.Fatalf("帧太少: %+v", frames)
	}
	first := frames[0]
	if first.Event != "task" {
		t.Fatalf("首帧 event = %q, 期望 task", first.Event)
	}
	// ★ 没有 id 行:task 帧不是事件,不该推进客户端的续传游标。
	if first.ID != "" {
		t.Errorf("task 帧不该带 id 行: %q", first.ID)
	}
	var task struct {
		TaskUID   string `json:"task_uid"`
		SessionID string `json:"session_id"`
		Status    string `json:"status"`
		ID        *int64 `json:"id"`
		UserID    *int64 `json:"user_id"`
	}
	if err := json.Unmarshal([]byte(first.Data), &task); err != nil {
		t.Fatalf("task 帧的 data 不是合法 JSON: %v (%s)", err, first.Data)
	}
	if task.TaskUID != sseTaskUID || task.SessionID != sseSID {
		t.Errorf("task 帧的标识不对: %+v", task)
	}
	if task.Status == "" {
		t.Errorf("task 帧缺 status: %s", first.Data)
	}
	// 同 dto.TaskResp:不带自增主键和 user_id。
	if task.ID != nil || task.UserID != nil {
		t.Errorf("task 帧漏出了内部字段: %s", first.Data)
	}
}

// 事件帧:id 行 = 事件自增 id,event = 事件类型,data 带 task_uid / seq。
func TestSSE_EventFramesCarryIDAndData(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(41, "tool_call", `{"name":"read_file"}`))
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 41")
	body := conn.rec.body()
	frame := eventFrame(t, body, "tool_call")

	if frame.ID != "41" {
		t.Errorf("帧的 id = %q, 期望 41", frame.ID)
	}
	var payload struct {
		TaskUID   string `json:"task_uid"`
		SessionID string `json:"session_id"`
		Seq       int64  `json:"seq"`
		Type      string `json:"type"`
		Payload   string `json:"payload"`
		CreatedAt string `json:"created_at"`
	}
	if err := json.Unmarshal([]byte(frame.Data), &payload); err != nil {
		t.Fatalf("data 不是合法 JSON: %v (%s)", err, frame.Data)
	}
	if payload.TaskUID != sseTaskUID || payload.SessionID != sseSID || payload.Seq != 41 {
		t.Errorf("data 里的标识不对: %+v", payload)
	}
	if payload.Type != "tool_call" || payload.Payload != `{"name":"read_file"}` {
		t.Errorf("data 里的内容不对: %+v", payload)
	}
	if payload.CreatedAt == "" {
		t.Error("data 里缺 created_at")
	}
	// 帧尾必须是恰好两个换行。
	if !strings.Contains(body, "data: "+frame.Data+"\n\n") {
		t.Errorf("帧尾不是两个换行: %q", body)
	}
}

// 只推本任务的事件:同一会话里另一个任务的事件不许串进来。
func TestSSE_OnlyThisTasksEvents(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	other := sseEvent(3, "thinking", "别的任务的")
	other.TaskUID = sseOtherTaskUID
	svc.add(sseEvent(2, "thinking", "我的第一条"))
	svc.add(other)
	svc.add(sseEvent(4, "thinking", "我的第二条"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 4")
	body := conn.rec.body()
	if strings.Contains(body, "id: 3\n") || strings.Contains(body, "别的任务的") {
		t.Errorf("别的任务的事件串进来了:\n%s", body)
	}
}

// 连接建好之后来的事件,要被推出去。
func TestSSE_PushesNewEvents(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	// 等订阅登记上,否则事件可能在订阅之前就到了。
	waitHub(t, hub, 1)

	svc.add(sseEvent(9, "thinking", "新的进度"))
	hub.Notify(sseSID) // 模拟「有人写了新事件」(Hub 仍然按会话唤醒)

	conn.waitBody(t, "id: 9")
}

// 收到唤醒信号之后,兜底轮询的计时要被重置。
//
// 兜底轮询是**每连接**一次查询,连接一多就是「连接数 × 频率」的常驻开销
// (1000 条连接、1 秒一轮 ≈ 1000 QPS)。而收到信号时我们**已经**查过库了,
// 那一轮不需要立刻再补一次 —— 把计时推后,信号密的时候兜底轮询就几乎不触发,
// 它只在信号真的丢了(Redis 抖动、副本重启)时才顶上来。
//
// 这条测的是**查询次数**而不是查询结果:没有它,这个优化会被当成无用代码删掉 ——
// 而删掉之后功能照常,只是开销悄悄涨回去了。
func TestSSE_ResetPollTimerAfterSignal(t *testing.T) {
	cfg := sseCfg()
	// 周期要长到信号能在它之前密集到达,又要短到测试等得起。
	cfg.PollInterval = 300 * time.Millisecond

	svc := &fakeSSEStream{ownerUserID: sseOwner}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, cfg, nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	waitHub(t, hub, 1)
	base := svc.listCount()

	// 信号比轮询周期密(50ms < 300ms),而且**用固定节奏发** ——
	// 不能靠 waitBody 来控节奏:它会把所有信号挤在同一个轮询周期里,
	// 于是 ticker 一次都不到点,reset 与不 reset 表现一模一样,用例就成了摆设。
	const signals = 20
	for i := 1; i <= signals; i++ {
		svc.add(sseEvent(int64(100+i), "thinking", "密集的进度"))
		hub.Notify(sseSID)
		time.Sleep(50 * time.Millisecond)
	}

	conn.waitBody(t, "id: 120")

	// 信号期间,兜底轮询一次都不该触发。每次 pump 里 drain 只读一轮(没读满就停)。
	if got := svc.listCount(); got != base+signals {
		t.Errorf("查询次数 = %d, 期望 %d —— 收到信号后兜底轮询的计时没被重置,白查了 %d 次",
			got, base+signals, got-base-signals)
	}
}

// ---- 终态:end 帧,服务端关流 ----

// **任务到终态后收到 end 帧,handler 自己返回。**
//
// end 帧:没有 id 行,data 是终态任务;它排在所有事件之后。
func TestSSE_TerminalEmitsEndAndCloses(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	waitHub(t, hub, 1)

	svc.add(sseEvent(1, "started", ""))
	svc.add(sseEvent(2, "finished", `{"final_response":"好了"}`))
	svc.setStatus(model.TaskSucceeded) // 事件先落库、状态后改:和 TaskEventHandler 一致
	hub.Notify(sseSID)

	conn.waitDone(t) // 不需要客户端断开

	names := frameNames(conn.frames())
	want := []string{"task", "started", "finished", "end"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("帧序列 = %v, 期望 %v\n%s", names, want, conn.rec.body())
	}
	end := conn.frames()[len(want)-1]
	if end.ID != "" {
		t.Errorf("end 帧不该带 id 行: %q", end.ID)
	}
	var task struct {
		TaskUID string `json:"task_uid"`
		Status  string `json:"status"`
	}
	if err := json.Unmarshal([]byte(end.Data), &task); err != nil {
		t.Fatalf("end 帧的 data 不是合法 JSON: %v (%s)", err, end.Data)
	}
	if task.TaskUID != sseTaskUID || task.Status != model.TaskSucceeded {
		t.Errorf("end 帧的任务不对: %+v", task)
	}
	waitHub(t, hub, 0) // 订阅摘干净了
}

// **取消这种没有事件的终态也能结束流。**
//
// 取消、OnStreamError、回收器、派发失败这几种终态只写任务状态、不写事件。
// 只盯 finished/error 事件的话,这些任务的流永远不会结束 —— 这就是 pump 必须
// 靠查状态收尾的原因。
func TestSSE_TerminalWithoutEventsStillEnds(t *testing.T) {
	for _, status := range []string{model.TaskCanceled, model.TaskFailed} {
		t.Run(status, func(t *testing.T) {
			svc := &fakeSSEStream{ownerUserID: sseOwner}
			hub := sse.NewHub()
			r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

			conn := connect(t, r, nil)
			waitHub(t, hub, 1)

			svc.setStatus(status) // 一条事件都没有
			hub.Notify(sseSID)

			conn.waitDone(t)
			names := frameNames(conn.frames())
			if strings.Join(names, ",") != "task,end" {
				t.Fatalf("帧序列 = %v, 期望 [task end]", names)
			}
		})
	}
}

// 没有唤醒信号(没配 Redis)时,终态也靠兜底轮询收尾。
func TestSSE_TerminalDetectedByPollingWithoutSignal(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, nil)
	conn.waitBody(t, "event: task")

	svc.setStatus(model.TaskCanceled) // 不 Notify
	conn.waitDone(t)
	conn.waitBody(t, "event: end")
}

// **终态之前写入的事件,必须全部在 end 之前推出去 —— pump 的先后顺序。**
//
// TaskEventHandler.OnEvent 是先记事件、再改状态。所以 pump 必须**先读状态、再读事件**:
// 读到终态,就意味着终态前的事件都已经在库里了。
//
// 这条用例精确地卡在"读完事件"和"读状态"之间:第一次 ListTaskEvents 返回之后,
// 立刻塞进最后一条事件并把任务改成终态。
//   - 正确顺序(先 GetTask 再 drain):GetTask 时还是 running,这一轮不收尾;
//     下一轮读到终态,再 drain 一次,把最后那条事件推出去,然后才写 end。
//   - 错误顺序(先 drain 再 GetTask):drain 读完之后才读状态,读到终态就直接写 end,
//     最后那条事件(往往是 finished)永远没被推 —— 客户端收到 end 却缺了结尾事件。
func TestSSE_EventsBeforeTerminalAreAllPushedBeforeEnd(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(1, "started", ""))
	svc.afterList = func() {
		svc.add(sseEvent(2, "finished", `{"final_response":"好了"}`))
		svc.setStatus(model.TaskSucceeded)
	}
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, nil)
	conn.waitDone(t)

	names := frameNames(conn.frames())
	want := []string{"task", "started", "finished", "end"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("帧序列 = %v, 期望 %v —— end 之前漏推了终态前写入的事件\n%s", names, want, conn.rec.body())
	}
}

// **单轮上限截断时,即使已经是终态也不能提前写 end。**
//
// drain 有单轮上限(MaxReplayPerDrain):超出的下一轮继续。如果 pump 只看"读到终态"
// 就写 end,上限之后还没推完的事件就丢了。
func TestSSE_TerminalWithTruncatedDrainDoesNotEndEarly(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxReplayPerDrain = 2
	svc := &fakeSSEStream{ownerUserID: sseOwner, status: model.TaskSucceeded}
	for i := 1; i <= 5; i++ {
		svc.add(sseEvent(int64(i), "thinking", "第几条"))
	}
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), cfg, nil)

	conn := connect(t, r, nil)
	conn.waitDone(t)

	names := frameNames(conn.frames())
	want := []string{"task", "thinking", "thinking", "thinking", "thinking", "thinking", "end"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("帧序列 = %v, 期望 %v\n%s", names, want, conn.rec.body())
	}
}

// ---- 断线重连:同键 + Last-Event-ID 续上同一个任务的流 ----

// **同键重连带 Last-Event-ID 从断点续。**
//
// 第一次 POST 收到一部分事件后客户端断开(任务继续在后台跑);
// 然后带同一个 Idempotency-Key 和 Last-Event-ID 重新 POST:
//   - 没有再建任务(fakeStarter.created 仍是 1);
//   - 只收到断点之后的事件,已经收到的不重发;
//   - 任务在断线期间跑完了 → 这次 pump 补完剩余事件后写 end 并返回。
func TestSSE_ReconnectWithSameKeyResumesFromLastEventID(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	st := &fakeStarter{}
	hub := sse.NewHub()
	r := sseRouter(svc, st, hub, sseCfg(), nil)

	svc.add(sseEvent(5, "started", ""))
	svc.add(sseEvent(6, "thinking", "第二条"))
	first := connect(t, r, nil)
	first.waitBody(t, "id: 6")
	first.close(t) // 客户端断线
	waitHub(t, hub, 0)

	// 断线期间任务继续跑完。
	svc.add(sseEvent(7, "tool_call", "{}"))
	svc.add(sseEvent(8, "finished", "{}"))
	svc.setStatus(model.TaskSucceeded)

	second := connect(t, r, map[string]string{"Last-Event-ID": "6"})
	second.waitDone(t)

	if st.created != 1 || st.callCount() != 2 {
		t.Errorf("created = %d, calls = %d, 期望同键重放只建一次(1 / 2)", st.created, st.callCount())
	}
	names := frameNames(second.frames())
	want := []string{"task", "tool_call", "finished", "end"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("重连后的帧序列 = %v, 期望 %v\n%s", names, want, second.rec.body())
	}
	body := second.rec.body()
	if strings.Contains(body, "id: 5\n") || strings.Contains(body, "id: 6\n") {
		t.Errorf("续传不该重发已经收到的事件:\n%s", body)
	}
}

// 不带 Last-Event-ID 的重连从头发,而且已经跑完的任务一进来就 task → 事件 → end → 关流。
func TestSSE_ReplayOfFinishedTaskWithoutCursor(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner, status: model.TaskFailed}
	svc.add(sseEvent(5, "started", ""))
	svc.add(sseEvent(6, "error", "boom"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, nil)
	conn.waitDone(t)

	names := frameNames(conn.frames())
	if strings.Join(names, ",") != "task,started,error,end" {
		t.Fatalf("帧序列 = %v", names)
	}
}

// **带着别的任务的 lastID 来连 → 归零从头发,不能跳过本任务的事件。**
//
// 库的 id 是全局自增的:别的任务的游标可能比本任务的所有事件都大,
// 照着它读「id > 游标」会一条都读不到 —— 用户看到的是一段空白的流。
func TestSSE_ForeignLastIDRestartsFromBeginning(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(5, "thinking", "第一条"))
	svc.add(sseEvent(6, "thinking", "第二条"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	// 100 是「别的任务」的游标:比本任务的所有事件都大。
	conn := connect(t, r, map[string]string{"Last-Event-ID": "100"})
	defer conn.close(t)

	conn.waitBody(t, "id: 5")
	conn.waitBody(t, "id: 6")
}

// **外来游标落在本任务两条事件的空隙里 → 必须归零重发。**
//
// 和上一条是两回事:那条的游标(100)比本任务**所有**事件都大,走的是
// 「游标指在末尾之后」;这条的游标(7)正好卡在 id=5 和 id=9 中间,
// 走的是「游标指在空隙里」。两条分支必须都在。
//
// 破坏后果:把「空隙里」那条分支的 `return 0, nil` 改成 `return lastID, nil`,
// 本任务 id=5 的事件**永远收不到**,前端只看到后半段。
func TestSSE_ForeignLastIDInGapRestartsFromBeginning(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(5, "thinking", "第一条"))
	svc.add(sseEvent(9, "thinking", "第二条"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, map[string]string{"Last-Event-ID": "7"})
	defer conn.close(t)

	conn.waitBody(t, "id: 5")
	conn.waitBody(t, "id: 9")
}

// ---- 其余流阶段行为 ----

// 心跳是注释行,浏览器会忽略它,但能保活代理连接。
func TestSSE_HeartbeatIsComment(t *testing.T) {
	cfg := sseCfg()
	cfg.Heartbeat = 20 * time.Millisecond
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, &fakeStarter{}, sse.NewHub(), cfg, nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, ": keepalive")

	for _, f := range parseSSE(conn.rec.body()) {
		if f.Comment != "" && !strings.HasPrefix(f.Comment, ":") {
			t.Errorf("心跳不是注释行: %q", f.Comment)
		}
		if f.Comment == "" && f.Data == "" {
			t.Errorf("收到一条既没有 data 也不是注释的帧: %+v", f)
		}
	}
}

// 客户端断开后订阅必须摘干净,否则连接数上限会误判、内存也还占着。
// 任务不受影响(handler 只是返回,没有任何取消动作)。
func TestSSE_DisconnectReleasesSubscription(t *testing.T) {
	hub := sse.NewHub()
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	waitHub(t, hub, 1)

	conn.close(t)

	waitHub(t, hub, 0)
	svc.mu.Lock()
	status := svc.status
	svc.mu.Unlock()
	if status != "" {
		t.Errorf("客户端断开不该改任务状态, 实际 %q", status)
	}
}

// 关停信号 → 发一帧 shutdown,然后正常收尾。
func TestSSE_ShutdownFrameOnClose(t *testing.T) {
	hub := sse.NewHub()
	shutdown := make(chan struct{})
	r := sseRouter(&fakeSSEStream{ownerUserID: sseOwner}, &fakeStarter{}, hub, sseCfg(), shutdown)

	conn := connect(t, r, nil)
	waitHub(t, hub, 1)

	close(shutdown)

	conn.waitBody(t, "event: shutdown")
	// 关停帧不带 id 行:它不是一条事件,不该推进客户端的续传游标。
	for _, f := range parseSSE(conn.rec.body()) {
		if f.Event == "shutdown" && f.ID != "" {
			t.Errorf("关停帧不该带 id 行: %+v", f)
		}
	}

	conn.waitDone(t)
	waitHub(t, hub, 0)
}

// 读事件失败(库挂了)不能让整条流变成一个坏帧。
//
// 流阶段的错误不能走统一外壳:响应头已经写出去了。
// 这里锁住的是「连接正常结束,不往流里混 JSON」。
func TestSSE_ReadFailureEndsStreamCleanly(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner, listErr: errFake}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitDone(t)

	body := conn.rec.body()
	if strings.Contains(body, `"code"`) || strings.Contains(body, `"message"`) {
		t.Errorf("流里混进了 JSON 外壳: %s", body)
	}
	if strings.Contains(body, "event: end") {
		t.Errorf("读库失败不该写 end 帧(客户端会以为任务结束了): %s", body)
	}
	if hub.Count() != 0 {
		t.Errorf("连接结束了但订阅还留着: %d", hub.Count())
	}
}

// 读任务状态失败同理:干净结束,不写 end。
func TestSSE_GetTaskFailureEndsStreamCleanly(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner, getErr: errFake}
	hub := sse.NewHub()
	r := sseRouter(svc, &fakeStarter{}, hub, sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitDone(t)
	body := conn.rec.body()
	if strings.Contains(body, `"code"`) || strings.Contains(body, "event: end") {
		t.Errorf("读状态失败后流里不该有 JSON 外壳或 end 帧: %s", body)
	}
	if hub.Count() != 0 {
		t.Errorf("连接结束了但订阅还留着: %d", hub.Count())
	}
}

// 帧里的 payload 带换行时,帧结构不能被破坏。
//
// 这是 JSON 编码的唯一保证:换行被转义成 "\n" 两个字符,data 永远只有一行。
func TestSSE_PayloadWithNewlinesKeepsFrameIntact(t *testing.T) {
	svc := &fakeSSEStream{ownerUserID: sseOwner}
	svc.add(sseEvent(3, "thinking", "第一行\n第二行\n第三行"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), sseCfg(), nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 3")

	var thinking *sseFrame
	frames := parseSSE(conn.rec.body())
	for i := range frames {
		if frames[i].Event == "thinking" {
			thinking = &frames[i]
		}
	}
	if thinking == nil {
		t.Fatalf("没找到 thinking 帧:\n%s", conn.rec.body())
	}
	if strings.Contains(thinking.Data, "\n") {
		t.Errorf("data 里出现了裸换行,帧结构会被破坏: %q", thinking.Data)
	}
	var payload struct {
		Payload string `json:"payload"`
	}
	if err := json.Unmarshal([]byte(thinking.Data), &payload); err != nil {
		t.Fatalf("data 不是合法 JSON: %v (%s)", err, thinking.Data)
	}
	if payload.Payload != "第一行\n第二行\n第三行" {
		t.Errorf("payload 内容不对: %q", payload.Payload)
	}
}

// **一条事件编码失败不许卡住整条流。**
//
// 编码失败(事件类型里带换行)时,那条事件被丢掉,但**游标照样往前推**。
// 不推的话:每轮 drain 都重新读到它、重新失败,后面所有事件再也发不出去 ——
// 一条坏事件把整条流毒死了。
//
// ★ 为什么要把 ReplayLimit 设成 1:坏事件必须**正好卡在批次末尾**才看得出差别。
// 同一批里坏事件后面还跟着好事件的话,后面那条照样会把游标推过去。
func TestSSE_BadEventDoesNotStallTheStream(t *testing.T) {
	cfg := sseCfg()
	cfg.ReplayLimit = 1 // 一批一条,坏事件正好卡在批次末尾

	svc := &fakeSSEStream{ownerUserID: sseOwner}
	// 类型里带换行 → sse.Encode 报错(它拒绝会破坏帧结构的字段)。
	svc.add(sseEvent(1, "bad\ntype", "这一条编码不过"))
	svc.add(sseEvent(2, "thinking", "这一条是好的"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), cfg, nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 2")
	if strings.Contains(conn.rec.body(), "bad") {
		t.Errorf("编码失败的那条不该被发出去(坏帧会把浏览器的解析器带歪):\n%s", conn.rec.body())
	}
}

// **仓库层的增量读坏了 → 不能变成查库死循环。**
//
// 守卫在 drain 里:一轮读完,游标没推进就停。让仓库无视 afterID、永远返回同一条 ——
// 没有守卫的话 drain 会原地打转,一次请求就能把库打满。断言用「查询次数」。
func TestSSE_BrokenRepoDoesNotSpinForever(t *testing.T) {
	cfg := sseCfg()
	cfg.ReplayLimit = 1 // 批次大小设成 1,「读满」的条件最容易成立
	cfg.PollInterval = time.Second

	svc := &fakeSSEStream{ownerUserID: sseOwner, brokenRepo: true}
	svc.add(sseEvent(3, "thinking", "仓库坏了,永远返回这一条"))
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), cfg, nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 3")
	time.Sleep(200 * time.Millisecond)

	if got := svc.listCount(); got > 10 {
		t.Errorf("查询次数 = %d,期望是个常数 —— 仓库坏了之后 drain 在原地打转", got)
	}
}

// **单轮推送有上限,但超出的事件不会丢。**
//
// 上限按住的是**单轮的突发量**;超出部分游标推过去了,剩下的下一轮(兜底轮询)继续发。
// 这条用例同时锁住这两件事:该停的时候要停,该补的时候要补。
func TestSSE_DrainCapsEventsPerRoundWithoutLosingThem(t *testing.T) {
	cfg := sseCfg()
	cfg.MaxReplayPerDrain = 2
	cfg.ReplayLimit = 200
	// 轮询周期拉长,好把「第一轮」和「第二轮」分开看。
	cfg.PollInterval = 500 * time.Millisecond

	svc := &fakeSSEStream{ownerUserID: sseOwner}
	for i := 1; i <= 5; i++ {
		svc.add(sseEvent(int64(i), "thinking", "第几条"))
	}
	r := sseRouter(svc, &fakeStarter{}, sse.NewHub(), cfg, nil)

	conn := connect(t, r, nil)
	defer conn.close(t)

	conn.waitBody(t, "id: 2")
	// 第一轮只该发两条。
	if body := conn.rec.body(); strings.Contains(body, "id: 3\n") {
		t.Errorf("第一轮就发了超过上限的事件:\n%s", body)
	}
	// 剩下的不能丢:下一轮补上。
	conn.waitBody(t, "id: 3")
	conn.waitBody(t, "id: 5")
}
