package handler

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Jepson-Wang/mini_agent_backend/internal/config"
	"github.com/Jepson-Wang/mini_agent_backend/internal/handler/dto"
	"github.com/Jepson-Wang/mini_agent_backend/internal/middleware"
	"github.com/Jepson-Wang/mini_agent_backend/internal/model"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/response"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/sse"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/trace"
)

// SSEStreamService 是 SSE handler 读事件、读任务状态需要的能力。
// 生产实现是 *service.TaskEventService。
//
// 定在 handler 包(使用方)而不是 service 包:handler 的测试塞个假的就能跑,
// 不连库不签 JWT。同 handler.TaskService、handler.AuthService 的做法。
//
// 只列真要用的方法 —— 这是最小暴露面:以后谁往 *service.TaskEventService 上
// 加一个方法,HTTP 层够不着它,除非有人显式在这儿再敲一行。
type SSEStreamService interface {
	// MustOwnSession 校验会话归属。不是这个用户的,返回 model.ErrSessionNotFound。
	//
	// **归属校验只在这里做**,handler 拿到什么传什么,不自己比对 ——
	// handler 里出现 if sess.UserID != userID 就是层错了。
	MustOwnSession(ctx context.Context, userID int64, sessionID string) error

	// ListTaskEvents 读该任务的增量事件(id > afterID),按 id 升序。
	//
	// **它不认用户身份**,taskUID 必须来自 StartTask 刚返回的任务
	// (那一步已经校验过归属)。
	ListTaskEvents(ctx context.Context, taskUID string, afterID int64, limit int) ([]model.TaskEvent, error)

	// GetTask 读任务当前状态,pump 靠它判断"到终态了没有"。同样不认用户身份。
	GetTask(ctx context.Context, taskUID string) (*model.Task, error)
}

// TaskStarter 是"建任务并派发"的能力。生产实现是 *service.SessionService。
//
// 单独一个接口而不是并进 SSEStreamService:前者是写(建任务、花配额、起 LLM 循环),
// 后者是读。拆开后测试能分别替换 —— 比如"连接数满了 StartTask 不能被调用"
// 这条不变量,只要给 TaskStarter 塞一个会记录调用的假实现就能验。
type TaskStarter interface {
	// StartTask 建任务并派发;幂等键相同的重放返回原任务(不再派发)。
	// 归属校验、配额、键冲突(ErrIdempotencyKeyReused)都在 service 里。
	StartTask(ctx context.Context, userID int64, sessionID string,
		input *string, idemKey string) (*model.Task, error)
}

// SSEHandler 处理 POST /api/v1/sessions/:id/tasks:建任务,并把**这个任务**的
// 执行过程以 SSE(Server-Sent Events)的形式直接作为响应推回去。
//
// 订阅粒度是**任务**:Hub 仍然按会话唤醒(sse.Hub / sse.Bus 不变),
// 但这条连接读库时只读自己任务的事件 —— 它只是一个"按任务过滤"的订阅者。
// 任务到终态后服务端写 end 帧并关闭流;客户端断开时任务继续在后台跑。
type SSEHandler struct {
	svc     SSEStreamService
	starter TaskStarter

	// hub 是本副本的订阅表。它只管本机的连接 ——
	// 跨副本的唤醒走 sse.Bus(Redis Pub/Sub),而 bus 收到信号之后
	// 通知的仍然是本地的 hub。
	hub *sse.Hub

	cfg config.SSE

	// shutdown 是关停信号。收到之后这条连接发一帧 shutdown 然后正常收尾。
	//
	// nil 是安全的默认值:select 一个 nil channel 会永久阻塞,那一路等于没有。
	shutdown <-chan struct{}
}

// NewSSEHandler 组装 SSE handler。
//
// cfg 里的非法值(<= 0)在这里就换回默认值(config.SSE.WithDefaults),
// 免得"忘了填"和"填错了"变成同一个故障 —— 后者更难查。
func NewSSEHandler(svc SSEStreamService, starter TaskStarter, hub *sse.Hub,
	cfg config.SSE, shutdown <-chan struct{}) *SSEHandler {

	return &SSEHandler{
		svc:      svc,
		starter:  starter,
		hub:      hub,
		cfg:      cfg.WithDefaults(),
		shutdown: shutdown,
	}
}

