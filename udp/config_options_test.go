package udp

// config.go 的 Option 全覆盖测试（PLAN.md C14）：
//   - 每个 Option 的合法路径：构造成功并断言 cfg 中固化的生效值；
//   - 每个非法路径：构造返回错误且 errors.Is 命中对应 sentinel；
//   - applyOptions 的自动修正分支（onlineTimeout/scanInterval/queueDepth/
//     backlogBatch/drainInterval/chunkSize/maxFragments/reassembly 等）；
//   - defaultOptions 默认值表（只引用常量，不硬编码魔法数字）。
//
// 约定：
//   - 所有构造统一显式 WithInsecureDefaults(true) + WithLogger(NopLogger())，
//     避免 ErrInsecureDefaults 与默认 stderr 日志干扰断言；不安全默认凭据的
//     反向契约在 TestConfigOption_InsecureDefaultsGuard 单独验证。
//   - 只测 Option 时用 NewServers("127.0.0.1", 0)（绑定随机端口、不 Start，更轻量）；
//     客户端相关 Option（积压/重连/drainInterval/服务端名校验等）用 NewClient。
//   - 所有实例都会 Stop 释放 socket / backlog；不 Start、不 sleep，可 -count=3 稳定重复。
//
// 测试名统一 TestConfigOption_ 前缀，避免与既有 config_test.go 重名。

import (
	"errors"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// cfgoptCtor 选择用服务端还是客户端构造函数来固化配置。
type cfgoptCtor int

const (
	cfgoptOnServers cfgoptCtor = iota
	cfgoptOnClient
)

// cfgoptNewServers 用随机端口构造服务端（不 Start），并注入静默日志与默认凭据许可。
func cfgoptNewServers(opts ...Option) (*Servers, error) {
	base := []Option{WithInsecureDefaults(true), WithLogger(NopLogger())}
	return NewServers("127.0.0.1", 0, append(base, opts...)...)
}

// cfgoptNewClient 构造客户端（不 Start），并注入静默日志与默认凭据许可。
func cfgoptNewClient(opts ...Option) (*Client, error) {
	base := []Option{WithInsecureDefaults(true), WithLogger(NopLogger())}
	return NewClient("127.0.0.1:9", append(base, opts...)...)
}

// cfgoptBuild 按 ctor 构造并返回固化后的 options 副本；失败即 t.Fatalf。
func cfgoptBuild(t *testing.T, ctor cfgoptCtor, opts ...Option) options {
	t.Helper()
	switch ctor {
	case cfgoptOnServers:
		s, err := cfgoptNewServers(opts...)
		if err != nil {
			t.Fatalf("NewServers 应成功，实际返回错误: %v", err)
		}
		t.Cleanup(func() { _ = s.Stop() })
		return s.cfg
	case cfgoptOnClient:
		c, err := cfgoptNewClient(opts...)
		if err != nil {
			t.Fatalf("NewClient 应成功，实际返回错误: %v", err)
		}
		t.Cleanup(func() { _ = c.Stop() })
		return c.cfg
	default:
		t.Fatalf("未知 ctor %d", ctor)
		return options{}
	}
}

// cfgoptBuildErr 按 ctor 构造并返回错误；若意外成功则停止实例避免资源泄漏。
func cfgoptBuildErr(t *testing.T, ctor cfgoptCtor, opts ...Option) error {
	t.Helper()
	switch ctor {
	case cfgoptOnServers:
		s, err := cfgoptNewServers(opts...)
		if err == nil {
			_ = s.Stop()
			t.Fatalf("NewServers 应失败，但构造成功了")
		}
		return err
	case cfgoptOnClient:
		c, err := cfgoptNewClient(opts...)
		if err == nil {
			_ = c.Stop()
			t.Fatalf("NewClient 应失败，但构造成功了")
		}
		return err
	default:
		t.Fatalf("未知 ctor %d", ctor)
		return nil
	}
}

// cfgoptChunkSize 按 config.go 的推导公式计算单分片明文负载上限。
func cfgoptChunkSize(maxDatagram int) int {
	return maxDatagram - wireHeaderSize - wireTagSize
}

// cfgoptMaxFragments 按 config.go 的推导公式计算单条消息最大分片数（下限 1）。
func cfgoptMaxFragments(maxMessage, chunkSize int) int {
	n := (maxMessage + chunkSize - 1) / chunkSize
	if n < 1 {
		n = 1
	}
	return n
}

// TestConfigOption_Defaults 断言 defaultOptions() 的关键字段与 config.go 常量一致。
// 只使用行内常量引用，不硬编码魔法数字；chunkSize/maxFragments 是派生字段，
// defaultOptions 本身不填，由 applyOptions 计算，故此处不断言。
func TestConfigOption_Defaults(t *testing.T) {
	o := defaultOptions()

	cases := []struct {
		name string
		got  any
		want any
	}{
		{"name", o.name, ""},
		{"connectCode", o.connectCode, defaultConnectCode},
		{"secret", o.secret, defaultSecret},
		{"maxDatagram", o.maxDatagram, defaultMaxDatagram},
		{"compression", o.compression, true},
		{"workers(0=自动)", o.workers, 0},
		{"queueDepth", o.queueDepth, defaultQueueDepth},
		{"queueFullPolicy", o.queueFullPolicy, QueueFullDrop},
		{"logger(nil=默认stderr)", o.logger, nil},
		{"logLevel", o.logLevel, LogLevelInfo},
		{"packetTrace", o.packetTrace, false},
		{"heartbeat", o.heartbeat, defaultHeartbeat},
		{"onlineTimeout", o.onlineTimeout, defaultOnlineTimeout},
		{"scanInterval", o.scanInterval, defaultScanInterval},
		{"getTimeout", o.getTimeout, defaultGetTimeout},
		{"noticeMax", o.noticeMax, defaultNoticeMaxRetry},
		{"noticeRetry", o.noticeRetry, defaultNoticeRetryPeriod},
		{"backlogDir", o.backlogDir, ""},
		{"backlogMemMax", o.backlogMemMax, defaultBacklogMemMax},
		{"backlogBatch", o.backlogBatch, defaultBacklogBatch},
		{"backlogFileMax(0=不限)", o.backlogFileMax, int64(0)},
		{"backlogFsync", o.backlogFsync, true},
		{"reconnectMin", o.reconnectMin, defaultReconnectMin},
		{"reconnectMax", o.reconnectMax, defaultReconnectMax},
		{"idNode(-1=自动)", o.idNode, int64(-1)},
		{"drainInterval", o.drainInterval, defaultDrainInterval},
		{"maxMessage", o.maxMessage, defaultMaxMessage},
		{"reassemblyTimeout", o.reassemblyTimeout, defaultReassemblyTimeout},
		{"maxAssemblies", o.maxAssemblies, defaultMaxAssemblies},
		{"allowInsecureDefaults", o.allowInsecureDefaults, false},
		{"expectedServerName", o.expectedServerName, ""},
		{"rateLimitPerSecond(0=关闭)", o.rateLimitPerSecond, float64(0)},
		{"rateLimitBurst", o.rateLimitBurst, 0},
		{"rateLimitIdleTTL", o.rateLimitIdleTTL, defaultRateLimitIdleTTL},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Fatalf("%s = %#v，期望 %#v", tc.name, tc.got, tc.want)
			}
		})
	}

	// 列表字段默认为 nil（表示不限制）。
	if o.ipAllowList != nil || o.ipDenyList != nil || o.nameAllowList != nil || o.nameDenyList != nil {
		t.Fatalf("默认 ACL/名单应为 nil，实际 allow=%v deny=%v nameAllow=%v nameDeny=%v",
			o.ipAllowList, o.ipDenyList, o.nameAllowList, o.nameDenyList)
	}

	// 默认值之间必须自洽（文档约束：onlineTimeout >= 2×heartbeat）。
	if defaultOnlineTimeout < defaultHeartbeat*2 {
		t.Fatalf("defaultOnlineTimeout(%v) 必须 >= 2×defaultHeartbeat(%v)", defaultOnlineTimeout, defaultHeartbeat)
	}
	// 取值范围约束：默认值必须落在各自 Option 的合法区间内。
	if defaultMaxDatagram < minMaxDatagram || defaultMaxDatagram > maxMaxDatagram {
		t.Fatalf("defaultMaxDatagram=%d 超出 [%d,%d]", defaultMaxDatagram, minMaxDatagram, maxMaxDatagram)
	}
	if defaultMaxMessage < minMaxMessage || defaultMaxMessage > maxMaxMessage {
		t.Fatalf("defaultMaxMessage=%d 超出 [%d,%d]", defaultMaxMessage, minMaxMessage, maxMaxMessage)
	}
	if defaultMaxAssemblies < 1 || defaultMaxAssemblies > maxAssembliesLimit {
		t.Fatalf("defaultMaxAssemblies=%d 超出 [1,%d]", defaultMaxAssemblies, maxAssembliesLimit)
	}
	if defaultMaxDatagram-wireHeaderSize-wireTagSize < 64 {
		t.Fatalf("默认 maxDatagram 推导出的 chunkSize 不足 64 字节")
	}
}

