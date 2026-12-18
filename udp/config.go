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
	// 默认凭据只用于本地开发/测试；构造时若未显式配置且未 WithInsecureDefaults(true) 会返回
	// ErrInsecureDefaults（SEC-02）。长度 >= minSecretLen，保证派生密钥的输入强度。
	defaultSecret = "insecure-default-secret-change-me"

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
	defaultDrainInterval     = 50 * time.Millisecond // 积压补发节奏（独立于心跳）
	defaultMaxDecompressed   = 1 << 20               // 单条消息解压后上限，防 zip bomb
	defaultRateLimitIdleTTL  = 5 * time.Minute       // 限速桶空闲回收阈值

	defaultMaxMessage        = 64 << 10 // 单条消息（编码后）上限，超过报 ErrMessageTooLarge
	defaultReassemblyTimeout = 5 * time.Second
	defaultMaxAssemblies     = 8
	minMaxMessage            = 1024
	maxMaxMessage            = 1 << 20
	maxAssembliesLimit       = 64

	minMaxDatagram = 256
	maxMaxDatagram = 9000
	minSecretLen   = 16
	maxNameLen     = 7
)

// options 是 Servers/Client 共用的配置集合，由 New 时校验并固化为内部配置。
type options struct {
	name        string
	connectCode string
	secret      string
	maxDatagram int
	compression bool

	workers         int
	queueDepth      int
	queueFullPolicy QueueFullPolicy // PERF-01：队列满时丢弃还是阻塞
	logger          Logger
	logLevel        LogLevel // OBS-03：日志最低级别
	packetTrace     bool     // OBS-03：debug 级别打印数据报轨迹（脱敏）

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
	backlogFsync   bool  // PERF-05：落盘每批是否 fsync（默认 true）

	reconnectMin time.Duration
	reconnectMax time.Duration

	idNode int64 // <0 表示自动分配

	// 分片与重组（REL-05 / REL-06）。
	drainInterval     time.Duration // 积压补发节奏（独立于心跳）
	maxMessage        int           // 单条消息编码后上限
	reassemblyTimeout time.Duration // 未完成重组超时
	maxAssemblies     int           // 每个对端同时进行的重组上限
	chunkSize         int           // 单个分片的最大明文负载（由 maxDatagram 推导）
	maxFragments      int           // 单条消息最大分片数（由 maxMessage/chunkSize 推导）

	// 安全（SEC-02/06/07/08）。
	allowInsecureDefaults bool     // 显式允许默认凭据（仅开发/测试）
	expectedServerName    string   // 客户端期望的服务端名称（空表示不校验）
	ipAllowList           []string // 服务端 IP 白名单（精确 IP 或 CIDR；空表示不限制）
	ipDenyList            []string // 服务端 IP 黑名单（优先于白名单）
	nameAllowList         []string // 服务端客户端名称白名单（空表示不限制）
	nameDenyList          []string // 服务端客户端名称黑名单（优先）
	rateLimitPerSecond    float64  // 服务端每 IP 每秒令牌数（<=0 表示关闭）
	rateLimitBurst        int      // 服务端每 IP 桶容量
	rateLimitIdleTTL      time.Duration
}