// sseEventData 是帧里 data 行的形状。
//
// 字段名定下来就别改:前端按这些名字解析,改名字等于改协议。
//
// payload 是**原始的事件内容**:thinking 是整段文本,tool_call / tool_result 是 JSON。
// 服务端不做二次加工 —— 消费方按 type 自己解,两套解析逻辑迟早会漂。
// 长度截断在 service 层做(那是 payload 进入库的**唯一入口**),handler 不再改一遍。
type sseEventData struct {
	TaskUID   string `json:"task_uid"`
	SessionID string `json:"session_id"`
	Seq       int64  `json:"seq"`
	Type      string `json:"type"`
	Payload   string `json:"payload"`
	CreatedAt string `json:"created_at"`
}

// shutdownData 是关停帧的 data。
type shutdownData struct {
	// Reason 是个固定字符串,不是错误原文 —— 这一帧会进浏览器的日志,
	// 而关停原因里可能带着内部地址。
	Reason string `json:"reason"`
}

// idemKeyHeader 是幂等键的请求头名。也是校验失败时 fields 里的键。
const idemKeyHeader = "Idempotency-Key"

// maxIdemKeyLen 对齐 tasks.idempotency_key 的 varchar(64)。
const maxIdemKeyLen = 64

// parseIdemKey 取出并校验 Idempotency-Key 头:1–64 个可见 ASCII(0x21–0x7E)。
//
// 不允许空格和控制字符:键会进库、进日志,空白在两端的修剪行为不一致,
// 同一个键被客户端和代理各"修"一遍就对不上了(同 config.checkWireSecret 的理由)。
// 缺失和非法都回 40000,fields 里用头名当键,前端能直接定位到哪个头不对。
func parseIdemKey(c *gin.Context) (string, bool) {
	key := c.GetHeader(idemKeyHeader)
	msg := ""
	switch {
	case key == "":
		msg = "必填"
	case len(key) > maxIdemKeyLen:
		msg = "长度不能超过 64"
	default:
		for i := 0; i < len(key); i++ {
			if key[i] < 0x21 || key[i] > 0x7E {
				msg = "只能包含可见 ASCII 字符(不含空格)"
				break
			}
		}
	}
	if msg != "" {
		response.FailWithData(c, response.CodeInvalidParam, "参数校验失败",
			gin.H{"fields": gin.H{idemKeyHeader: msg}})
		return "", false
	}
	return key, true
}