// TestConfigOption_ValidPaths 表驱动覆盖每个 Option 的合法路径：构造必须成功，
// 且断言的 cfg 字段等于传入值（或 applyOptions 的自动修正结果）。
func TestConfigOption_ValidPaths(t *testing.T) {
	backlogDir := t.TempDir()

	cases := []struct {
		name  string
		ctor  cfgoptCtor
		opts  []Option
		check func(t *testing.T, cfg options)
	}{
		{
			name: "WithName合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithName("srv01")},
			check: func(t *testing.T, cfg options) {
				if cfg.name != "srv01" {
					t.Fatalf("name = %q，期望 srv01", cfg.name)
				}
			},
		},
		{
			name: "WithName合法边界最大长度",
			ctor: cfgoptOnClient,
			opts: []Option{WithName(strings.Repeat("x", maxNameLen))},
			check: func(t *testing.T, cfg options) {
				if cfg.name != strings.Repeat("x", maxNameLen) {
					t.Fatalf("name = %q，期望 %d 字节名称", cfg.name, maxNameLen)
				}
			},
		},
		{
			name: "WithConnectCode合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithConnectCode("cfgopt-code")},
			check: func(t *testing.T, cfg options) {
				if cfg.connectCode != "cfgopt-code" {
					t.Fatalf("connectCode = %q，期望 cfgopt-code", cfg.connectCode)
				}
			},
		},
		{
			name: "WithSecret合法边界最小长度",
			ctor: cfgoptOnClient,
			opts: []Option{WithSecret(strings.Repeat("s", minSecretLen))},
			check: func(t *testing.T, cfg options) {
				if cfg.secret != strings.Repeat("s", minSecretLen) {
					t.Fatalf("secret 未生效")
				}
			},
		},
		{
			name: "WithLogLevel合法debug",
			ctor: cfgoptOnServers,
			opts: []Option{WithLogLevel(LogLevelDebug)},
			check: func(t *testing.T, cfg options) {
				if cfg.logLevel != LogLevelDebug {
					t.Fatalf("logLevel = %v，期望 debug", cfg.logLevel)
				}
			},
		},
		{
			name: "WithLogLevel合法error",
			ctor: cfgoptOnServers,
			opts: []Option{WithLogLevel(LogLevelError)},
			check: func(t *testing.T, cfg options) {
				if cfg.logLevel != LogLevelError {
					t.Fatalf("logLevel = %v，期望 error", cfg.logLevel)
				}
			},
		},
		{
			name: "WithPacketTrace开启",
			ctor: cfgoptOnClient,
			opts: []Option{WithPacketTrace(true)},
			check: func(t *testing.T, cfg options) {
				if !cfg.packetTrace {
					t.Fatal("packetTrace 应为 true")
				}
			},
		},
		{
			name: "WithPacketTrace关闭",
			ctor: cfgoptOnClient,
			opts: []Option{WithPacketTrace(false)},
			check: func(t *testing.T, cfg options) {
				if cfg.packetTrace {
					t.Fatal("packetTrace 应为 false")
				}
			},
		},
		{
			name: "WithMaxDatagram合法下限",
			ctor: cfgoptOnServers,
			opts: []Option{WithMaxDatagram(minMaxDatagram)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxDatagram != minMaxDatagram {
					t.Fatalf("maxDatagram = %d，期望 %d", cfg.maxDatagram, minMaxDatagram)
				}
				if want := cfgoptChunkSize(minMaxDatagram); cfg.chunkSize != want {
					t.Fatalf("chunkSize = %d，期望 %d", cfg.chunkSize, want)
				}
			},
		},
		{
			name: "WithMaxDatagram合法上限",
			ctor: cfgoptOnServers,
			opts: []Option{WithMaxDatagram(maxMaxDatagram)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxDatagram != maxMaxDatagram {
					t.Fatalf("maxDatagram = %d，期望 %d", cfg.maxDatagram, maxMaxDatagram)
				}
			},
		},
		{
			name: "WithCompression关闭",
			ctor: cfgoptOnClient,
			opts: []Option{WithCompression(false)},
			check: func(t *testing.T, cfg options) {
				if cfg.compression {
					t.Fatal("compression 应为 false")
				}
			},
		},
		{
			name: "WithCompression开启",
			ctor: cfgoptOnClient,
			opts: []Option{WithCompression(true)},
			check: func(t *testing.T, cfg options) {
				if !cfg.compression {
					t.Fatal("compression 应为 true")
				}
			},
		},
		{
			name: "WithWorkers合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithWorkers(4)},
			check: func(t *testing.T, cfg options) {
				if cfg.workers != 4 {
					t.Fatalf("workers = %d，期望 4", cfg.workers)
				}
			},
		},
		{
			name: "WithQueueDepth合法边界",
			ctor: cfgoptOnServers,
			// queueDepth 下限是 16；同时固定 workers 避免自动 worker 数把 16 放大。
			opts: []Option{WithWorkers(4), WithQueueDepth(16)},
			check: func(t *testing.T, cfg options) {
				if cfg.queueDepth != 16 {
					t.Fatalf("queueDepth = %d，期望 16", cfg.queueDepth)
				}
			},
		},
		{
			name: "WithHeartbeat合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithHeartbeat(2 * time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.heartbeat != 2*time.Second {
					t.Fatalf("heartbeat = %v，期望 2s", cfg.heartbeat)
				}
			},
		},
		{
			name: "WithOnlineTimeout合法",
			ctor: cfgoptOnServers,
			// 20s >= 2×默认心跳 5s，不会被 applyOptions 放大。
			opts: []Option{WithOnlineTimeout(20 * time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.onlineTimeout != 20*time.Second {
					t.Fatalf("onlineTimeout = %v，期望 20s", cfg.onlineTimeout)
				}
			},
		},
		{
			name: "WithScanInterval合法",
			ctor: cfgoptOnServers,
			// 1s <= 默认 onlineTimeout(12s)/2，不会被 applyOptions 降低。
			opts: []Option{WithScanInterval(time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.scanInterval != time.Second {
					t.Fatalf("scanInterval = %v，期望 1s", cfg.scanInterval)
				}
			},
		},
		{
			name: "WithGetTimeout合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithGetTimeout(2 * time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.getTimeout != 2*time.Second {
					t.Fatalf("getTimeout = %v，期望 2s", cfg.getTimeout)
				}
			},
		},
		{
			name: "WithNoticeRetry合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithNoticeRetry(5, 300*time.Millisecond)},
			check: func(t *testing.T, cfg options) {
				if cfg.noticeMax != 5 || cfg.noticeRetry != 300*time.Millisecond {
					t.Fatalf("noticeMax=%d noticeRetry=%v，期望 5 / 300ms", cfg.noticeMax, cfg.noticeRetry)
				}
			},
		},
		{
			name: "WithBacklogDir合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogDir(backlogDir)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogDir != backlogDir {
					t.Fatalf("backlogDir = %q，期望 %q", cfg.backlogDir, backlogDir)
				}
			},
		},
		{
			name: "WithBacklogMemMax合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogMemMax(500)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogMemMax != 500 {
					t.Fatalf("backlogMemMax = %d，期望 500", cfg.backlogMemMax)
				}
			},
		},
		{
			name: "WithBacklogBatch合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogBatch(8)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogBatch != 8 {
					t.Fatalf("backlogBatch = %d，期望 8", cfg.backlogBatch)
				}
			},
		},
		{
			name: "WithBacklogFileMax合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogFileMax(1 << 20)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogFileMax != 1<<20 {
					t.Fatalf("backlogFileMax = %d，期望 %d", cfg.backlogFileMax, int64(1<<20))
				}
			},
		},
		{
			name: "WithBacklogFileMax零表示不限",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogFileMax(0)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogFileMax != 0 {
					t.Fatalf("backlogFileMax = %d，期望 0", cfg.backlogFileMax)
				}
			},
		},
		{
			name: "WithQueueFullPolicy合法block",
			ctor: cfgoptOnServers,
			opts: []Option{WithQueueFullPolicy(QueueFullBlock)},
			check: func(t *testing.T, cfg options) {
				if cfg.queueFullPolicy != QueueFullBlock {
					t.Fatalf("queueFullPolicy = %v，期望 block", cfg.queueFullPolicy)
				}
			},
		},
		{
			name: "WithQueueFullPolicy合法drop",
			ctor: cfgoptOnServers,
			opts: []Option{WithQueueFullPolicy(QueueFullDrop)},
			check: func(t *testing.T, cfg options) {
				if cfg.queueFullPolicy != QueueFullDrop {
					t.Fatalf("queueFullPolicy = %v，期望 drop", cfg.queueFullPolicy)
				}
			},
		},
		{
			name: "WithBacklogFsync关闭",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogFsync(false)},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogFsync {
					t.Fatal("backlogFsync 应为 false")
				}
			},
		},
		{
			name: "WithBacklogFsync开启",
			ctor: cfgoptOnClient,
			opts: []Option{WithBacklogFsync(true)},
			check: func(t *testing.T, cfg options) {
				if !cfg.backlogFsync {
					t.Fatal("backlogFsync 应为 true")
				}
			},
		},
		{
			name: "WithReconnectBackoff合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithReconnectBackoff(time.Second, 5*time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.reconnectMin != time.Second || cfg.reconnectMax != 5*time.Second {
					t.Fatalf("reconnect=[%v,%v]，期望 [1s,5s]", cfg.reconnectMin, cfg.reconnectMax)
				}
			},
		},
		{
			name: "WithIDNode合法零",
			ctor: cfgoptOnServers,
			opts: []Option{WithIDNode(0)},
			check: func(t *testing.T, cfg options) {
				if cfg.idNode != 0 {
					t.Fatalf("idNode = %d，期望 0", cfg.idNode)
				}
			},
		},
		{
			name: "WithIDNode合法上限",
			ctor: cfgoptOnClient,
			opts: []Option{WithIDNode(1023)},
			check: func(t *testing.T, cfg options) {
				if cfg.idNode != 1023 {
					t.Fatalf("idNode = %d，期望 1023", cfg.idNode)
				}
			},
		},
		{
			name: "WithDrainInterval合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithDrainInterval(50 * time.Millisecond)},
			check: func(t *testing.T, cfg options) {
				if cfg.drainInterval != 50*time.Millisecond {
					t.Fatalf("drainInterval = %v，期望 50ms", cfg.drainInterval)
				}
			},
		},
		{
			name: "WithDrainInterval合法边界5ms",
			ctor: cfgoptOnClient,
			opts: []Option{WithDrainInterval(5 * time.Millisecond)},
			check: func(t *testing.T, cfg options) {
				if cfg.drainInterval != 5*time.Millisecond {
					t.Fatalf("drainInterval = %v，期望 5ms（== 下限不应被改动）", cfg.drainInterval)
				}
			},
		},
		{
			name: "WithInsecureDefaults显式关闭且凭据齐全",
			ctor: cfgoptOnServers,
			opts: []Option{WithConnectCode("cfgopt-code"), WithSecret(testSecret), WithInsecureDefaults(false)},
			check: func(t *testing.T, cfg options) {
				if cfg.allowInsecureDefaults {
					t.Fatal("allowInsecureDefaults 应为 false")
				}
				if cfg.usingInsecureDefaults() {
					t.Fatal("显式配置连接码与密钥后 usingInsecureDefaults 应为 false")
				}
			},
		},
		{
			name: "WithServerName合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithServerName("peer")},
			check: func(t *testing.T, cfg options) {
				if cfg.expectedServerName != "peer" {
					t.Fatalf("expectedServerName = %q，期望 peer", cfg.expectedServerName)
				}
			},
		},
		{
			name: "WithIPAllowList合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithIPAllowList([]string{"10.0.0.0/8", "192.168.1.7"})},
			check: func(t *testing.T, cfg options) {
				if want := []string{"10.0.0.0/8", "192.168.1.7"}; !reflect.DeepEqual(cfg.ipAllowList, want) {
					t.Fatalf("ipAllowList = %v，期望 %v", cfg.ipAllowList, want)
				}
			},
		},
		{
			name: "WithIPDenyList合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithIPDenyList([]string{"203.0.113.0/24", "::1"})},
			check: func(t *testing.T, cfg options) {
				if want := []string{"203.0.113.0/24", "::1"}; !reflect.DeepEqual(cfg.ipDenyList, want) {
					t.Fatalf("ipDenyList = %v，期望 %v", cfg.ipDenyList, want)
				}
			},
		},
		{
			name: "WithNameAllowList合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithNameAllowList([]string{"alpha", "beta"})},
			check: func(t *testing.T, cfg options) {
				if want := []string{"alpha", "beta"}; !reflect.DeepEqual(cfg.nameAllowList, want) {
					t.Fatalf("nameAllowList = %v，期望 %v", cfg.nameAllowList, want)
				}
			},
		},
		{
			name: "WithNameDenyList合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithNameDenyList([]string{"bad"})},
			check: func(t *testing.T, cfg options) {
				if want := []string{"bad"}; !reflect.DeepEqual(cfg.nameDenyList, want) {
					t.Fatalf("nameDenyList = %v，期望 %v", cfg.nameDenyList, want)
				}
			},
		},
		{
			name: "WithRateLimit启用",
			ctor: cfgoptOnServers,
			opts: []Option{WithRateLimit(10.5, 20)},
			check: func(t *testing.T, cfg options) {
				if cfg.rateLimitPerSecond != 10.5 || cfg.rateLimitBurst != 20 {
					t.Fatalf("rateLimit = [%v,%d]，期望 [10.5,20]", cfg.rateLimitPerSecond, cfg.rateLimitBurst)
				}
			},
		},
		{
			name: "WithRateLimit零表示关闭",
			ctor: cfgoptOnServers,
			opts: []Option{WithRateLimit(0, 0)},
			check: func(t *testing.T, cfg options) {
				if cfg.rateLimitPerSecond != 0 || cfg.rateLimitBurst != 0 {
					t.Fatalf("rateLimit = [%v,%d]，期望关闭", cfg.rateLimitPerSecond, cfg.rateLimitBurst)
				}
			},
		},
		{
			name: "WithRateLimitIdleTTL合法",
			ctor: cfgoptOnServers,
			opts: []Option{WithRateLimit(2, 3), WithRateLimitIdleTTL(2 * time.Minute)},
			check: func(t *testing.T, cfg options) {
				if cfg.rateLimitIdleTTL != 2*time.Minute {
					t.Fatalf("rateLimitIdleTTL = %v，期望 2m", cfg.rateLimitIdleTTL)
				}
			},
		},
		{
			name: "WithMaxMessage合法下限",
			ctor: cfgoptOnServers,
			opts: []Option{WithMaxMessage(minMaxMessage)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxMessage != minMaxMessage {
					t.Fatalf("maxMessage = %d，期望 %d", cfg.maxMessage, minMaxMessage)
				}
			},
		},
		{
			name: "WithMaxMessage合法上限",
			ctor: cfgoptOnClient,
			opts: []Option{WithMaxMessage(maxMaxMessage)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxMessage != maxMaxMessage {
					t.Fatalf("maxMessage = %d，期望 %d", cfg.maxMessage, maxMaxMessage)
				}
				// 上限组合下分片数仍远低于 uint16 上限（该报错分支不可达，见
				// TestConfigOption_ApplyOptionsUnreachableBranches）。
				if want := cfgoptMaxFragments(maxMaxMessage, cfgoptChunkSize(defaultMaxDatagram)); cfg.maxFragments != want {
					t.Fatalf("maxFragments = %d，期望 %d", cfg.maxFragments, want)
				}
			},
		},
		{
			name: "WithReassemblyTimeout合法",
			ctor: cfgoptOnClient,
			opts: []Option{WithReassemblyTimeout(2 * time.Second)},
			check: func(t *testing.T, cfg options) {
				if cfg.reassemblyTimeout != 2*time.Second {
					t.Fatalf("reassemblyTimeout = %v，期望 2s", cfg.reassemblyTimeout)
				}
			},
		},
		{
			name: "WithMaxAssemblies合法下限",
			ctor: cfgoptOnClient,
			opts: []Option{WithMaxAssemblies(1)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxAssemblies != 1 {
					t.Fatalf("maxAssemblies = %d，期望 1", cfg.maxAssemblies)
				}
			},
		},
		{
			name: "WithMaxAssemblies合法上限",
			ctor: cfgoptOnClient,
			opts: []Option{WithMaxAssemblies(maxAssembliesLimit)},
			check: func(t *testing.T, cfg options) {
				if cfg.maxAssemblies != maxAssembliesLimit {
					t.Fatalf("maxAssemblies = %d，期望 %d", cfg.maxAssemblies, maxAssembliesLimit)
				}
			},
		},
		{
			name: "客户端接受服务端专用选项且不做服务端修正",
			ctor: cfgoptOnClient,
			// 只对一端有意义的选项对另一端不报错（config.go 顶部注释的约定）。
			opts: []Option{
				WithOnlineTimeout(10 * time.Second),
				WithScanInterval(6 * time.Second),
				WithIPAllowList([]string{"10.0.0.0/8"}),
				WithRateLimit(5, 5),
			},
			check: func(t *testing.T, cfg options) {
				// 客户端不做「onlineTimeout 放大 / scanInterval 降半」的服务端修正。
				if cfg.onlineTimeout != 10*time.Second {
					t.Fatalf("客户端 onlineTimeout = %v，不应被放大为 2.5×heartbeat", cfg.onlineTimeout)
				}
				if cfg.scanInterval != 6*time.Second {
					t.Fatalf("客户端 scanInterval = %v，不应被降为 onlineTimeout/2", cfg.scanInterval)
				}
			},
		},
		{
			name: "服务端接受客户端专用选项",
			ctor: cfgoptOnServers,
			opts: []Option{
				WithBacklogDir(backlogDir),
				WithBacklogBatch(4),
				WithDrainInterval(20 * time.Millisecond),
				WithReconnectBackoff(time.Second, 2*time.Second),
				WithServerName("peer"),
			},
			check: func(t *testing.T, cfg options) {
				if cfg.backlogDir != backlogDir || cfg.backlogBatch != 4 {
					t.Fatalf("backlog 选项未固化: dir=%q batch=%d", cfg.backlogDir, cfg.backlogBatch)
				}
				if cfg.drainInterval != 20*time.Millisecond {
					t.Fatalf("drainInterval = %v，期望 20ms", cfg.drainInterval)
				}
				if cfg.expectedServerName != "peer" {
					t.Fatalf("expectedServerName = %q，期望 peer", cfg.expectedServerName)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cfgoptBuild(t, tc.ctor, tc.opts...)
			tc.check(t, cfg)
		})
	}
}

