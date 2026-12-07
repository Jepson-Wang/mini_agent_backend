package model

import "errors"

// 业务错误。仓库层负责把 gorm / 驱动的错误翻译成这里的值,
// 上层只认这些,不需要知道底下用的是哪个数据库。
var (
	ErrEmailOccupied   = errors.New("email or password is not valid")
	ErrUserNotFound    = errors.New("no users found")
	ErrSessionExists   = errors.New("session already exists")
	ErrSessionNotFound = errors.New("session not found")
	ErrTaskExists      = errors.New("task already exists")
	ErrTaskNotFound    = errors.New("task not found")

	// ErrTaskNotCancelable 任务已经到终态,取消不了了。
	//
	// 它和 ErrTaskNotFound 分得开是安全的:能走到这一步说明调用方
	// 已经证明了这个任务是他自己的(见 service.TaskService.mustOwn),
	// 告诉他「已经跑完了」不多泄露任何东西。
	ErrTaskNotCancelable = errors.New("task is not cancelable")

	// ErrTaskQuotaExceeded 用户在配额窗口内建的任务已经到上限。
	//
	// 是"稍后再试"而不是"你错了":同样的请求过一个窗口就会成功,
	// 所以对外走 42900 而不是 400 —— 前者告诉客户端可以退避重试。
	ErrTaskQuotaExceeded = errors.New("task quota exceeded")

	// ErrTaskStatusInvalid 回调报上来的状态不在我们认识的那几个里。
	ErrTaskStatusInvalid = errors.New("invalid task status")

	// ErrInvalidCredentials 登录失败。
	// "用户不存在"和"密码错误"都必须归到这一个错误上,对外的 code 和文案
	// 也必须完全一致,否则登录接口就成了账号探测器。
	ErrInvalidCredentials = errors.New("invalid credentials")

	// ErrAgentUnavailable 执行器(Agent)连不上,或者熔断器已经打开。
	//
	// 定在 model 而不是直接用 agentclient 的哨兵:response 包要按错误查表,
	// 让它 import agentclient 等于把响应外壳挂到 gRPC 基础设施上 ——
	// 以后换个执行方式(HTTP、消息队列),这张表就得跟着改。
	// service 层负责把 agentclient 的错误翻成这两个,见 service.translateAgentErr。
	ErrAgentUnavailable = errors.New("agent unavailable")

	// ErrAgentTimeout 执行器在时限内没回话。
	// 和 ErrAgentUnavailable 分开:超时的请求可能已经在对面跑起来了。
	ErrAgentTimeout = errors.New("agent timeout")

	// ErrAgentBusy 执行器接不了活:并发任务数已达上限。
	//
	// 它和 ErrAgentUnavailable 的区别是**方向**:一个是「接不了活」
	// (对面好得很,只是同时能跑的任务数到顶了),一个是「连不上」
	// (对面本身出事了)。前者不该被当成故障去熔断、隔离,后者该。
	//
	// 定在 model 而不是直接用 agentclient 的哨兵,理由同 ErrAgentUnavailable:
	// response 包要按错误查表,让它 import agentclient 等于把响应外壳
	// 挂到 gRPC 基础设施上。
	ErrAgentBusy = errors.New("agent busy")

	// ErrSSEOverloaded 实时推送的连接数已达上限。
	//
	// 它和 ErrAgentBusy 一样是「容量到顶」而不是「出了故障」,但说的
	// 不是执行器而是本服务自己的 SSE 连接数。
	//
	// 定在 model 是因为 response 包要按错误查表:让 response 直接认
	// handler 包里的码,等于把 HTTP 响应外壳挂到 SSE 实现上,
	// 而 SSE 只是这条链路上的一环。
	ErrSSEOverloaded = errors.New("sse overloaded")

	// ErrIdempotencyKeyReused 同一个幂等键被用在了另一个请求上
	// (会话不同,或者输入不同)。
	//
	// 对外是 409:请求本身没毛病,是这个键已经绑定了别的请求。
	// 客户端该换一个新键,而不是重试 —— 重试多少次都是同一个结果。
	ErrIdempotencyKeyReused = errors.New("idempotency key reused")

	// ErrUserDisabled 账号不可登录(封禁、注销等)。
	//
	// 它和 ErrInvalidCredentials 分开是安全的,前提是**先校验口令再看状态**:
	// 能走到这一步说明对方已经拿着正确口令了,告诉他"账号被禁用"不多泄露什么,
	// 反倒省掉一轮客服。顺序反过来就成了枚举接口 —— 不知道口令也能问出
	// 某个邮箱是否注册过。见 service.AuthService.Login。
	ErrUserDisabled = errors.New("user disabled")
)