// CreateTask 处理 POST /api/v1/sessions/:id/tasks。
//
// 请求:Idempotency-Key 头必填;Last-Event-ID 头可选;body 是 dto.CreateTaskReq。
// 成功是 200 text/event-stream,帧依次是:
//
//  1. event: task  —— 没有 id 行,data 是任务(dto.TaskResp)
//  2. 事件帧       —— id 行 = task_events.id,data 是 sseEventData
//  3. event: end   —— 没有 id 行,data 是终态任务(dto.TaskResp),随后服务端关流
//
// task / end 帧不带 id 行:它们不是事件,不该推进客户端的续传游标。
//
// ## 断线重连
//
// 带**同一个** Idempotency-Key(和同样的 body)重新 POST,service 认出是重放,
// 返回原任务而不是再建一个;带上 Last-Event-ID 就从断点续。
// 客户端中途断开时任务不受影响,继续在后台跑。
//
// ## 两个阶段,边界很硬
//
// **握手阶段**(还没写任何 SSE 响应头):失败走统一 JSON 外壳
// (response.Fail / response.FailFromError),客户端能解析出状态码和业务码。
//
// **流阶段**(响应头已经写出去了):**绝对不能再调 response.Fail / response.OK**。
// 状态码已经发出去了,改不了;再往流里写 JSON 就是往 SSE 流里混垃圾,
// 浏览器会把它解析成一个莫名其妙的事件。
//
// 所以顺序是硬的:**先把所有可能失败的检查做完,再写 SSE 响应头。**
//
// ## 握手顺序(每一步的位置都有理由)
//
// ready → 会话 ID 格式 → 幂等键格式 → body 校验 → 归属校验 → 连接数上限
// → StartTask → 续传游标 → 订阅 → 写响应头。
//
// 归属校验在连接数上限**之前**:别人的会话该是 404,不该因为"现在满了"
// 回 503 —— 那等于告诉别人这个 session_id 真实存在。
//
// 连接数上限在 StartTask **之前**:★ StartTask 会建任务、花配额、起一整轮 LLM 循环,
// 被拒的请求如果先建了任务,就留下一个没人看的孤儿任务。
//
// ## 可能的结果
//
//	40000  session_id 不是 26 位 ULID / Idempotency-Key 缺失或非法 / body 校验失败
//	40100  没带令牌 / 令牌无效(middleware.Auth 拦下,到不了这里)
//	40400  会话不存在,**或者不是你的** —— 两种必须长得一模一样,
//	       分开的话这个接口就成了 session_id 探测器
//	40901  幂等键已用于另一个请求(会话或输入不同)
//	42900  任务配额超限
//	50302  实时连接数已达上限(每会话 / 单用户 / 全进程)
//	50000  依赖没注入,或者别的一切
func (h *SSEHandler) CreateTask(c *gin.Context) {
	// ==================== 握手阶段 ====================
	// 这里的任何失败都走统一 JSON 外壳:响应头还没写出去,
	// 状态码和业务码都还能改。
	if !h.ready(c) {
		return
	}

	sessionID, ok := ulidParam(c, "id", "会话")
	if !ok {
		return
	}

	idemKey, ok := parseIdemKey(c)
	if !ok {
		return
	}

	var req dto.CreateTaskReq
	if !bindJSON(c, &req) {
		return
	}

	// 归属校验在 service 层(handler 里出现 if sess.UserID != userID 就是层错了)。
	//
	// 放在连接数上限**之前**:归属没过就该是 404,不该因为「这个会话现在满了」
	// 回一个 503 —— 那等于告诉别人这个 session_id 真实存在。
	// (StartTask 里还会再验一次归属,那是它自己的前置条件,这里的是 503 的前置条件。)
	userID := middleware.MustUserID(c)
	if err := h.svc.MustOwnSession(c.Request.Context(), userID, sessionID); err != nil {
		response.FailFromError(c, err)
		return
	}

	// 连接数上限。三级:每会话、单用户、全进程。
	//
	// ★ 必须在 StartTask 之前:被拒的请求不能留下孤儿任务。
	//
	// 这是**软限制**:先查后订中间有缝,两个并发请求可能都通过,
	// 于是超限一个。超限一个的后果只是多占一个 goroutine 和一点内存,
	// 不是安全洞 —— 真正要防的是"一个脚本开一万个连接"。
	// 详见 sse.Hub.CountSession 的注释。
	//
	// 单用户这一级是**必须有**的:只有「每会话」和「全局」两个闸的话,
	// 一个账号拥有 N 个会话就能开 N × MaxConnPerSession 条连接,
	// 把全局预算吃光,于是别的用户全部连不上 —— 那等于一个账号替所有人做决定。
	if h.hub.CountSession(sessionID) >= h.cfg.MaxConnPerSession ||
		h.hub.CountUser(userID) >= h.cfg.MaxConnPerUser ||
		h.hub.Count() >= h.cfg.MaxConnTotal {
		response.FailFromError(c, model.ErrSSEOverloaded)
		return
	}

	// 建任务并派发(重放则只返回原任务)。
	task, err := h.starter.StartTask(c.Request.Context(), userID, sessionID,
		req.NormalizedInput(), idemKey)
	if err != nil {
		response.FailFromError(c, err)
		return
	}

	// 续传游标。解析和校正都在写响应头之前做完:
	// 校正要查一次库,而查库可能失败 —— 失败了还能回一个正经的 JSON 错误,
	// 等响应头写出去了就只剩"流断在半路"了。
	lastID, err := h.resolveLastID(c.Request.Context(), task.TaskUID,
		parseLastEventID(c.GetHeader("Last-Event-ID")))
	if err != nil {
		response.FailFromError(c, err)
		return
	}

	// ==================== 流阶段 ====================
	// 从这里开始响应头就写出去了。**不能再调 response.Fail / response.OK**。

	// ★ 先订阅,再读库(下面的第一次 pump)。
	// 反过来的话,"读完库"到"订阅上"之间写入的事件,它的唤醒信号没人接,
	// 只能等兜底轮询(没配 Redis 时那是一个周期,配了也白白多等)。
	// 先订阅则两种情况都被覆盖:订阅之前的事件靠读库补,订阅之后的靠信号。
	//
	// defer 摘掉:客户端断开时必须摘干净,
	// 否则订阅者会一直留在表里 —— 连接数上限会误判,内存也还占着。
	//
	// userID 一起登记:单用户那个闸要靠它计数。
	sub := h.hub.Subscribe(sessionID, userID)
	defer h.hub.Unsubscribe(sub)

	h.writeHeaders(c)

	// 第一帧:任务本身。客户端靠它拿到 task_uid(取消、查详情都要)。
	if err := h.writeFrame(c, "task", dto.NewTaskResp(task)); err != nil {
		h.abort(c, err)
		return
	}

	// 连接刚建立时先 pump 一次:
	//   - 客户端带着 lastID 来 → 补上它错过的那一段;
	//   - 客户端是新来的   → 补上「它连上之前就发生的事」(重放的任务可能早已跑完)。
	//
	// 重放一个已经到终态的任务时,这一次 pump 就会把剩下的事件补完、写 end 并返回。
	done, err := h.pump(c, task.TaskUID, &lastID)
	if err != nil {
		h.abort(c, err)
		return
	}
	if done {
		return
	}

	h.loop(c, task.TaskUID, sub, &lastID)
}