// TestConfigOption_InvalidPaths 表驱动覆盖每个 Option 的每个非法分支：
// 构造必须返回错误，且 errors.Is 命中对应 sentinel。
func TestConfigOption_InvalidPaths(t *testing.T) {
	cases := []struct {
		name string
		ctor cfgoptCtor
		opts []Option
		want error
	}{
		{"WithName超长", cfgoptOnServers, []Option{WithName(strings.Repeat("x", maxNameLen+1))}, ErrInvalidName},
		{"WithName含@", cfgoptOnServers, []Option{WithName("a@b")}, ErrInvalidName},
		{"WithConnectCode为空", cfgoptOnServers, []Option{WithConnectCode("")}, ErrInvalidConnectCode},
		{"WithSecret过短", cfgoptOnClient, []Option{WithSecret(strings.Repeat("s", minSecretLen-1))}, ErrInvalidSecret},
		{"WithLogLevel过低", cfgoptOnServers, []Option{WithLogLevel(LogLevel(-1))}, ErrInvalidArgument},
		{"WithLogLevel过高", cfgoptOnServers, []Option{WithLogLevel(LogLevel(99))}, ErrInvalidArgument},
		{"WithLogger为nil", cfgoptOnServers, []Option{WithLogger(nil)}, ErrInvalidArgument},
		{"WithMaxDatagram过小", cfgoptOnServers, []Option{WithMaxDatagram(minMaxDatagram - 1)}, ErrInvalidArgument},
		{"WithMaxDatagram过大", cfgoptOnClient, []Option{WithMaxDatagram(maxMaxDatagram + 1)}, ErrInvalidArgument},
		{"WithWorkers为零", cfgoptOnServers, []Option{WithWorkers(0)}, ErrInvalidArgument},
		{"WithWorkers为负", cfgoptOnServers, []Option{WithWorkers(-1)}, ErrInvalidArgument},
		{"WithQueueDepth过小", cfgoptOnServers, []Option{WithQueueDepth(15)}, ErrInvalidArgument},
		{"WithHeartbeat为零", cfgoptOnClient, []Option{WithHeartbeat(0)}, ErrInvalidArgument},
		{"WithHeartbeat为负", cfgoptOnClient, []Option{WithHeartbeat(-time.Second)}, ErrInvalidArgument},
		{"WithOnlineTimeout为零", cfgoptOnServers, []Option{WithOnlineTimeout(0)}, ErrInvalidArgument},
		{"WithOnlineTimeout为负", cfgoptOnServers, []Option{WithOnlineTimeout(-time.Second)}, ErrInvalidArgument},
		{"WithScanInterval为零", cfgoptOnServers, []Option{WithScanInterval(0)}, ErrInvalidArgument},
		{"WithScanInterval为负", cfgoptOnServers, []Option{WithScanInterval(-time.Second)}, ErrInvalidArgument},
		{"WithGetTimeout为零", cfgoptOnClient, []Option{WithGetTimeout(0)}, ErrInvalidArgument},
		{"WithGetTimeout为负", cfgoptOnClient, []Option{WithGetTimeout(-time.Second)}, ErrInvalidArgument},
		{"WithNoticeRetry次数为零", cfgoptOnClient, []Option{WithNoticeRetry(0, time.Second)}, ErrInvalidArgument},
		{"WithNoticeRetry间隔为零", cfgoptOnClient, []Option{WithNoticeRetry(1, 0)}, ErrInvalidArgument},
		{"WithBacklogMemMax为零", cfgoptOnClient, []Option{WithBacklogMemMax(0)}, ErrInvalidArgument},
		{"WithBacklogMemMax为负", cfgoptOnClient, []Option{WithBacklogMemMax(-1)}, ErrInvalidArgument},
		{"WithBacklogBatch为零", cfgoptOnClient, []Option{WithBacklogBatch(0)}, ErrInvalidArgument},
		{"WithBacklogBatch为负", cfgoptOnClient, []Option{WithBacklogBatch(-1)}, ErrInvalidArgument},
		{"WithQueueFullPolicy未知值", cfgoptOnServers, []Option{WithQueueFullPolicy(QueueFullPolicy(99))}, ErrInvalidArgument},
		{"WithQueueFullPolicy为负", cfgoptOnServers, []Option{WithQueueFullPolicy(QueueFullPolicy(-1))}, ErrInvalidArgument},
		{"WithBacklogFileMax为负", cfgoptOnClient, []Option{WithBacklogFileMax(-1)}, ErrInvalidArgument},
		{"WithReconnectBackoff下限为零", cfgoptOnClient, []Option{WithReconnectBackoff(0, time.Second)}, ErrInvalidArgument},
		{"WithReconnectBackoff上限小于下限", cfgoptOnClient, []Option{WithReconnectBackoff(time.Second, 500*time.Millisecond)}, ErrInvalidArgument},
		{"WithIDNode为负", cfgoptOnServers, []Option{WithIDNode(-1)}, ErrInvalidArgument},
		{"WithIDNode越界", cfgoptOnClient, []Option{WithIDNode(1024)}, ErrInvalidArgument},
		{"WithDrainInterval为零", cfgoptOnClient, []Option{WithDrainInterval(0)}, ErrInvalidArgument},
		{"WithDrainInterval为负", cfgoptOnClient, []Option{WithDrainInterval(-time.Millisecond)}, ErrInvalidArgument},
		{"WithServerName为空", cfgoptOnClient, []Option{WithServerName("")}, ErrInvalidArgument},
		{"WithServerName超长", cfgoptOnClient, []Option{WithServerName(strings.Repeat("x", maxNameLen+1))}, ErrInvalidName},
		{"WithServerName含@", cfgoptOnClient, []Option{WithServerName("a@b")}, ErrInvalidName},
		{"WithRateLimit速率为负", cfgoptOnServers, []Option{WithRateLimit(-1, 1)}, ErrInvalidArgument},
		{"WithRateLimit桶为零", cfgoptOnServers, []Option{WithRateLimit(1, 0)}, ErrInvalidArgument},
		{"WithRateLimitIdleTTL为零", cfgoptOnServers, []Option{WithRateLimitIdleTTL(0)}, ErrInvalidArgument},
		{"WithRateLimitIdleTTL为负", cfgoptOnServers, []Option{WithRateLimitIdleTTL(-time.Second)}, ErrInvalidArgument},
		{"WithMaxMessage过小", cfgoptOnServers, []Option{WithMaxMessage(minMaxMessage - 1)}, ErrInvalidArgument},
		{"WithMaxMessage为零", cfgoptOnClient, []Option{WithMaxMessage(0)}, ErrInvalidArgument},
		{"WithMaxMessage过大", cfgoptOnClient, []Option{WithMaxMessage(maxMaxMessage + 1)}, ErrInvalidArgument},
		{"WithReassemblyTimeout为零", cfgoptOnClient, []Option{WithReassemblyTimeout(0)}, ErrInvalidArgument},
		{"WithReassemblyTimeout为负", cfgoptOnClient, []Option{WithReassemblyTimeout(-time.Second)}, ErrInvalidArgument},
		{"WithMaxAssemblies为零", cfgoptOnClient, []Option{WithMaxAssemblies(0)}, ErrInvalidArgument},
		{"WithMaxAssemblies越界", cfgoptOnClient, []Option{WithMaxAssemblies(maxAssembliesLimit + 1)}, ErrInvalidArgument},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := cfgoptBuildErr(t, tc.ctor, tc.opts...)
			if !errors.Is(err, tc.want) {
				t.Fatalf("错误 = %v，期望 errors.Is(err, %v)", err, tc.want)
			}
		})
	}

	// 非法值时错误信息不能泄漏凭据（SEC-02/C15）：选一个包含 secret 的场景验证。
	err := cfgoptBuildErr(t, cfgoptOnClient, WithSecret(strings.Repeat("s", minSecretLen-1)))
	if strings.Contains(err.Error(), strings.Repeat("s", minSecretLen-1)) {
		t.Fatalf("错误信息泄漏了密钥内容: %v", err)
	}
}

