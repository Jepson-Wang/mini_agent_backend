// Package handler 是 HTTP 入口层:解析请求、调 service、按统一外壳返回。
// 这一层不碰数据库,也不写业务规则。
package handler

import (
	"log/slog"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/Jepson-Wang/mini_agent_backend/internal/config"
	"github.com/Jepson-Wang/mini_agent_backend/internal/middleware"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/response"
	"github.com/Jepson-Wang/mini_agent_backend/internal/pkg/sse"
)

// Deps 是路由需要的全部外部依赖,由 main 组装好传进来。
// 这样 NewRouter 不用自己 new 任何东西,测试里换成假的就行。
type Deps struct {
	// DB 给健康检查探活用。传 nil 则 /health 不探数据库。
	DB *gorm.DB

	// Agent 给健康检查探 Agent 用。传 nil 则 /health 里 agent 字段是 skipped。
	//
	// 探不通只会让 /health 报 degraded,不会 500 —— 理由见 HealthHandler.Check。
	Agent AgentProber

	// Verifier 校验访问令牌。私有路由组靠它。
	// 传 nil 的话私有接口一律 500 而不是放行,见 middleware.Auth。
	Verifier middleware.TokenVerifier

	// Revoker 查令牌的吊销状态。
	//
	// 传 nil 表示这个部署没启用吊销(比如没配 Redis):
	// 私有接口照常工作,只是被登出/禁用的令牌还能用到过期。
	//
	// **和 Verifier == nil 的方向不一样**,理由见 middleware.Auth 的注释:
	// 前者是接线错误(fail closed),后者是没启用这层防护(fail open)。
	Revoker middleware.Revoker

	// Auth 处理注册和登录。传 nil 时这两个接口一律 500 —— 路由照常注册,
	// 因为"接口不存在(404)"和"接口没接好(500)"是两回事,别混。
	Auth AuthService

	// Session 处理会话及其下属任务。传 nil 同上,500 不是 404。
	Session SessionService

	// Task 处理用户对单个任务的操作(查详情、取消)。
	Task TaskService

	// TaskCallback 消费 Agent 报上来的任务状态,挂在 /internal 下面。
	TaskCallback TaskCallbackService

	// InternalToken 是 /internal 路由组的共享密钥,来自 AGENT_CALLBACK_SECRET。
	//
	// 传空则那组接口一律 500 而不是放行 —— 它能直接改任务状态,
	// 漏配时放行等于把它开给全世界。见 middleware.InternalAuth。
	InternalToken string

	// Debug 打开后会注册 /debug/panic 这类只用于验证的路由。
	// 生产环境必须是 false。
	Debug bool

	// Limiter 是限流判定器。传 nil 表示这个部署没启用限流:
	// 中间件根本不挂载(而不是挂一个空操作),路由行为和没有限流时完全一致。
	//
	// 调用方注意:不能把一个值为 nil 的具体指针赋给这个接口字段,
	// 那样接口本身不是 nil,下面的 nil 判断会失效。
	Limiter middleware.Limiter

	// AuthLimits 是登录/注册入口的三层限额。Limiter 为 nil 时不用。
	AuthLimits middleware.AuthLimits

	// ChatLimits 是建任务入口的两层限额。Limiter 为 nil 时不用。
	ChatLimits middleware.ChatLimits

	// TrustedProxies 是可信反向代理(IP 或 CIDR),交给 gin 的 SetTrustedProxies。
	// nil 表示谁都不信,ClientIP 只认 RemoteAddr。
	TrustedProxies []string

	// Redis 给健康检查探 Redis 用。传 nil 则 /health 里 redis 字段是 skipped。
	//
	// 探不通只会让 /health 报 degraded,不会 500 —— 理由见 HealthHandler.Check。
	Redis RedisProber

	// SSEStream 读任务事件和任务状态。传 nil 时建任务那条 SSE 路由一律 500(见 handler.notWired)。
	//
	// 注意:不能把一个值为 nil 的具体指针赋给这个接口字段,
	// 那样接口本身不是 nil,下面的 nil 判断会失效(同 Limiter 的注释)。
	//
	// 就算真的这么干了,SSE handler 那边还有一道 isNilDep 兜着,
	// 会回 500 而不是 panic(同 middleware.Auth 对空声明的处理)。
	SSEStream SSEStreamService

	// TaskStarter 建任务并派发(POST /sessions/:id/tasks)。生产里是 *service.SessionService。
	// 传 nil 时那条路由一律 500;同样适用 SSEStream 上关于 nil 指针的注意事项。
	TaskStarter TaskStarter

	// SSEHub 是本副本的订阅表。传 nil 时 SSE 路由一律 500 ——
	// hub 没了,连接数上限就算不出来,那等于没有上限。
	SSEHub *sse.Hub

	// SSEConfig 是 SSE 那一段的参数。零值里的非法项会被 WithDefaults 换回默认值。
	SSEConfig config.SSE

	// Shutdown 是关停信号。收到后 SSE 连接会发一帧 shutdown 然后正常收尾。
	//
	// nil 表示不支持 —— select 一个 nil channel 会永久阻塞,那一路等于没有。
	Shutdown <-chan struct{}
}