// loop 是流的主循环。
//
// 醒来有四种原因,四种都得有:
//
//	sub.C       本副本有人写了新事件(或者 bus 收到跨副本的信号)
//	poll.C      兜底轮询 —— 信号可能丢(Redis 抖动、副本重启),
//	            没配 Redis 时这是**唯一**的推送来源
//	hb.C        心跳,保活
//	ctx.Done()  客户端断开
//
// 被唤醒(信号 / 轮询)时调 pump;pump 报告任务已到终态并写完 end 帧就返回,
// 流随之关闭。
//
// **不用 gin 的 c.Stream**:它依赖 w.CloseNotify(),而
// httptest.ResponseRecorder 根本不实现 http.CloseNotifier,
// 那个类型断言会 panic —— 测试里根本没法用。HTTP/1.1 下 CloseNotify
// 返回的还是懒创建的 channel,对 GET 请求不可靠。
//
// 改用 c.Request.Context().Done():Go 文档明确写了,对入站的 server 请求,
// 「客户端连接关闭时 context 被取消」。HTTP/1.1 和 HTTP/2 都可靠,
// 而且测试里可以自己 cancel。
func (h *SSEHandler) loop(c *gin.Context, taskUID string, sub *sse.Subscriber, lastID *int64) {
	ctx := c.Request.Context()

	poll := time.NewTicker(h.cfg.PollInterval)
	defer poll.Stop()
	hb := time.NewTicker(h.cfg.Heartbeat)
	defer hb.Stop()

	for {
		select {
		case <-ctx.Done():
			// 客户端断开。连接就此结束,defer 会把订阅摘掉。任务继续在后台跑。
			return
		case <-h.shutdown:
			// 服务端主动关停。发一帧 shutdown,让客户端能分清
			// 「服务端要退了」和「连接莫名其妙断了」。
			h.writeShutdown(c)
			return
		case <-sub.C:
			// 有人写了新事件。往下走去读库。
		case <-poll.C:
			// 兜底轮询。往下走去读库。
		case <-hb.C:
			// 心跳。写完继续等,不查库。
			if err := h.writeHeartbeat(c); err != nil {
				h.abort(c, err)
				return
			}
			continue
		}

		// 被唤醒:去读任务状态和库里的增量。
		//
		// **信号只说"有更新了",不带事件本身** —— 事件在库里,
		// 收到信号之后是"去读 id > lastID 的那些",不是"拿这条事件"。
		// 所以信号丢了不丢数据,只丢实时性。
		//
		// 单轮上限(drain 的 max):一次唤醒就把整段历史写出去也是放大。
		// 超出的部分下一轮继续(游标已经推过去了,不会丢)。
		done, err := h.pump(c, taskUID, lastID)
		if err != nil {
			h.abort(c, err)
			return
		}
		if done {
			return
		}

		// 刚查过库,把兜底轮询的计时重置。
		//
		// 为什么:兜底轮询是**每连接**一次查询,连接一多就是
		// 「连接数 × 频率」的常驻开销(1000 条连接 ≈ 1000 QPS)。
		// 而收到唤醒信号时我们**已经**查过库了 —— 这一轮不需要
		// 立刻再补一次查询,等下一个完整周期就行。
		//
		// 效果:有 Redis 时信号和事件几乎同步到达,轮询查询几乎归零,
		// 兜底只在信号真的丢了(Redis 抖动、副本重启)时才起作用;
		// 没配 Redis 时没有信号,ticker 照常走,行为不变。
		poll.Reset(h.cfg.PollInterval)
	}
}

