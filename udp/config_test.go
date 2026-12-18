package udp

// 配置校验、生命周期（Start/Stop）、实例隔离与「失败快速返回」的回归测试
// （PLAN.md C4/C6/C12/C14/C15）。

import (
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestOptionValidation(t *testing.T) {
	cases := []struct {
		name string
		opts []Option
	}{
		{"名称超长", []Option{WithName(strings.Repeat("x", 8))}},
		{"名称含@", []Option{WithName("a@b")}},
		{"密钥过短", []Option{WithSecret("short")}},
		{"连接码为空", []Option{WithConnectCode("")}},
		{"maxDatagram过小", []Option{WithMaxDatagram(100)}},
		{"maxDatagram过大", []Option{WithMaxDatagram(10000)}},
		{"队列过小", []Option{WithQueueDepth(2)}},
		{"workers为零", []Option{WithWorkers(0)}},
		{"心跳非正", []Option{WithHeartbeat(0)}},
		{"notice重试非法", []Option{WithNoticeRetry(0, 0)}},
		{"重连退避非法", []Option{WithReconnectBackoff(0, 0)}},
		{"ID节点越界", []Option{WithIDNode(2000)}},
		{"maxMessage过小", []Option{WithMaxMessage(100)}},
		{"maxMessage过大", []Option{WithMaxMessage(2 << 20)}},
		{"重组超时非正", []Option{WithReassemblyTimeout(0)}},
		{"重组上限为零", []Option{WithMaxAssemblies(0)}},
		{"重组上限越界", []Option{WithMaxAssemblies(65)}},
		{"限速桶为零", []Option{WithRateLimit(1, 0)}},
		{"限速为负", []Option{WithRateLimit(-1, 1)}},
		{"限速回收时长为零", []Option{WithRateLimitIdleTTL(0)}},
		{"服务端名为空", []Option{WithServerName("")}},
		{"服务端名超长", []Option{WithServerName(strings.Repeat("x", 8))}},
		{"背压策略非法", []Option{WithQueueFullPolicy(QueueFullPolicy(99))}},
		{"日志级别非法", []Option{WithLogLevel(LogLevel(99))}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewServers("127.0.0.1", 0, tc.opts...); err == nil {
				t.Fatalf("NewServers 应返回错误")
			}
		})
	}

	if _, err := NewClient(""); err == nil {
		t.Fatal("空 host 应返回错误")
	}
	if _, err := NewClient("not-a-valid-host"); err == nil {
		t.Fatal("非法 host 应返回错误")
	}
	// 合法的最小配置不应报错。
	if _, err := NewClient("127.0.0.1:9", WithLogger(NopLogger()), WithInsecureDefaults(true)); err != nil {
		t.Fatalf("合法配置返回错误: %v", err)
	}
}

func TestHandlerRegistrationErrors(t *testing.T) {
	s, err := NewServers("127.0.0.1", 0, WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	defer func() { _ = s.Stop() }()

	putFn := func(*Servers, *ClientInfo, []byte) error { return nil }
	if err := s.PutHandleFunc("dup", putFn); err != nil {
		t.Fatalf("首次注册 put: %v", err)
	}
	if err := s.PutHandleFunc("dup", putFn); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("重复注册 put 应返回 ErrHandlerExists，实际 %v", err)
	}
	if err := s.PutHandleFunc("", putFn); err == nil {
		t.Fatal("空 label 应返回错误")
	}
	if err := s.PutHandleFunc("nil", nil); err == nil {
		t.Fatal("nil handler 应返回错误")
	}

	getFn := func(*Servers, []byte) (int, []byte) { return 0, nil }
	if err := s.GetHandleFunc("g", getFn); err != nil {
		t.Fatalf("首次注册 get: %v", err)
	}
	if err := s.GetHandleFunc("g", getFn); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("重复注册 get 应返回 ErrHandlerExists，实际 %v", err)
	}

	c, err := NewClient("127.0.0.1:9", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.GetHandleFunc("g", func(*Client, []byte) (int, []byte) { return 0, nil }); err != nil {
		t.Fatalf("客户端首次注册 get: %v", err)
	}
	if err := c.GetHandleFunc("g", func(*Client, []byte) (int, []byte) { return 0, nil }); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("客户端重复注册 get 应返回 ErrHandlerExists，实际 %v", err)
	}
	if err := c.NoticeHandleFunc("n", func(*Client, []byte) {}); err != nil {
		t.Fatalf("客户端首次注册 notice: %v", err)
	}
	if err := c.NoticeHandleFunc("n", func(*Client, []byte) {}); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("客户端重复注册 notice 应返回 ErrHandlerExists，实际 %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("未 Start 的客户端 Stop 应幂等返回 nil: %v", err)
	}
}