// TestConfigOption_InsecureDefaultsGuard 验证 ErrInsecureDefaults 的反向契约：
// 使用默认连接码/密钥且未显式 WithInsecureDefaults(true) 时必须构造失败。
// 这里故意不用 cfgoptNew*（它们会无条件注入 WithInsecureDefaults(true)）。
func TestConfigOption_InsecureDefaultsGuard(t *testing.T) {
	assertInsecure := func(t *testing.T, err error) {
		t.Helper()
		if !errors.Is(err, ErrInsecureDefaults) {
			t.Fatalf("期望 ErrInsecureDefaults，实际 %v", err)
		}
	}

	if _, err := NewServers("127.0.0.1", 0); err != nil {
		assertInsecure(t, err)
	} else {
		t.Fatal("服务端默认凭据未显式允许应失败")
	}

	if _, err := NewClient("127.0.0.1:9"); err != nil {
		assertInsecure(t, err)
	} else {
		t.Fatal("客户端默认凭据未显式允许应失败")
	}

	if _, err := NewServers("127.0.0.1", 0, WithConnectCode("cfgopt-code")); err != nil {
		assertInsecure(t, err)
	} else {
		t.Fatal("仅显式连接码、密钥仍为默认值时应失败")
	}

	if _, err := NewClient("127.0.0.1:9", WithSecret(testSecret)); err != nil {
		assertInsecure(t, err)
	} else {
		t.Fatal("仅显式密钥、连接码仍为默认值时应失败")
	}

	// 双端凭据都显式配置后，无需 WithInsecureDefaults(true) 也能构造成功。
	c, err := NewClient("127.0.0.1:9", WithConnectCode("cfgopt-code"), WithSecret(testSecret),
		WithInsecureDefaults(false), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("显式凭据齐全时应构造成功: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	if c.cfg.allowInsecureDefaults {
		t.Fatal("allowInsecureDefaults 应为 false")
	}
}

// TestConfigOption_WithLogger 单独验证 WithLogger 的效果与 applyOptions 的日志包装：
// 注入的 Logger 会被 levelFilterLogger 按 logLevel 过滤；未注入则补默认 logger。
func TestConfigOption_WithLogger(t *testing.T) {
	// 合法：注入 NopLogger（构造期间静默，无 stderr 噪声）。
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Stop() })

	lf, ok := c.cfg.logger.(levelFilterLogger)
	if !ok {
		t.Fatalf("cfg.logger 应为 levelFilterLogger，实际 %T", c.cfg.logger)
	}
	if _, ok := lf.next.(nopLogger); !ok {
		t.Fatalf("levelFilterLogger.next 应为注入的 NopLogger，实际 %T", lf.next)
	}
	if lf.min != c.cfg.logLevel {
		t.Fatalf("过滤级别 = %v，期望与 cfg.logLevel(%v) 一致", lf.min, c.cfg.logLevel)
	}

	// 未注入：applyOptions 必须补默认 logger 并套级别过滤（直接调用避免 stderr 输出）。
	o := defaultOptions()
	if err := applyOptions(nil, &o, false); err != nil {
		t.Fatalf("默认配置 applyOptions 应成功: %v", err)
	}
	lf = o.logger.(levelFilterLogger)
	if lf.next == nil {
		t.Fatal("applyOptions 应为 nil logger 补默认实现")
	}
	if _, ok := lf.next.(*textLogger); !ok {
		t.Fatalf("默认 logger 应为 *textLogger，实际 %T", lf.next)
	}
}