// pump 做一轮"读状态 → 推事件 → 必要时收尾"。返回 done=true 表示流已经写完 end 帧,
// 调用方该返回(关闭连接)。
//
// ★ 顺序是**先 GetTask 读状态,再 drain 事件**,而不是反过来。
//
// 依据是 TaskEventHandler.OnEvent 的写入顺序:**先把事件落库,再改任务状态**。
// 所以"我已经看到终态"意味着"终态之前的每一条事件都已经在库里了"——
// 先读到终态、再读事件,能保证终态前写入的事件全部推出去,end 帧一定排在它们后面。
// 反过来(先 drain、再读状态)有个窗口:drain 读完之后、读状态之前,
// 最后几条事件和终态一起落了地,于是读到终态时那几条事件还没推 ——
// 客户端会在缺了结尾事件(比如 finished)的情况下收到 end。
//
// ★ 为什么非得靠查状态结束流,而不是等 finished/error 事件:
// 取消、OnStreamError(流重试用尽)、回收器、派发失败这几种终态**不会写事件**,
// 只写任务状态。只盯事件的话,这些任务的流永远不会结束。
//
// end 帧的数据用刚才 GetTask 读到的那份:终态不再变,不需要再读一次。
//
// 只有 drain 报告"追平了"才能写 end:单轮上限(max)截断时库里还有没推完的事件,
// 此时即使已经是终态也不能收尾,留给下一轮(轮询会唤醒)继续推。
func (h *SSEHandler) pump(c *gin.Context, taskUID string, lastID *int64) (done bool, err error) {
	task, err := h.svc.GetTask(c.Request.Context(), taskUID)
	if err != nil {
		return false, fmt.Errorf("读取任务 %s 的状态: %w", taskUID, err)
	}
	terminal := model.IsTerminal(task.Status)

	caughtUp, err := h.drain(c, taskUID, lastID, h.cfg.MaxReplayPerDrain)
	if err != nil {
		return false, err
	}
	if !terminal || !caughtUp {
		return false, nil
	}

	if err := h.writeFrame(c, "end", dto.NewTaskResp(task)); err != nil {
		return false, err
	}
	return true, nil
}