// TestPutTooLargeFailsFast：超长消息必须在 Put 时立刻返回错误，不能静默发送（C12）。
func TestPutTooLargeFailsFast(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	payload := make([]byte, 100<<10) // 编码后（base64）远超默认 maxMessage=64KiB
	if _, err := rand.Read(payload); err != nil {
		t.Fatalf("生成随机负载失败: %v", err)
	}
	err = c.Put("p", payload)
	if !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("超过 maxMessage 的 Put 应返回 ErrMessageTooLarge，实际 %v", err)
	}
	if got := c.backlog.len(); got != 0 {
		t.Fatalf("超长消息不应进入积压，实际 %d 条", got)
	}
}

// TestClientBacklogIsolatedPerInstance：积压是实例级的，两个 client 不共享状态（C6）。
func TestClientBacklogIsolatedPerInstance(t *testing.T) {
	c1, err := NewClient("127.0.0.1:9", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient c1: %v", err)
	}
	defer func() { _ = c1.Stop() }()
	c2, err := NewClient("127.0.0.1:9", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	defer func() { _ = c2.Stop() }()

	if err := c1.Put("p", []byte("one")); err != nil {
		t.Fatalf("c1.Put: %v", err)
	}
	if got := c1.backlog.len(); got != 1 {
		t.Fatalf("c1 积压 = %d，期望 1", got)
	}
	if got := c2.backlog.len(); got != 0 {
		t.Fatalf("c2 积压 = %d，期望 0（积压不应是包级全局）", got)
	}
	if err := c2.Put("p", []byte("two")); err != nil {
		t.Fatalf("c2.Put: %v", err)
	}
	if got := c1.backlog.len(); got != 1 {
		t.Fatalf("c1 积压被 c2 影响，实际 %d", got)
	}
	if got := c2.backlog.len(); got != 1 {
		t.Fatalf("c2 积压 = %d，期望 1", got)
	}
}

func TestServerLifecycle(t *testing.T) {
	s, err := NewServers("127.0.0.1", 0, WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("重复 Start 应返回 nil: %v", err)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("重复 Stop 应幂等返回 nil: %v", err)
	}
	s.Wait()
	if err := s.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Start 应返回 ErrClosed，实际 %v", err)
	}

	// 未 Start 直接 Stop 也必须安全。
	s2, err := NewServers("127.0.0.1", 0, WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewServers s2: %v", err)
	}
	if err := s2.Stop(); err != nil {
		t.Fatalf("未 Start 直接 Stop: %v", err)
	}
	if err := s2.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Start 应返回 ErrClosed，实际 %v", err)
	}
}

func TestClientLifecycle(t *testing.T) {
	c, err := NewClient("127.0.0.1:59777", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("重复 Start 应返回 nil: %v", err)
	}
	if c.Connected() {
		t.Fatal("没有服务端时不应处于已连接状态")
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("重复 Stop 应幂等返回 nil: %v", err)
	}
	c.Wait()
	if err := c.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Start 应返回 ErrClosed，实际 %v", err)
	}
}

func TestNotConnectedGetFailsFast(t *testing.T) {
	c, err := NewClient("127.0.0.1:59778", WithLogger(NopLogger()), WithInsecureDefaults(true))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = c.Stop() }()

	start := time.Now()
	if _, err := c.Get("g", nil); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("未连接时 Get 应返回 ErrNotConnected，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("未连接 Get 应快速失败，实际耗时 %v", elapsed)
	}
}