// TestConfigOption_ApplyOptionsAutoFixes 覆盖 applyOptions 的自动修正分支
// （服务端时间参数修正、worker/队列/积压/补发节奏、分片推导、端别差异）。
func TestConfigOption_ApplyOptionsAutoFixes(t *testing.T) {
	t.Run("服务端按心跳放大onlineTimeout", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers, WithHeartbeat(10*time.Second))
		want := cfg.heartbeat*2 + cfg.heartbeat/2
		if cfg.onlineTimeout != want {
			t.Fatalf("onlineTimeout = %v，期望放大到 2.5×heartbeat=%v", cfg.onlineTimeout, want)
		}
		if cfg.scanInterval != defaultScanInterval {
			t.Fatalf("scanInterval = %v，未超上限不应被改动", cfg.scanInterval)
		}
	})

	t.Run("服务端显式onlineTimeout满足下界不被放大", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers, WithHeartbeat(time.Second), WithOnlineTimeout(2*time.Second))
		if cfg.onlineTimeout != 2*time.Second {
			t.Fatalf("onlineTimeout = %v，期望保持 2s（恰好等于 2×heartbeat）", cfg.onlineTimeout)
		}
		// scanInterval 默认 2s > onlineTimeout/2=1s，应被降低。
		if want := cfg.onlineTimeout / 2; cfg.scanInterval != want {
			t.Fatalf("scanInterval = %v，期望 %v", cfg.scanInterval, want)
		}
	})

	t.Run("服务端降低scanInterval", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers, WithOnlineTimeout(10*time.Second), WithScanInterval(9*time.Second))
		if cfg.onlineTimeout != 10*time.Second {
			t.Fatalf("onlineTimeout = %v，期望 10s", cfg.onlineTimeout)
		}
		if want := cfg.onlineTimeout / 2; cfg.scanInterval != want {
			t.Fatalf("scanInterval = %v，期望降低到 onlineTimeout/2=%v", cfg.scanInterval, want)
		}
	})

	t.Run("服务端scanInterval等于半值不降低", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers, WithOnlineTimeout(10*time.Second), WithScanInterval(5*time.Second))
		if cfg.scanInterval != 5*time.Second {
			t.Fatalf("scanInterval = %v，等于 onlineTimeout/2 时不应被改动", cfg.scanInterval)
		}
	})

	t.Run("客户端不做服务端时间修正", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithHeartbeat(10*time.Second))
		if cfg.onlineTimeout != defaultOnlineTimeout {
			t.Fatalf("客户端 onlineTimeout = %v，期望保持默认 %v（客户端不做放大）", cfg.onlineTimeout, defaultOnlineTimeout)
		}
		if cfg.scanInterval != defaultScanInterval {
			t.Fatalf("客户端 scanInterval = %v，期望保持默认 %v", cfg.scanInterval, defaultScanInterval)
		}
	})

	t.Run("队列深度小于workers时放大到两倍", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithWorkers(32), WithQueueDepth(16))
		if cfg.workers != 32 || cfg.queueDepth != 64 {
			t.Fatalf("workers=%d queueDepth=%d，期望 32 / 64", cfg.workers, cfg.queueDepth)
		}
	})

	t.Run("队列深度等于workers不放大", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithWorkers(16), WithQueueDepth(16))
		if cfg.queueDepth != 16 {
			t.Fatalf("queueDepth = %d，等于 workers 时不应被放大", cfg.queueDepth)
		}
	})

	t.Run("未指定workers时按CPU自动计算且队列足够", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient)
		if cfg.workers != autoWorkers() {
			t.Fatalf("workers = %d，期望 autoWorkers()=%d", cfg.workers, autoWorkers())
		}
		if cfg.queueDepth < cfg.workers {
			t.Fatalf("queueDepth=%d 必须 >= workers=%d", cfg.queueDepth, cfg.workers)
		}
		if cfg.workers < 2 || cfg.workers > 32 {
			t.Fatalf("自动 workers=%d 超出 [2,32]", cfg.workers)
		}
	})

	t.Run("积压批次超过内存上限时收敛", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithBacklogMemMax(8), WithBacklogBatch(64))
		if cfg.backlogMemMax != 8 || cfg.backlogBatch != 8 {
			t.Fatalf("backlogMemMax=%d backlogBatch=%d，期望 8 / 8", cfg.backlogMemMax, cfg.backlogBatch)
		}
	})

	t.Run("积压批次等于内存上限不收敛", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithBacklogMemMax(64), WithBacklogBatch(64))
		if cfg.backlogBatch != 64 {
			t.Fatalf("backlogBatch = %d，等于上限时不应被收敛", cfg.backlogBatch)
		}
	})

	t.Run("drainInterval低于5ms时归一", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithDrainInterval(time.Nanosecond))
		if want := 5 * time.Millisecond; cfg.drainInterval != want {
			t.Fatalf("drainInterval = %v，期望归一到 %v", cfg.drainInterval, want)
		}
	})

	t.Run("服务端默认参数自洽", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers)
		if cfg.name != "servers" {
			t.Fatalf("服务端默认 name = %q，期望 servers", cfg.name)
		}
		if cfg.onlineTimeout < cfg.heartbeat*2 {
			t.Fatalf("onlineTimeout=%v 必须 >= 2×heartbeat=%v", cfg.onlineTimeout, cfg.heartbeat)
		}
		if cfg.scanInterval > cfg.onlineTimeout/2 {
			t.Fatalf("scanInterval=%v 必须 <= onlineTimeout/2=%v", cfg.scanInterval, cfg.onlineTimeout/2)
		}
		if cfg.workers < 1 || cfg.queueDepth < cfg.workers {
			t.Fatalf("workers=%d queueDepth=%d 关系异常", cfg.workers, cfg.queueDepth)
		}
		if cfg.drainInterval < 5*time.Millisecond {
			t.Fatalf("drainInterval=%v 低于下限", cfg.drainInterval)
		}
	})

	t.Run("客户端默认名称与分片推导", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient)
		if cfg.name != "client" {
			t.Fatalf("客户端默认 name = %q，期望 client", cfg.name)
		}
		wantChunk := cfgoptChunkSize(defaultMaxDatagram)
		if cfg.chunkSize != wantChunk {
			t.Fatalf("chunkSize = %d，期望 %d", cfg.chunkSize, wantChunk)
		}
		if wantFrag := cfgoptMaxFragments(defaultMaxMessage, wantChunk); cfg.maxFragments != wantFrag {
			t.Fatalf("maxFragments = %d，期望 %d", cfg.maxFragments, wantFrag)
		}
	})

	t.Run("显式名称不被默认名称覆盖", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithName("srv02"))
		if cfg.name != "srv02" {
			t.Fatalf("name = %q，期望保留 srv02", cfg.name)
		}
	})

	t.Run("nil Option被跳过", func(t *testing.T) {
		o := defaultOptions()
		if err := applyOptions([]Option{nil, WithWorkers(3)}, &o, false); err != nil {
			t.Fatalf("applyOptions 应跳过 nil Option: %v", err)
		}
		if o.workers != 3 {
			t.Fatalf("workers = %d，期望 3", o.workers)
		}
		if o.name != "client" {
			t.Fatalf("name = %q，期望 client", o.name)
		}
	})

	t.Run("Option按顺序生效后者覆盖前者", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnServers,
			WithHeartbeat(6*time.Second), WithHeartbeat(8*time.Second))
		if cfg.heartbeat != 8*time.Second {
			t.Fatalf("heartbeat = %v，期望后者 8s 生效", cfg.heartbeat)
		}
	})
}

