# API 速查（v1.0.0）

> 导入路径：`import "github.com/mangenotwork/beacon-tower/udp"`（下称 `udp`）。所有 API 以实际签名为准。

## 构造与生命周期

```go
func NewServers(addr string, port int, opts ...Option) (*Servers, error) // 只 bind，不联网
func NewClient(host string, opts ...Option) (*Client, error)             // 只解析地址
func (s *Servers) Start() error
func (s *Servers) Run() error       // Start + Wait，阻塞直到 Stop
func (s *Servers) Wait()
func (s *Servers) WaitContext(ctx context.Context) error
func (s *Servers) Stop() error      // 幂等
func (s *Servers) StopContext(ctx context.Context) error
func (c *Client) /* 同上 Start/Run/Wait/WaitContext/Stop/StopContext */
func (s *Servers) LocalAddr() net.Addr
func (s *Servers) GetServersName() string
func (c *Client) LocalAddr() net.Addr
func (c *Client) GetName() string
func (c *Client) Connected() bool
func Version() string // "v1.0.0"
```

行为：`Start` 幂等；`Stop` 幂等；停止后再 `Start` 返回 `ErrClosed`。库**不**接管信号、不 `os.Exit`。

## 处理器注册（重复注册返回 `ErrHandlerExists`）

```go
// 服务端
func (s *Servers) PutHandleFunc(label string, fn ServersPutFunc) error
type ServersPutFunc func(s *Servers, c *ClientInfo, body []byte) error
func (s *Servers) GetHandleFunc(label string, fn ServersGetFunc) error
type ServersGetFunc func(s *Servers, param []byte) (int, []byte) // (HandlerCode, data)
func (s *Servers) RemovePutHandleFunc(label string) error
func (s *Servers) RemoveGetHandleFunc(label string) error

// 客户端
func (c *Client) GetHandleFunc(label string, fn ClientGetFunc) error
type ClientGetFunc func(c *Client, param []byte) (int, []byte)
func (c *Client) NoticeHandleFunc(label string, fn ClientNoticeFunc) error
type ClientNoticeFunc func(c *Client, data []byte)
func (c *Client) RemoveGetHandleFunc(label string) error
func (c *Client) RemoveNoticeHandleFunc(label string) error
```

## 发送与请求

```go
// Put：异步入队；返回 nil 只代表入队成功
func (c *Client) Put(label string, data []byte) error
func (c *Client) PutContext(ctx context.Context, label string, data []byte) error
func (c *Client) PutResultHandleFunc(fn ClientPutResultFunc) error // 观察每条 Put 的最终结果
type PutResult struct { Label string; MsgID int64; Status StatusCode; Err error }

// Get：同步请求-响应，未连接时快速失败（ErrNotConnected）
func (c *Client) Get(label string, param []byte) ([]byte, error)
func (c *Client) GetTimeout(label string, param []byte, timeout time.Duration) ([]byte, error)
func (c *Client) GetContext(ctx context.Context, label string, param []byte) ([]byte, error)
func (s *Servers) Get(label, name string, param []byte) ([]byte, error)
func (s *Servers) GetAtNameTimeOut(timeout time.Duration, label, name string, param []byte) ([]byte, error)
func (s *Servers) GetAtIP(label, name, ip string, param []byte) ([]byte, error)
func (s *Servers) GetAtIPTimeOut(timeout time.Duration, label, name, ip string, param []byte) ([]byte, error)
func (s *Servers) GetContext(ctx context.Context, label, name string, param []byte) ([]byte, error)
func (s *Servers) GetAtIPContext(ctx context.Context, label, name, ip string, param []byte) ([]byte, error)
func (s *Servers) GetFromClient(c *ClientInfo, label string, param []byte) ([]byte, error)
func (s *Servers) GetFromClientTimeout(c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error)
func (s *Servers) GetFromClientContext(ctx context.Context, c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error)

// Ping：空包测 RTT
func (c *Client) Ping() (time.Duration, error)
func (c *Client) PingTimeout(timeout time.Duration) (time.Duration, error)
func (c *Client) PingContext(ctx context.Context) (time.Duration, error)
```

`name == ""` 等价于名称 `"client"`（服务端查找客户端时）。

## Notice（服务端下发）

```go
func (s *Servers) Notice(name, label string, data []byte, retry *NoticeRetry) (NoticeResult, error)
func (s *Servers) NoticeAll(label string, data []byte, retry *NoticeRetry) (NoticeResult, error)
func (s *Servers) Set(c *ClientInfo, label string, data []byte, retry *NoticeRetry) (NoticeResult, error) // Put 回调里直接下发
type NoticeRetry struct { MaxRetry int; RetryInterval time.Duration } // nil = 用实例默认
type NoticeResult struct { Total int; Acked []string; Failed []string } // 元素形如 name@addr
```

错误：无目标 → `ErrNotFound`；部分失败 → `ErrNoticePartial`（同时返回 result）；已停止 → `ErrClosed`。

## 在线表 / 统计 / 事件