func defaultOptions() options {
	return options{
		name:            "",
		connectCode:     defaultConnectCode,
		secret:          defaultSecret,
		maxDatagram:     defaultMaxDatagram,
		compression:     true,
		workers:         0, // 0 表示按 CPU 自动计算
		queueDepth:      defaultQueueDepth,
		queueFullPolicy: QueueFullDrop,
		logger:          nil,
		logLevel:        LogLevelInfo,
		packetTrace:     false,
		heartbeat:       defaultHeartbeat,
		onlineTimeout:   defaultOnlineTimeout,
		scanInterval:    defaultScanInterval,
		getTimeout:      defaultGetTimeout,
		noticeMax:       defaultNoticeMaxRetry,
		noticeRetry:     defaultNoticeRetryPeriod,
		backlogDir:      "",
		backlogMemMax:   defaultBacklogMemMax,
		backlogBatch:    defaultBacklogBatch,
		backlogFileMax:  0,
		backlogFsync:    true,
		reconnectMin:    defaultReconnectMin,
		reconnectMax:    defaultReconnectMax,
		idNode:          -1,

		drainInterval:     defaultDrainInterval,
		maxMessage:        defaultMaxMessage,
		reassemblyTimeout: defaultReassemblyTimeout,
		maxAssemblies:     defaultMaxAssemblies,

		rateLimitIdleTTL: defaultRateLimitIdleTTL,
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

// WithSecret 设置预共享密钥（至少 16 字节，双端必须一致；内部会经 KDF 派生 AES-256 密钥）。
func WithSecret(secret string) Option {
	return func(o *options) error {
		if len(secret) < minSecretLen {
			return fmt.Errorf("%w: 至少 %d 字节", ErrInvalidSecret, minSecretLen)
		}
		o.secret = secret
		return nil
	}
}

// WithLogLevel 设置日志最低级别（OBS-03；默认 LogLevelInfo）。注入的自定义 Logger 也会被过滤。
func WithLogLevel(level LogLevel) Option {
	return func(o *options) error {
		if level < LogLevelDebug || level > LogLevelError {
			return fmt.Errorf("%w: logLevel 越界", ErrInvalidArgument)
		}
		o.logLevel = level
		return nil
	}
}

// WithPacketTrace 在 debug 级别打印每个数据报的轨迹（cmd/name/msgID/frag/counter/size，不含凭据）。
func WithPacketTrace(enabled bool) Option {
	return func(o *options) error {
		o.packetTrace = enabled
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

// WithMaxDatagram 设置单个数据报的最大字节数（包含 30 字节包头与 16 字节 AEAD tag；bootstrap 包另加 8 字节盐）。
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

// WithQueueFullPolicy 设置收包任务队列满时的策略（PERF-01）：QueueFullDrop（默认，丢弃并计数）
// 或 QueueFullBlock（阻塞读循环等待空位，强背压、不丢包）。
func WithQueueFullPolicy(policy QueueFullPolicy) Option {
	return func(o *options) error {
		if policy != QueueFullDrop && policy != QueueFullBlock {
			return fmt.Errorf("%w: 未知 queueFullPolicy %d", ErrInvalidArgument, policy)
		}
		o.queueFullPolicy = policy
		return nil
	}
}

// WithBacklogFsync 设置积压落盘是否每批 fsync（PERF-05；默认 true）。
// 关闭可提升落盘吞吐，但进程/机器崩溃时可能丢最后一批未刷盘数据。
func WithBacklogFsync(enabled bool) Option {
	return func(o *options) error {
		o.backlogFsync = enabled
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

// WithDrainInterval 设置客户端的积压补发节奏（默认 50ms；越小恢复越快、唤醒越频繁）。
func WithDrainInterval(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: drainInterval 必须 > 0", ErrInvalidArgument)
		}
		o.drainInterval = d
		return nil
	}
}

// WithInsecureDefaults 显式允许使用默认连接码/密钥（仅限开发与测试；生产环境应配置
// WithConnectCode + WithSecret，否则构造返回 ErrInsecureDefaults）。
func WithInsecureDefaults(allow bool) Option {
	return func(o *options) error {
		o.allowInsecureDefaults = allow
		return nil
	}
}

// WithServerName 设置客户端期望的服务端名称（SEC-06 双向认证）：非空时客户端会校验
// 握手应答中的服务端名称，不一致则拒绝该应答。
func WithServerName(name string) Option {
	return func(o *options) error {
		if name == "" {
			return fmt.Errorf("%w: server name 不能为空", ErrInvalidArgument)
		}
		if len(name) > maxNameLen {
			return fmt.Errorf("%w: server name 最长 %d 字节，实际 %d", ErrInvalidName, maxNameLen, len(name))
		}
		if strings.ContainsRune(name, '@') {
			return fmt.Errorf("%w: server name 不能包含 '@'", ErrInvalidName)
		}
		o.expectedServerName = name
		return nil
	}
}

// WithIPAllowList 设置服务端 IP 白名单（精确 IP 或 CIDR，v4/v6）；非空时只允许匹配的来源 IP。
func WithIPAllowList(list []string) Option {
	return func(o *options) error {
		o.ipAllowList = append([]string(nil), list...)
		return nil
	}
}

// WithIPDenyList 设置服务端 IP 黑名单（优先于白名单）。
func WithIPDenyList(list []string) Option {
	return func(o *options) error {
		o.ipDenyList = append([]string(nil), list...)
		return nil
	}
}

// WithNameAllowList 设置服务端客户端名称白名单（精确匹配，空表示不限制）。
func WithNameAllowList(list []string) Option {
	return func(o *options) error {
		o.nameAllowList = append([]string(nil), list...)
		return nil
	}
}

// WithNameDenyList 设置服务端客户端名称黑名单（优先于白名单）。
func WithNameDenyList(list []string) Option {
	return func(o *options) error {
		o.nameDenyList = append([]string(nil), list...)
		return nil
	}
}

// WithRateLimit 设置服务端每 IP 限速（令牌桶）。perSecond<=0 表示关闭（默认关闭）。
func WithRateLimit(perSecond float64, burst int) Option {
	return func(o *options) error {
		if perSecond < 0 {
			return fmt.Errorf("%w: rateLimitPerSecond 不能为负", ErrInvalidArgument)
		}
		if perSecond > 0 && burst < 1 {
			return fmt.Errorf("%w: rateLimitBurst 必须 >= 1", ErrInvalidArgument)
		}
		o.rateLimitPerSecond = perSecond
		o.rateLimitBurst = burst
		return nil
	}
}

// WithRateLimitIdleTTL 设置限速桶空闲回收时长。
func WithRateLimitIdleTTL(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: rateLimitIdleTTL 必须 > 0", ErrInvalidArgument)
		}
		o.rateLimitIdleTTL = d
		return nil
	}
}

func (o *options) usingInsecureDefaults() bool {
	return o.connectCode == defaultConnectCode || o.secret == defaultSecret
}

// 消息会被自动分片，每片仍受 maxDatagram 约束。
func WithMaxMessage(n int) Option {
	return func(o *options) error {
		if n < minMaxMessage || n > maxMaxMessage {
			return fmt.Errorf("%w: maxMessage 必须在 [%d,%d]", ErrInvalidArgument, minMaxMessage, maxMaxMessage)
		}
		o.maxMessage = n
		return nil
	}
}

// WithReassemblyTimeout 设置分片重组超时：超过该时长仍未凑齐的分片组会被回收。
func WithReassemblyTimeout(d time.Duration) Option {
	return func(o *options) error {
		if d <= 0 {
			return fmt.Errorf("%w: reassemblyTimeout 必须 > 0", ErrInvalidArgument)
		}
		o.reassemblyTimeout = d
		return nil
	}
}

// WithMaxAssemblies 设置每个对端同时进行的重组组数上限（1..64）。
func WithMaxAssemblies(n int) Option {
	return func(o *options) error {
		if n < 1 || n > maxAssembliesLimit {
			return fmt.Errorf("%w: maxAssemblies 必须在 [1,%d]", ErrInvalidArgument, maxAssembliesLimit)
		}
		o.maxAssemblies = n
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
	if o.drainInterval < 5*time.Millisecond {
		o.drainInterval = 5 * time.Millisecond
	}
	if o.maxMessage < 1 || o.maxMessage > maxMaxMessage {
		return fmt.Errorf("%w: maxMessage 越界", ErrInvalidArgument)
	}
	o.chunkSize = o.maxDatagram - wireHeaderSize - wireTagSize
	if o.chunkSize < 64 {
		return fmt.Errorf("%w: maxDatagram 太小，单分片不足 64 字节", ErrInvalidArgument)
	}
	o.maxFragments = (o.maxMessage + o.chunkSize - 1) / o.chunkSize
	if o.maxFragments < 1 {
		o.maxFragments = 1
	}
	if o.maxFragments > 65535 {
		return fmt.Errorf("%w: maxMessage/maxDatagram 组合导致分片数超过 uint16", ErrInvalidArgument)
	}
	if o.reassemblyTimeout <= 0 || o.maxAssemblies < 1 {
		return fmt.Errorf("%w: reassembly 参数非法", ErrInvalidArgument)
	}
	if len(o.secret) < minSecretLen {
		return fmt.Errorf("%w: secret 至少 %d 字节", ErrInvalidSecret, minSecretLen)
	}
	if o.rateLimitPerSecond > 0 && o.rateLimitBurst < 1 {
		return fmt.Errorf("%w: rateLimitBurst 必须 >= 1", ErrInvalidArgument)
	}
	if o.logger == nil {
		o.logger = defaultLogger()
	}
	if o.logLevel < LogLevelDebug || o.logLevel > LogLevelError {
		return fmt.Errorf("%w: logLevel 越界", ErrInvalidArgument)
	}
	o.logger = levelFilterLogger{next: o.logger, min: o.logLevel}
	return nil
}