// drain 把库里该任务 id > *lastID 的事件写成帧发出去,并推进游标。
//
// **一批没读满就接着读**:读满 limit 条说明后面可能还有,
// 而 SSE 的语义是「从 lastID 之后的一条都不能漏」。
//
// ## 返回值 caughtUp
//
// true 表示"这一轮读到头了,库里已经没有更多事件"。pump 靠它决定能不能写 end 帧:
// 单轮上限截断时返回 false —— 后面还有没推的事件,不能收尾。
//
// ## max 是「这一轮最多下发多少条」
//
// max <= 0 表示不限。超过上限就**停下**,但**不丢**:
// 游标已经推进到最后一个发出去的事件,剩下的下一轮(兜底轮询或唤醒信号)继续发。
//
// 为什么要有它:一轮推送可能读好几批(读到读不满为止),而一个攒了几万条事件的
// 任务,一次重连补发历史就会把整段历史一口气写出去 ——
// 那是一次性的放大(一次查库 + 一次巨量写),单次查询的上限(ReplayLimit)拦不住。
//
// 上限按住的是**单轮的突发量**,不是总量:总量仍然是「这个任务自己的历史」,
// 会被完整送达,只是分摊到几轮里。
func (h *SSEHandler) drain(c *gin.Context, taskUID string, lastID *int64, max int) (caughtUp bool, err error) {
	sent := 0
	for {
		// 上一轮已经发满了:剩下的等下一轮。
		//
		// 游标已经推进到最后一个发出去的事件,所以下一轮接着发就行,
		// 不会重发,也不会丢。
		if max > 0 && sent >= max {
			return false, nil
		}

		before := *lastID
		evs, err := h.svc.ListTaskEvents(c.Request.Context(), taskUID, *lastID, h.cfg.ReplayLimit)
		if err != nil {
			return false, fmt.Errorf("读取任务 %s 的事件: %w", taskUID, err)
		}
		if len(evs) == 0 {
			return true, nil
		}

		// 这一批最多发多少条。
		//
		// ★ 上限必须在**批内**也管住,不能只在批与批之间查:
		// 一次查询就能拿回 ReplayLimit 条(默认 200),如果只查批间,
		// 单批就把上限冲过去了 —— 上限形同虚设。
		n := len(evs)
		truncated := false
		if max > 0 && sent+n > max {
			n = max - sent
			truncated = true
		}

		for i := 0; i < n; i++ {
			if err := h.writeEvent(c, &evs[i], lastID); err != nil {
				return false, err
			}
			sent++
		}

		// 刷一次。net/http 的响应是带缓冲的,不刷的话事件会攒在缓冲区里,
		// 等写满或者连接结束才吐出去 —— 那就不叫流式了。
		//
		// 写失败(客户端断了)在上面 writeEvent 里就报出来了,
		// gin 的 Flush() 本身不返回错误。
		c.Writer.Flush()

		if *lastID <= before {
			// 游标没前进。仓库层的增量读坏了(或者返回了 id <= afterID 的行)。
			// 停在这儿:继续转会变成一个查库的死循环。
			//
			// 按"追平了"返回:这是仓库层的 bug,不是还有事件没推。
			// 返回 false 的话,终态任务的流会永远等一个推不动的游标,
			// 每个轮询周期重复打一次这条 Warn;让它收尾,客户端还能靠任务详情拿结果。
			slog.Warn("SSE 增量读没有推进游标,停止本轮推送",
				"trace_id", trace.FromGin(c),
				"task_uid", taskUID,
				"last_id", before)
			return true, nil
		}
		if truncated {
			// 撞上这一轮的上限了。剩下的下一轮继续 ——
			// 游标已经推进了,所以不会重发,也不会丢。
			return false, nil
		}
		if len(evs) < h.cfg.ReplayLimit {
			// 没读满,后面没有了。
			return true, nil
		}
	}
}

// writeEvent 把一条事件写成帧写出去,并把游标推到这条事件之后。
//
// 编码失败(理论上只有事件类型里带换行才会)不算致命:丢这一条,
// 游标照样往前推 —— 反复重试同一条坏事件只会把连接拖死,而
// 「丢一条」比「发一条坏帧」好:坏帧会把浏览器的解析器带歪,后面所有帧都可能跟着错。
//
// 写失败(客户端断了)才终止这条流。
func (h *SSEHandler) writeEvent(c *gin.Context, ev *model.TaskEvent, lastID *int64) error {
	frame, err := sse.Encode(sse.Frame{
		// 库的全局自增 id 直接当 SSE 的 id 行:客户端记住它,
		// 重连时作为 Last-Event-ID 带回来,就是精确的续传游标。
		ID:    ev.ID,
		Event: ev.Type,
		Data: sseEventData{
			TaskUID:   ev.TaskUID,
			SessionID: ev.SessionID,
			Seq:       ev.Seq,
			Type:      ev.Type,
			Payload:   ev.Payload,
			CreatedAt: ev.CreatedAt.UTC().Format(time.RFC3339Nano),
		},
	})
	if err != nil {
		slog.Warn("编码 SSE 帧失败,跳过这条事件",
			"trace_id", trace.FromGin(c),
			"event_id", ev.ID,
			"error", err)
		*lastID = ev.ID
		return nil
	}
	if _, err := c.Writer.Write(frame); err != nil {
		return err
	}
	*lastID = ev.ID
	return nil
}

