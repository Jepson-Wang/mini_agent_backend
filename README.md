# mini_agent_backend

面向 LLM Agent 的任务网关后端(Go)。

用户通过 HTTP 登录、建会话、发任务;本服务把任务经 **gRPC server-streaming** 派发给
Python 写的 Agent 执行器,消费它推回来的事件流,把任务状态收敛到 Postgres,
并通过 **SSE** 把执行过程(思考、工具调用、工具结果)实时推给浏览器。

核心难点是:**一个长耗时、会失败、每次都在花钱的异步任务,怎么把它的状态管对。**

## 架构

```
              HTTP / SSE                       gRPC (server-streaming)
  浏览器 ─────────────────────> backend (Go) ─────────────────────────> Agent (Python)
                               │      │                                    │
                         Postgres   Redis                               LLM API
                  (用户/会话/任务/事件) (限流 / 吊销 / 选主锁 / SSE 唤醒)
```

- backend 是 **gRPC 客户端**,Agent 是 gRPC 服务端。
- 契约在 `proto/agent/v1/agent.proto`:`RunTask`(服务端流)、`CancelTask`、`Health`。
- Redis 是**可选**依赖:不配 `REDIS_ADDR` 时服务照常运行,限流、吊销、选主不启用,
  SSE 退化为纯轮询。

## 技术栈

Go 1.26 · Gin · gRPC / Protobuf · GORM + PostgreSQL · go-redis · golang-jwt · bcrypt ·
slog(JSON 日志)· miniredis(测试)

## 核心设计

每一条的完整推演和"为什么不用另一种做法"见 [CLAUDE.md](CLAUDE.md)。

### 任务状态机:一条条件 UPDATE 做并发仲裁

```
pending ──► running ──► succeeded / failed     (Agent 事件)
   └──────────┴───────► canceled               (仅用户取消)
```

- 用户取消、Agent 事件、流中断收尾、后台回收器四个写入方,统一走
  `UPDATE ... WHERE task_uid = ? AND status IN (...)`,靠行锁决定谁先到,终态不会被覆盖。
  不需要分布式锁,也不需要先查再写。([`repository/task.go`](internal/repository/task.go))
- 取消是**先落库、再通知 Agent**:迟到的"成功"事件自然落空。
- 派发放在**事务提交之后**:否则 Agent 的首条事件读不到这一行,任务永远停在 `pending`。
- Agent 和回收器**不能写 `canceled`**:否则一个故障会伪装成"用户自己取消的"。

### gRPC 链路的容错

- **防腐层**:proto 类型只允许出现在 `internal/agentclient`,由测试解析全仓库 import 强制;
  gRPC 错误翻译成本地哨兵,原文(含内网地址)不出这个包。
- **熔断器**(自研三态,[`pkg/breaker`](internal/pkg/breaker/breaker.go)):server-streaming 的
  `RunTask` 建流时不等对端应答,所以健康记账放在**第一次 `Recv`**,而不是建流的返回值。
- **应用层断流重试**([`agentclient/retry.go`](internal/agentclient/retry.go)):gRPC 内置重试在收到首条
  消息后即失效,中途断流必须自己重发。判据是"之前是否收到过事件";是否重发由业务层查库决定;
  每次重发重新过熔断器;指数退避。
- **按处置方式分类错误**:"执行器满了"(`RESOURCE_EXHAUSTED`)和"上一次还没散场"
  (`ALREADY_EXISTS`)都不计入熔断;前者不重试,后者退避后再来。

### 兜底:心跳 + 回收器 + 选主

- 进度事件刷新任务的 `updated_at`,节流条件写在 SQL 的 `WHERE` 里,多副本下天然有效。
- 后台回收器按 `(status, updated_at)` 索引扫描长时间无进展的任务,只收尾为 `failed`,不重跑。
  ([`service/reconcile.go`](internal/service/reconcile.go))
- 多副本时用 Redis `SET NX PX` 选主,Lua 比对 token 后释放。锁不承担正确性(下游 CAS 已保证),
  所以不用 Redlock;Redis 故障时退化为多副本重复扫描。([`pkg/redislock`](internal/pkg/redislock/lock.go))

### SSE 实时推送

- **事件落库是权威,Redis Pub/Sub 只发唤醒信号**(消息体只有 `session_id`)。订阅方被唤醒后
  读库里 `id > 游标` 的事件,信号丢失只影响实时性,不丢数据。
- 支持 `Last-Event-ID` 断点续传;有兜底轮询,无 Redis 时自动降级为纯轮询。
- 发布路径的超时落在 socket 上:发布与订阅使用两个超时策略相反的客户端,
  避免 Redis 半开时阻塞 Agent 事件流。([`pkg/sse/bus.go`](internal/pkg/sse/bus.go))
- 每会话 / 每用户 / 全进程三级连接数上限;本地唤醒通道容量为 1、非阻塞投递。

### 鉴权与防滥用

- **JWT**:HS256 + 算法白名单,`exp` / `jti` 必需。登出写入按 `jti` 的 Redis 黑名单,
  TTL 与令牌剩余有效期(含校验余量)对齐,由 Redis 自动回收。([`pkg/revoke`](internal/pkg/revoke/revoke.go))
- **滑动窗口限流**:Redis ZSET + Lua。登录注册按全局 / IP / 邮箱三维,建任务按全局 / 用户两维;
  先全部判定再统一记账,被窄桶拒绝的请求不消耗全局额度;时钟取 Redis `TIME`。
  ([`pkg/ratelimit`](internal/pkg/ratelimit/ratelimit.go))
- **三层防滥用各管一件事**:任务配额管总量(默认 200 / 24h),限流管速率,
  Agent 侧并发护栏管同时在跑的数量。
