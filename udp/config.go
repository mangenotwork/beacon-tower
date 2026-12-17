package udp

import (
	"fmt"
	"runtime"
	"strings"
	"time"
)

// autoWorkers 返回默认收包 worker 数（2×GOMAXPROCS，上限 32）。
func autoWorkers() int {
	n := runtime.GOMAXPROCS(0) * 2
	if n < 2 {
		n = 2
	}
	if n > 32 {
		n = 32
	}
	return n
}

// 默认参数（PLAN.md C14：全部可通过 Option 覆盖）。
const (
	defaultConnectCode = "c"
	defaultSecret      = "12345678"

	defaultMaxDatagram       = 1200
	defaultQueueDepth        = 1024
	defaultGetTimeout        = 1500 * time.Millisecond
	defaultHeartbeat         = 5 * time.Second
	defaultOnlineTimeout     = 12 * time.Second // 必须 >= 2×心跳，容忍连续丢失 2 个心跳回包
	defaultScanInterval      = 2 * time.Second
	defaultNoticeMaxRetry    = 3
	defaultNoticeRetryPeriod = 200 * time.Millisecond
	defaultBacklogMemMax     = 10000
	defaultBacklogBatch      = 64
	defaultReconnectMin      = 500 * time.Millisecond
	defaultReconnectMax      = 10 * time.Second
	defaultMaxDecompressed   = 1 << 20 // 单条消息解压后上限，防 zip bomb
	minMaxDatagram           = 256
	maxMaxDatagram           = 9000
	minSecretLen             = 8
	maxNameLen               = 7
)

// options 是 Servers/Client 共用的配置集合，由 New 时校验并固化为内部配置。
type options struct {
	name        string
	connectCode string
	secret      string
	maxDatagram int
	compression bool

	workers    int
	queueDepth int
	logger     Logger

	heartbeat     time.Duration // 客户端心跳周期；服务端用于计算 onlineTimeout 下界
	onlineTimeout time.Duration // 服务端剔除超时
	scanInterval  time.Duration // 服务端时间轮扫描周期
	getTimeout    time.Duration // Get 默认超时
	noticeMax     int
	noticeRetry   time.Duration

	backlogDir     string
	backlogMemMax  int
	backlogBatch   int
	backlogFileMax int64 // 0 表示不限

	reconnectMin time.Duration
	reconnectMax time.Duration

	idNode int64 // <0 表示自动分配
}

func defaultOptions() options {
	return options{
		name:           "",
		connectCode:    defaultConnectCode,
		secret:         defaultSecret,
		maxDatagram:    defaultMaxDatagram,
		compression:    true,
		workers:        0, // 0 表示按 CPU 自动计算
		queueDepth:     defaultQueueDepth,
		logger:         nil,
		heartbeat:      defaultHeartbeat,
		onlineTimeout:  defaultOnlineTimeout,
		scanInterval:   defaultScanInterval,
		getTimeout:     defaultGetTimeout,
		noticeMax:      defaultNoticeMaxRetry,
		noticeRetry:    defaultNoticeRetryPeriod,
		backlogDir:     "",
		backlogMemMax:  defaultBacklogMemMax,
		backlogBatch:   defaultBacklogBatch,
		backlogFileMax: 0,
		reconnectMin:   defaultReconnectMin,
		reconnectMax:   defaultReconnectMax,
		idNode:         -1,
	}
}

// Option 是 Servers/Client 的通用配置函数。部分选项只对一端有意义
// （详见各选项注释），对另一端会被忽略（不报错，避免配置代码在切换端别时失败）。
type Option func(*options) error

// WithName 设置实例名称（最长 7 字节，不能包含 '@'；服务端默认 "servers"、客户端默认 "client"）。
func WithName(name string) Option {
	return func(o *options) error {
		if len(name) > maxNameLen {
			return fmt.Errorf("%w: 名称最长 %d 字节，实际 %d", ErrInvalidName, maxNameLen, len(name))
		}
		if strings.ContainsRune(name, '@') {
			return fmt.Errorf("%w: 名称不能包含 '@'", ErrInvalidName)
		}
		o.name = name
		return nil
	}
}

// WithConnectCode 设置连接码（服务端配发，双端必须一致）。
func WithConnectCode(code string) Option {
	return func(o *options) error {
		if code == "" {
			return ErrInvalidConnectCode
		}
		o.connectCode = code
		return nil
	}
}

// WithSecret 设置预共享密钥（至少 8 字节，双端必须一致；内部会经 KDF 派生 AES-256 密钥）。
func WithSecret(secret string) Option {
	return func(o *options) error {
		if len(secret) < minSecretLen {
			return fmt.Errorf("%w: 至少 %d 字节", ErrInvalidSecret, minSecretLen)
		}
		o.secret = secret
		return nil
	}
}

// WithLogger 注入日志实现（默认输出 stderr；如需静默用 NopLogger()）。
func WithLogger(l Logger) Option {
	return func(o *options) error {
		if l == nil {
			return fmt.Errorf("%w: logger 不能为 nil", ErrInvalidArgument)
		}
		o.logger = l
		return nil
	}
}

// WithMaxDatagram 设置单个数报的最大字节数（包含 15 字节头与 AEAD tag）。
func WithMaxDatagram(n int) Option {
	return func(o *options) error {
		if n < minMaxDatagram || n > maxMaxDatagram {
			return fmt.Errorf("%w: maxDatagram 必须在 [%d,%d]", ErrInvalidArgument, minMaxDatagram, maxMaxDatagram)
		}
		o.maxDatagram = n
		return nil
	}
}