```go
func (s *Servers) OnLineTable() map[string]*ClientConnInfo // key = "name@addr"
type ClientConnInfo struct { Name, IP, Addr string; Online bool; LastTime, DiscardTime int64 }

func (s *Servers) Stats() Stats
func (c *Client) Stats() Stats
type Stats struct {
	PacketsReceived, PacketsSent, PacketsDropped, BytesReceived, BytesSent uint64
	PacketErrors, AuthFailures, Replays, RateLimited, UnknownCommands uint64
	Retransmissions, GetRequests, GetSuccesses, GetTimeouts uint64
	NoticeSent, NoticeAcked, NoticeFailed uint64
	BacklogLength, OnlineClients int // 客户端积压条数 / 服务端在线会话数
	RTT RTTStats                     // 指数桶近似分位
}
type RTTStats struct { Count uint64; P50, P95, P99, Avg, Max time.Duration }

func (st Stats) PrometheusText(prefix string) string // 空 prefix → "beacon_tower"

func (s *Servers) OnEvent(fn func(Event))
func (c *Client) OnEvent(fn func(Event))
func (s *Servers) ClearEventHook()
func (c *Client) ClearEventHook()
type Event struct { Type EventType; Name, Addr, Reason string; At time.Time }
// EventType：EventConnect(0) EventDisconnect(1) EventAuthFailure(2)
//            EventDrop(3) EventBacklogOverflow(4) EventHandlerError(5)
```

## 状态码与错误

```go
type StatusCode uint8
StatusOK(0) StatusAuthFail(1) StatusBadRequest(2) StatusHandlerError(3)

type RemoteError struct { Status StatusCode; HandlerCode int }
// errors.Is(err, udp.ErrRemoteError) 为 true；errors.As 可取 HandlerCode
HandlerOK(0) HandlerBadRequest(1) HandlerNotFound(2) // Get 业务码约定（0 = 成功）
```

哨兵（都用 `errors.Is`）：`ErrInvalidArgument`、`ErrInvalidName`、`ErrInvalidSecret`、
`ErrInvalidConnectCode`、`ErrPacketTooLarge`、`ErrMalformedPacket`、`ErrAuthFailed`、
`ErrUnknownCommand`、`ErrNotConnected`、`ErrTimeout`、`ErrClosed`、`ErrNotFound`、
`ErrHandlerExists`、`ErrBacklogFull`、`ErrPersistence`、`ErrRemoteError`、`ErrNoticePartial`、
`ErrMessageTooLarge`、`ErrVersionMismatch`、`ErrInsecureDefaults`。

## Option 全表（默认值以 `udp/config.go` 为准）

| 分组 | Option | 默认 |
| --- | --- | --- |
| 标识/凭据 | `WithName`、`WithConnectCode`、`WithSecret`(≥16B)、`WithServerName`、`WithInsecureDefaults` | name 自动；code `c`；secret 内置（不安全） |
| 报文 | `WithMaxDatagram`(256–9000)、`WithMaxMessage`(1KiB–1MiB)、`WithCompression` | 1200 / 64KiB / true |
| 并发 | `WithWorkers`、`WithQueueDepth`(≥16)、`WithQueueFullPolicy`(Drop/Block) | 自动 / 1024 / Drop |
| 心跳/超时 | `WithHeartbeat`、`WithOnlineTimeout`、`WithScanInterval`、`WithGetTimeout` | 5s / 12s / 2s / 1500ms |
| Notice | `WithNoticeRetry(max, interval)` | 3 / 200ms |
| 分片 | `WithReassemblyTimeout`、`WithMaxAssemblies`(1–64) | 5s / 8 |
| 积压 | `WithBacklogDir`、`WithBacklogMemMax`、`WithBacklogBatch`、`WithBacklogFileMax`、`WithBacklogFsync` | 空(不落盘) / 10000 / 64 / 0 / true |
| 重连/补发 | `WithReconnectBackoff(min,max)`、`WithDrainInterval` | 500ms–10s / 50ms |
| 安全 | `WithIPAllowList`/`WithIPDenyList`、`WithNameAllowList`/`WithNameDenyList`、`WithRateLimit(perSec,burst)`、`WithRateLimitIdleTTL` | 空 / 空 / 关闭 / 5m |
| 日志/观测 | `WithLogger`、`WithLogLevel`、`WithPacketTrace` | stderr / Info / false |
| ID | `WithIDNode`(0–1023) | 自动 |

一端专用 Option 传给另一端会被**忽略**（不报错）。

## 密钥轮换 / 日志

```go
func (s *Servers) RotateSecret(secret string, grace time.Duration) error // 宽限期内容忍旧密钥
func (s *Servers) RotateConnectCode(code string) error
func (c *Client) RotateSecret(secret string) error // 立即用新密钥重握手

type Logger interface { Debugf/Infof/Warnf/Errorf(format string, args ...interface{}) }
func NewTextLogger(w io.Writer) Logger     // info 及以上
func NewDebugLogger(w io.Writer) Logger    // 含 debug（含包轨迹）
func NewTextLoggerLevel(w io.Writer, level LogLevel) Logger
func NopLogger() Logger
type LogLevel int // LogLevelDebug/Info/Warn/Error
type StructuredLogger interface { LogStructured(level, msg string, fields map[string]string) }
```

## 语义速记

- 至少一次；业务不重复执行（服务端按 `name+msgID` 去重，客户端 Notice 去重）。
- 不保证顺序；需要顺序请在负载里带序号。
- 分片自动（单分片明文 = `maxDatagram-46`，默认 1154B）；丢片靠整条重传。
- `Put` 被拒（`StatusBadRequest`/`StatusHandlerError`）后**不再重试**；`StatusAuthFail` 触发重连。
- `Get` 未连接立即 `ErrNotConnected`；`Get` 非 0 业务码返回「数据 + `*RemoteError`」。
- `Stats.RTT` 是桶近似值，粗时钟可能为 0，只看量级。