// NewRouter 装配路由。
//
// 中间件顺序:TraceID → Recovery → Logger,私有组再加 Auth。
//   - TraceID 在最外层:后面两个都要往日志里写 trace_id。
//   - Recovery 在 Logger 外层:Logger 自己 panic 也能被兜住。
//   - Auth 只挂私有组:公开接口不该因为没带 token 就 401。
func NewRouter(d Deps) *gin.Engine {
	// 用 gin.New() 而不是 gin.Default():后者自带 Logger 和 Recovery,
	// 它们的输出不走我们的统一外壳,会和下面这三个重复。
	r := gin.New()

	// config.Validate 在启动时已经逐项解析过每个条目,所以走到下面这条日志
	// 说明有人绕过了配置加载。这里不能把错误吞掉不吭声:SetTrustedProxies 失败时
	// gin 会退回"谁都不信",而在反向代理后面,所有客户端的 RemoteAddr 都是代理本身,
	// 于是全部请求会挤进同一个 IP 桶,限流直接误伤全站。
	// 返回值只有 *gin.Engine,无法把错误往上抛,只能大声记一条。
	if err := r.SetTrustedProxies(d.TrustedProxies); err != nil {
		slog.Error("设置可信代理失败,ClientIP 将只认 RemoteAddr", "error", err)
	}

	// 默认是 false,不开的话 405 会退化成 404。
	r.HandleMethodNotAllowed = true

	r.Use(
		middleware.TraceID(),
		middleware.Recovery(),
		middleware.Logger(),
	)

	// 兜底也要走统一外壳 —— 否则客户端遇到 404 拿到的是 gin 的纯文本
	// "404 page not found",跟正常响应完全对不上。
	r.NoRoute(func(c *gin.Context) {
		response.Fail(c, response.CodeNotFound, "接口不存在")
	})
	r.NoMethod(func(c *gin.Context) {
		// 用 40500 而不是 40000:HTTP 状态是从业务码除出来的,
		// 拿 40000 兜的话这里会回 400,语义不对(路径是存在的,只是方法不对)。
		response.Fail(c, response.CodeMethodNotAllowed, "")
	})

	// ---- 公开路由 ----

	health := NewHealthHandler(d.DB, d.Agent, d.Redis)
	r.GET("/health", health.Check)

	api := r.Group("/api/v1")

	// 登录注册这类不需要令牌的接口挂这儿。
	// 单独开一个组是为了往上挂限流中间件 —— 撞库和批量注册
	// 只会打这两个接口,限流不该挂到全站。
	public := api.Group("")
	// Limiter 为 nil 时一个中间件都不挂,而不是挂一个空操作:
	// 没启用限流的部署(以及大多数只传了几个 Deps 字段的测试)路由链和从前完全一样。
	if d.Limiter != nil {
		public.Use(middleware.AuthRateLimit(d.Limiter, d.AuthLimits))
	}
	{
		auth := NewAuthHandler(d.Auth)
		public.POST("/auth/register", auth.Register)
		public.POST("/auth/login", auth.Login)
	}

	// ---- 私有路由:统一挂 Auth ----

	private := api.Group("")
	private.Use(middleware.Auth(d.Verifier, d.Revoker))
	{
		// 登出挂在私有组上:它要知道当前是哪个令牌才能吊销它。
		//
		// 挂在公开组上的话就没有 jti 可用 —— 也就没法只踢掉这一个会话,
		// 而把该用户的所有设备一起踢掉(那该用用户级 not_before)。
		auth := NewAuthHandler(d.Auth)
		private.POST("/auth/logout", auth.Logout)

		// 会话,以及挂在会话下面的任务。
		session := NewSessionHandler(d.Session)

		// 建任务限流只挂在会触发 LLM 循环的两条路由上,GET 和取消不限 ——
		// 与 TaskQuota 同一条规矩:花钱的是建。
		// (已知限制:断线重连的 POST 也算一次,会占 ChatRateLimit 的额度。)
		// 每次调用都返回一个全新的切片:若共用一个切片再 append 末尾的 handler,
		// 底层数组可能被复用,后一条路由会悄悄覆盖前一条的 handler,
		// 且只在容量恰好够用时才出现,极难排查。
		chatChain := func(h gin.HandlerFunc) []gin.HandlerFunc {
			if d.Limiter == nil {
				return []gin.HandlerFunc{h}
			}
			return []gin.HandlerFunc{middleware.ChatRateLimit(d.Limiter, d.ChatLimits), h}
		}

		private.POST("/sessions", chatChain(session.Create)...)
		private.GET("/sessions", session.List)
		private.GET("/sessions/:id", session.Detail)
		private.PATCH("/sessions/:id", session.UpdateTitle)
		private.DELETE("/sessions/:id", session.Delete)

		// 建任务,并直接以 SSE 返回这个任务的事件流(任务到终态后服务端关流)。
		// 必填 Idempotency-Key 头:断线后带同一个键重新 POST 会续上同一个任务,
		// 不会重复建。挂在私有组上,复用上面那个 middleware.Auth ——
		// token 走 Authorization 头,和别的接口完全一致,不自己写鉴权。
		//
		// 路径参数是 :id,和别的 /sessions/:id 同名 ——
		// gin 要求同一层级上的路径参数同名,混用会在启动时直接 panic。
		sseHandler := NewSSEHandler(d.SSEStream, d.TaskStarter, d.SSEHub, d.SSEConfig, d.Shutdown)
		private.POST("/sessions/:id/tasks", chatChain(sseHandler.CreateTask)...)
		private.GET("/sessions/:id/tasks", session.ListTasks)

		// 单个任务。task_uid 全局唯一,所以不挂在 /sessions 下面 ——
		// 客户端拿到 uid 之后不必再记它属于哪个会话。
		//
		// 注意 gin 的限制:同一层级上的路径参数必须同名。
		// /tasks/:uid 和 /tasks/:id 混用会在启动时直接 panic。
		task := NewTaskHandler(d.Task)
		private.GET("/tasks/:uid", task.Detail)
		private.POST("/tasks/:uid/cancel", task.Cancel)
	}

	// ---- 服务间路由:共享密钥,没有用户身份 ----
	//
	// 挂在引擎根上而不是 /api/v1 下面,是为了让"这条路径不是给用户的"
	// 从 URL 上就能看出来 —— 网关按前缀就能把 /internal 挡在公网之外,
	// 不用去认某一条具体的路由。
	//
	// 这个组下面绝不能出现拿入参当身份的接口(比如"列出用户 X 的任务"):
	// 共享密钥只能证明调用方是我们自己的服务,证明不了它代表谁。
	internalGroup := r.Group("/internal")
	internalGroup.Use(middleware.InternalAuth(d.InternalToken))
	{
		ih := NewInternalHandler(d.TaskCallback)
		internalGroup.POST("/tasks/:uid/callback", ih.TaskCallback)
	}

	// ---- 仅调试 ----

	if d.Debug {
		registerDebugRoutes(r)
	}

	return r
}

// registerDebugRoutes 注册只在调试模式下存在的路由。
// /debug/panic 是用来验证 Recovery 的:进程不该崩,响应该是 50000 外壳。
func registerDebugRoutes(r *gin.Engine) {
	r.GET("/debug/panic", func(c *gin.Context) {
		panic("这是一个故意触发的 panic,用于验证 Recovery 中间件")
	})
}