// writeHeaders 写出 SSE 的响应头。
//
// **X-Accel-Buffering: no 必须有**:nginx 默认会缓冲上游响应,
// 事件会被攒着一起发,实时性就没了。
//
// Connection: keep-alive 是 HTTP/1.1 的默认行为,写出来是为了让
// 中间的代理明白这是一条长连接,而不是一个一次性响应。
func (h *SSEHandler) writeHeaders(c *gin.Context) {
	hd := c.Writer.Header()
	hd.Set("Content-Type", "text/event-stream; charset=utf-8")
	hd.Set("Cache-Control", "no-cache")
	hd.Set("Connection", "keep-alive")
	hd.Set("X-Accel-Buffering", "no")
	c.Writer.WriteHeader(http.StatusOK)

	// 立刻刷一次:响应头要先到客户端,浏览器才知道这是一条流,
	// 后面才有地方放事件。
	c.Writer.Flush()
}

// writeHeartbeat 发一条心跳注释。
//
// nginx 的 proxy_read_timeout 默认 60s,不心跳连接会被静默掐断,
// 而客户端分不清「服务端不说话」和「连接断了」。
func (h *SSEHandler) writeHeartbeat(c *gin.Context) error {
	if _, err := c.Writer.Write(sse.EncodeComment("keepalive")); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}

// writeFrame 写一帧**不带 id 行**的具名帧(task / end)并立即刷出。
//
// 不带 id 行:这两帧不是事件,不该推进客户端的续传游标 ——
// 带了的话,客户端会把 Last-Event-ID 记成一个不属于 task_events 的值。
func (h *SSEHandler) writeFrame(c *gin.Context, event string, data any) error {
	frame, err := sse.Encode(sse.Frame{Event: event, Data: data})
	if err != nil {
		return err
	}
	if _, err := c.Writer.Write(frame); err != nil {
		return err
	}
	c.Writer.Flush()
	return nil
}

// writeShutdown 发一帧「服务端要关停」。
//
// 有了这一帧,客户端能分清「服务端主动收尾」和「连接莫名其妙断了」——
// 前者可以马上重连(或者干脆去做别的),后者只能干等超时。
//
// 这一帧**不带 id 行**:它不是一条事件,不该推进客户端的续传游标。
func (h *SSEHandler) writeShutdown(c *gin.Context) {
	frame, err := sse.Encode(sse.Frame{
		Event: "shutdown",
		Data:  shutdownData{Reason: "server_shutting_down"},
	})
	if err != nil {
		return
	}
	if _, err := c.Writer.Write(frame); err != nil {
		return
	}
	c.Writer.Flush()
}

// abort 结束一条已经开始的流。
//
// 流阶段的错误**不能**再走统一外壳:响应头已经发出去了,状态码改不了,
// 再写 JSON 就是往 SSE 流里混垃圾,浏览器会解析出莫名其妙的事件。
//
// 所以这里只记一条 Warn 然后收工 —— 客户端会看到流断掉,
// 而它下一步多半是重连(带 Last-Event-ID 续传)。
func (h *SSEHandler) abort(c *gin.Context, err error) {
	slog.Warn("SSE 流中断",
		"trace_id", trace.FromGin(c),
		"session_id", c.Param("id"),
		"error", err)
}

// ready 挡住"路由注册了但依赖没注入"的接线错误 → 500。
//
// "接口不存在(404)"和"接口没接好(500)"是两回事,
// 混在一起会让排查走错方向(同 handler.notWired)。
func (h *SSEHandler) ready(c *gin.Context) bool {
	// ★ 用 isNilDep 而不是 `h.svc == nil`。
	//
	// 后者对「接口里装着一个 nil 指针」判不出来:Deps.SSEStream 是接口字段,
	// 接线方写 `SSEStream: (*service.TaskEventService)(nil)` 时,
	// 接口本身不是 nil,`== nil` 判假,后面一调方法就在 nil 指针上炸。
	// 被 Recovery 兜成 500 的话,看起来像服务故障,实际是接线 bug ——
	// 排查方向一开始就走偏(同 middleware.Auth 对空声明的处理)。
	// TaskStarter 同理。
	if h == nil || isNilDep(h.svc) || isNilDep(h.starter) {
		notWired(c, "SSE 接口")
		return false
	}
	if h.hub == nil {
		// hub 没接上 → 连接数上限永远算成 0(等于没有上限),
		// 而无限 SSE 连接正是这个接口最该防的那件事。
		notWired(c, "SSE 接口")
		return false
	}
	return true
}