// WithCompression 控制负载是否 zlib 压缩（双端必须一致）。
func WithCompression(enabled bool) Option {
	return func(o *options) error {
		o.compression = enabled
		return nil
	}
}

// WithWorkers 设置收包 worker 数量（0 表示按 GOMAXPROCS 自动计算）。
func WithWorkers(n int) Option {
	return func(o *options) error {
		if n <= 0 {
			return fmt.Errorf("%w: workers 必须 > 0", ErrInvalidArgument)
		}
		o.workers = n
		return nil
	}
}

// WithQueueDepth 设置收包任务队列长度（超出后丢弃并计数，避免无界 goroutine）。
func WithQueueDepth(n int) Option {
	return func(o *options) error {
		if n < 16 {
			return fmt.Errorf("%w: queueDepth 必须 >= 16", ErrInvalidArgument)
		}
		o.queueDepth = n
		return nil
	}
}

// WithHeartbeat 设置客户端心跳周期（服务端会用它校验 onlineTimeout 的下界）。
func WithHeartbeat(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: heartbeat 必须 > 0", ErrInvalidArgument)
		}
		o.heartbeat = d
		return nil
	}
}

// WithOnlineTimeout 设置服务端剔除离线客户端的超时（必须大于心跳周期）。
func WithOnlineTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: onlineTimeout 必须 > 0", ErrInvalidArgument)
		}
		o.onlineTimeout = d
		return nil
	}
}

// WithScanInterval 设置服务端时间轮扫描周期。
func WithScanInterval(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: scanInterval 必须 > 0", ErrInvalidArgument)
		}
		o.scanInterval = d
		return nil
	}
}

// WithGetTimeout 设置 Get 的默认超时。
func WithGetTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: getTimeout 必须 > 0", ErrInvalidArgument)
		}
		o.getTimeout = d
		return nil
	}
}

// WithNoticeRetry 设置 Notice 默认重试次数与重试间隔。
func WithNoticeRetry(maxRetry int, interval time.Duration) Option {
	return func(o *options) error {
		if maxRetry <= 0 || interval <= 0 {
			return fmt.Errorf("%w: notice 重试参数必须 > 0", ErrInvalidArgument)
		}
		o.noticeMax = maxRetry
		o.noticeRetry = interval
		return nil
	}
}

// WithBacklogDir 设置客户端积压落盘目录（空表示仅内存）。
func WithBacklogDir(dir string) Option {
	return func(o *options) error {
		o.backlogDir = dir
		return nil
	}
}

// WithBacklogMemMax 设置内存积压上限（超过后落盘并清空内存）。
func WithBacklogMemMax(n int) Option {
	return func(o *options) error {
		if n <= 0 {
			return fmt.Errorf("%w: backlogMemMax 必须 > 0", ErrInvalidArgument)
		}
		o.backlogMemMax = n
		return nil
	}
}

// WithBacklogBatch 设置每次补发积压的最大条数（避免弱网恢复瞬间雪崩）。
func WithBacklogBatch(n int) Option {
	return func(o *options) error {
		if n <= 0 {
			return fmt.Errorf("%w: backlogBatch 必须 > 0", ErrInvalidArgument)
		}
		o.backlogBatch = n
		return nil
	}
}

// WithBacklogFileMax 设置积压文件字节上限（0 表示不限）。
func WithBacklogFileMax(n int64) Option {
	return func(o *options) error {
		if n < 0 {
			return fmt.Errorf("%w: backlogFileMax 不能为负", ErrInvalidArgument)
		}
		o.backlogFileMax = n
		return nil
	}
}

// WithReconnectBackoff 设置断线重连退避区间。
func WithReconnectBackoff(min, max time.Duration) Option {
	return func(o *options) error {
		if min <= 0 || max < min {
			return fmt.Errorf("%w: reconnect backoff 区间非法", ErrInvalidArgument)
		}
		o.reconnectMin = min
		o.reconnectMax = max
		return nil
	}
}

// WithIDNode 设置 ID 生成器节点号（0..1023，多进程写同一后端时用于避免 ID 冲突）。
func WithIDNode(node int64) Option {
	return func(o *options) error {
		if node < 0 || node > 1023 {
			return fmt.Errorf("%w: id node 必须在 [0,1023]", ErrInvalidArgument)
		}
		o.idNode = node
		return nil
	}
}

func applyOptions(opts []Option, o *options, isServer bool) error {
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(o); err != nil {
			return err
		}
	}
	if o.name == "" {
		if isServer {
			o.name = "servers"
		} else {
			o.name = "client"
		}
	}
	if isServer {
		if o.onlineTimeout < o.heartbeat*2 {
			// 允许用户只配 heartbeat 时自动放大 onlineTimeout
			o.onlineTimeout = o.heartbeat*2 + o.heartbeat/2
		}
		if o.scanInterval > o.onlineTimeout/2 {
			o.scanInterval = o.onlineTimeout / 2
			if o.scanInterval <= 0 {
				o.scanInterval = time.Second
			}
		}
	}
	if o.workers <= 0 {
		o.workers = autoWorkers()
	}
	if o.queueDepth < o.workers {
		o.queueDepth = o.workers * 2
	}
	if o.backlogBatch > o.backlogMemMax {
		o.backlogBatch = o.backlogMemMax
	}
	if o.logger == nil {
		o.logger = defaultLogger()
	}
	return nil
}