- **信息不泄露**:登录失败统一错误码防账号枚举;越权访问统一返回 404 防 ID 探测;
  限流 key 中的邮箱经 HMAC 去标识化;内部错误原文不进响应体。

### 降级策略

| 情况 | 行为 |
|---|---|
| 未配置 Redis | 限流 / 吊销 / 选主不启用,SSE 改为轮询,启动时 Warn |
| Redis 运行期故障 | 放行(fail open):口令和签名校验仍在 |
| Redis 启动期连不上 | 重试 3 次后退出:多半是配错了 |
| 依赖漏接线(nil) | 一律 500(fail closed),不放行也不伪装成 404 |
| Agent 不可用 | `/health` 返回 200 + `degraded`,不触发编排系统重启全部实例 |
| 数据库不可用 | `/health` 返回 500 |

## 接口

统一响应外壳 `{code, message, data}`,业务码前三位与 HTTP 状态码一致(如 `42901` → 429)。

| 方法 | 路径 | 鉴权 | 说明 |
|---|---|---|---|
| GET | `/health` | 无 | 数据库 / Agent / Redis / 熔断器状态 |
| POST | `/api/v1/auth/register` | 无(限流) | 注册并直接返回令牌 |
| POST | `/api/v1/auth/login` | 无(限流) | 登录 |
| POST | `/api/v1/auth/logout` | JWT | 吊销当前令牌 |
| POST | `/api/v1/sessions` | JWT(限流) | 建会话,可同时带首个任务 |
| GET | `/api/v1/sessions` | JWT | 会话列表 |
| GET / PATCH / DELETE | `/api/v1/sessions/:id` | JWT | 详情 / 改标题 / 软删除 |
| POST | `/api/v1/sessions/:id/tasks` | JWT(限流) | 在会话下建任务并派发 |
| GET | `/api/v1/sessions/:id/tasks` | JWT | 会话下的任务列表 |
| GET | `/api/v1/sessions/:id/stream` | JWT | SSE 事件流 |
| GET | `/api/v1/tasks/:uid` | JWT | 任务详情(含最终答复) |
| POST | `/api/v1/tasks/:uid/cancel` | JWT | 取消任务 |
| POST | `/internal/tasks/:uid/callback` | 共享密钥 | 服务间状态回调 |

## 目录结构

```
cmd/server          唯一入口:读配置、组装依赖、启动、优雅关闭
internal/
  config            配置结构体、四层加载、启动校验
  model             数据模型 + 业务错误
  repository        数据访问,把 GORM 错误翻译成业务错误
  service           业务规则、事务边界、任务事件处理、配额、回收器
  handler           HTTP 路由、DTO、SSE
  middleware        TraceID / Recovery / Logger / Auth / InternalAuth / 限流
  agentclient       Agent 的 gRPC 客户端(唯一允许 import proto 生成代码的包)
  pkg/
    breaker         三态熔断器
    ratelimit       Redis 滑动窗口限流
    revoke          JWT 吊销名单
    redislock       Redis 租约锁
    redisx          Redis 客户端封装(显式超时)
    sse             SSE 帧编码、本地订阅表、跨副本唤醒总线
    token           JWT 签发与校验
    response        统一响应外壳与错误映射
    validate        参数校验与中文错误文案
    hash / emailx / trace / ulid / ptr
proto/agent/v1      与 Agent 共享的 gRPC 契约
gen                 protoc 产物,不入库
configs             config.yaml
migrations          空占位;表结构以 main.go 里的 AutoMigrate 为准
```

## 快速开始

依赖:Go 1.26、PostgreSQL、`protoc`(含 `protoc-gen-go` / `protoc-gen-go-grpc`);
Redis 可选;Agent 执行器见 Agent 仓库。

```bash
make proto                    # 生成 gRPC 代码(*.pb.go 不入库,新克隆必须先跑)
cp .env.example .env          # 填 JWT_SECRET(至少 32 字节):openssl rand -base64 48
make run                      # 默认监听 :8080,Agent 地址默认 localhost:50051
```

启用 Redis(限流、吊销、选主、SSE 跨副本唤醒):

```bash
docker run -d -p 6379:6379 redis:7-alpine
REDIS_ADDR=localhost:6379 make run
```

配置优先级:内置默认值 < `configs/config.yaml` < `.env` < 真实环境变量。
`JWT_SECRET` 只从环境变量读取,缺失或不足 32 字节直接启动失败。
全部配置项及说明见 [`.env.example`](.env.example)。

前端(`../frontend`,Vite + React)通过 dev proxy 转发 `/api` 和 `/health`。
本服务没有 CORS 中间件,浏览器直连会在预检时被拦下。

## 测试

```bash
make test       # 不连库:需要数据库的用例显式跳过
make test-db    # 连库:真跑 repository / service 层(需 TEST_DSN 指向独立测试库)
make test-ci    # 没有 TEST_DSN 直接失败
make vet
```

- 数据库用例每个用例一个事务、结束回滚,天然隔离。
- 限流、配额、回收器、熔断器的用例不依赖外部服务(miniredis / 内存实现 / 可注入时钟)。
- 裸 `go test ./...` 在没有 `TEST_DSN` 时会**故意失败**:`go test` 不带 `-v` 时,
  "全部跳过"和"全部通过"输出完全一样,而跳过的用例里有安全相关的断言。

## 修改 gRPC 契约

`proto/agent/v1/agent.proto` 是权威副本,Agent 仓库里那一份必须逐字节一致。
加枚举值只追加、不改已有编号;两边各自重新生成代码并更新事件类型映射表。
proto3 枚举是开放的,先升级哪一边都不会崩:未识别的值会被当作 `unknown` 继续处理并记一条 Warn。