// TestConfigOption_ApplyOptionsRejectsInvalid 直接对手造的 options 调用 applyOptions，
// 覆盖公开 Option 无法触达的内部校验分支（secret/rateLimit/logLevel/chunkSize/maxMessage/
// reassembly 等）。这些分支在同一函数里，属于配置固化的最后一道防线。
func TestConfigOption_ApplyOptionsRejectsInvalid(t *testing.T) {
	cases := []struct {
		name     string
		isServer bool
		mutate   func(*options)
		want     error
	}{
		{"maxMessage为零", false, func(o *options) { o.maxMessage = 0 }, ErrInvalidArgument},
		{"maxMessage超上限", false, func(o *options) { o.maxMessage = maxMaxMessage + 1 }, ErrInvalidArgument},
		{"maxMessage为负", true, func(o *options) { o.maxMessage = -1 }, ErrInvalidArgument},
		{"分片明文空间不足64字节", true, func(o *options) { o.maxDatagram = wireHeaderSize + wireTagSize + 63 }, ErrInvalidArgument},
		{"密钥过短", true, func(o *options) { o.secret = "short" }, ErrInvalidSecret},
		{"限速桶容量小于1", true, func(o *options) {
			o.rateLimitPerSecond = 1
			o.rateLimitBurst = 0
		}, ErrInvalidArgument},
		{"日志级别越界", true, func(o *options) { o.logLevel = LogLevel(99) }, ErrInvalidArgument},
		{"重组超时非正", false, func(o *options) { o.reassemblyTimeout = 0 }, ErrInvalidArgument},
		{"重组上限小于1", false, func(o *options) { o.maxAssemblies = 0 }, ErrInvalidArgument},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := defaultOptions()
			tc.mutate(&o)
			err := applyOptions(nil, &o, tc.isServer)
			if !errors.Is(err, tc.want) {
				t.Fatalf("错误 = %v，期望 errors.Is(err, %v)", err, tc.want)
			}
		})
	}
}