// parseLastEventID 解析请求头里的 Last-Event-ID。
//
// 浏览器的 EventSource 和手写的 fetch 客户端都会带这个头,
// 它是客户端记住的「最后收到的事件 id」。
//
// **解析失败或者为负一律当 0**(从头开始)。它只是个续传游标,
// 不是安全相关的输入 —— 为一个格式不对的游标拒绝整个请求没有意义。
func parseLastEventID(v string) int64 {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// resolveLastID 校正客户端带来的 lastID。
//
// ## 要解决的坑
//
// 库的 ID 是**全局**自增的,而 lastID 是客户端按**任务**记住的。
// 客户端如果带着「别的任务的 lastID」来连(比如前后端各存了一份游标,
// 或者它复用了上一个任务的游标),这个 lastID 可能比本任务的**所有**事件都大 ——
// 于是本任务的事件会被**整个跳过**,用户看到的是一段空白的流。
//
// ## 判据:游标必须落在本任务的一条事件上
//
// 客户端记的 lastID 永远是「它收到过的某一帧的 id」,而那一帧属于本任务。
// 所以**本任务里一定存在一条 id == lastID 的事件**。
// 反过来,如果本任务里找不到这个 id,那这个游标就是别的任务带来的,
// 本任务的事件会被整个跳过 —— 只能归零,从头发。
//
// 怎么在现有 API 上问这个问题:ListTaskEvents 读的是「id > afterID」,
// 所以查 afterID = lastID-1、limit = 1,拿回来的是「本任务里第一条
// id >= lastID 的事件」。
//
//   - 拿不到 → 游标指在本任务**末尾之后** → 别的任务带来的 → 归零。
//   - 拿到的 id > lastID → 游标指在本任务事件之间的**空隙**里 → 也是别的任务带来的 → 归零。
//   - 拿到的 id == lastID → 游标落在本任务的一条事件上 → 保留。
//
// ## 为什么不是「拿最早那条事件的 id 来比」
//
// 拿本任务最早那条事件(minID)比,只能发现「游标比本任务还早」,
// 而那种情况**本来就不会漏发**:读「id > 游标」拿到的仍然是全部。
// 真正会漏发的是「游标比本任务还晚」,minID 根本看不出来 ——
// 本任务的事件是 5、6、7,游标是 100(minID=5 < 100),比出来"没问题",
// 但读「id > 100」一条都拿不到。
//
// ## 为什么不做得更精确
//
// 要完全精确就得问「这个任务里有没有 id <= lastID 的事件」,
// 那要在 repository 里加方法。上面这个判据用现有的 ListTaskEvents 就够了,
// 而且已经能堵住「漏发」这个真实后果。
//
// 剩下的边角情况(游标恰好等于本任务某条事件的 id,但那个 id 是巧合撞上的)
// 后果是「少发一条历史事件」,不是安全洞 —— **多发比漏发安全**。
//
// ★ **前端不能按 id 去重。**
//
// id 是库的全局自增序号,和「哪一条逻辑事件」不是一回事:
// 任务流断线重发时(agentclient 的 retry),Agent 会从 seq=1 重新数,
// 于是**同一条逻辑事件会以不同的 id 再写一行、再推一帧**
// (model.TaskEvent 的注释也承认 (task_uid, seq) 会重复)。
//
// 所以前端的去重键必须是 **(task_uid, seq)**,不是 id。
// 帧里的 data 同时带了 task_uid 和 seq,就是为了让前端能这么去重。
func (h *SSEHandler) resolveLastID(ctx context.Context, taskUID string, lastID int64) (int64, error) {
	if lastID <= 0 {
		return 0, nil
	}
	// 本任务里第一条 id >= lastID 的事件。
	atOrAfter, err := h.svc.ListTaskEvents(ctx, taskUID, lastID-1, 1)
	if err != nil {
		return 0, fmt.Errorf("校正任务 %s 的续传游标: %w", taskUID, err)
	}
	if len(atOrAfter) == 0 {
		// 这个任务还没有 id >= lastID 的事件 → 游标指在末尾之后。
		// 任务一条事件都没有时也走这里,结果一样:归零。
		return 0, nil
	}
	if atOrAfter[0].ID > lastID {
		// 游标指在本任务事件之间的空隙里 → 它多半来自别的任务 → 归零,从头发。
		return 0, nil
	}
	// 游标落在本任务的一条事件上 → 合法,保留。
	return lastID, nil
}