// TestConfigOption_ApplyOptionsUnreachableBranches 记录并验证 config.go 中几段
// 在当前取值约束下不可达的分支（源码问题清单里会提到）：
//   - chunkSize < 64 报错：minMaxDatagram(256) - 30 - 16 = 210 >= 64，公开 Option 无法触发；
//   - maxFragments > 65535 报错 / maxFragments < 1 兜底：maxMaxMessage≤1<<20 且
//     chunkSize≥64 ⇒ 分片数 ≤ 16384（极限组合下仅 4994）；
//   - scanInterval <= 0 兜底：onlineTimeout ≥ 2×heartbeat ≥ 2ns ⇒ onlineTimeout/2 ≥ 1ns；
//   - autoWorkers 的 n<2 下限：GOMAXPROCS≥1 ⇒ n=2×GOMAXPROCS≥2，分支不可达。
func TestConfigOption_ApplyOptionsUnreachableBranches(t *testing.T) {
	t.Run("最小maxDatagram仍满足chunkSize下限", func(t *testing.T) {
		cfg := cfgoptBuild(t, cfgoptOnClient, WithMaxDatagram(minMaxDatagram))
		if cfg.chunkSize < 64 {
			t.Fatalf("chunkSize = %d，最小 maxDatagram 下也应 >= 64", cfg.chunkSize)
		}
	})

	t.Run("最大分片组合仍低于uint16上限", func(t *testing.T) {
		// 极大 maxMessage + 极小 maxDatagram 是公开 Option 的极限组合。
		cfg := cfgoptBuild(t, cfgoptOnClient,
			WithMaxMessage(maxMaxMessage), WithMaxDatagram(minMaxDatagram))
		if cfg.maxFragments > 65535 {
			t.Fatalf("maxFragments = %d，公开 Option 不应触发 uint16 上限错误", cfg.maxFragments)
		}
		if want := cfgoptMaxFragments(maxMaxMessage, cfgoptChunkSize(minMaxDatagram)); cfg.maxFragments != want {
			t.Fatalf("maxFragments = %d，期望 %d", cfg.maxFragments, want)
		}
	})

	t.Run("最大maxMessage配最大maxDatagram得到单分片", func(t *testing.T) {
		// chunkSize 上限远大于 maxMessage 下限，故 maxFragments<1 的兜底不会触发。
		cfg := cfgoptBuild(t, cfgoptOnClient,
			WithMaxMessage(minMaxMessage), WithMaxDatagram(maxMaxDatagram))
		if cfg.maxFragments != 1 {
			t.Fatalf("maxFragments = %d，期望 1", cfg.maxFragments)
		}
	})

	t.Run("scanInterval不会因onlineTimeout过小而回退到1s", func(t *testing.T) {
		// onlineTimeout 取纳秒级极限值：>= 2×heartbeat，所以 /2 仍为正数。
		cfg := cfgoptBuild(t, cfgoptOnServers,
			WithHeartbeat(time.Nanosecond), WithOnlineTimeout(3*time.Nanosecond),
			WithScanInterval(time.Second))
		if cfg.scanInterval != time.Nanosecond {
			t.Fatalf("scanInterval = %v，期望 %v（回退 1s 分支不可达）", cfg.scanInterval, time.Nanosecond)
		}
		if cfg.scanInterval <= 0 {
			t.Fatalf("scanInterval = %v，应为正数", cfg.scanInterval)
		}
	})
}

// TestConfigOption_AutoWorkers 覆盖 autoWorkers 的下限/上限/常规分支。
// GOMAXPROCS 只在本测试内临时修改并在 Cleanup 恢复，测试包内无 t.Parallel，安全。
func TestConfigOption_AutoWorkers(t *testing.T) {
	prev := runtime.GOMAXPROCS(0)
	t.Cleanup(func() { runtime.GOMAXPROCS(prev) })

	t.Run("单核时结果为下限2（n<2分支不可达）", func(t *testing.T) {
		runtime.GOMAXPROCS(1)
		if got := autoWorkers(); got != 2 {
			t.Fatalf("autoWorkers(GOMAXPROCS=1) = %d，期望 2", got)
		}
	})

	t.Run("多核时上限为32", func(t *testing.T) {
		// 17×2=34 > 32，触发上限截断；不依赖宿主机实际核数。
		runtime.GOMAXPROCS(17)
		if got := autoWorkers(); got != 32 {
			t.Fatalf("autoWorkers(GOMAXPROCS=17) = %d，期望 32", got)
		}
	})

	t.Run("常规为两倍GOMAXPROCS", func(t *testing.T) {
		runtime.GOMAXPROCS(4)
		if got := autoWorkers(); got != 8 {
			t.Fatalf("autoWorkers(GOMAXPROCS=4) = %d，期望 8", got)
		}
	})
}
