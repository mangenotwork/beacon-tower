package udp

// 测试共用脚手架：实例创建/清理、条件轮询、积压计数。

import (
	"testing"
	"time"
)

const testSecret = "0123456789abcdef"

// startTestServers 启动一个随机端口的服务端，Cleanup 时 Stop。
// 测试默认显式允许不安全默认凭据（WithInsecureDefaults），生产环境必须配置 WithConnectCode/WithSecret。
func startTestServers(tb testing.TB, opts ...Option) *Servers {
	tb.Helper()
	args := append([]Option{WithLogger(NopLogger()), WithInsecureDefaults(true)}, opts...)
	s, err := NewServers("127.0.0.1", 0, args...)
	if err != nil {
		tb.Fatalf("NewServers: %v", err)
	}
	if err := s.Start(); err != nil {
		_ = s.Stop()
		tb.Fatalf("Servers.Start: %v", err)
	}
	tb.Cleanup(func() { _ = s.Stop() })
	return s
}

// startTestClient 启动一个客户端，Cleanup 时 Stop。
func startTestClient(tb testing.TB, host string, opts ...Option) *Client {
	tb.Helper()
	args := append([]Option{WithLogger(NopLogger()), WithInsecureDefaults(true)}, opts...)
	c, err := NewClient(host, args...)
	if err != nil {
		tb.Fatalf("NewClient(%q): %v", host, err)
	}
	if err := c.Start(); err != nil {
		_ = c.Stop()
		tb.Fatalf("Client.Start: %v", err)
	}
	tb.Cleanup(func() { _ = c.Stop() })
	return c
}

func serverAddr(s *Servers) string { return s.LocalAddr().String() }

func waitCondition(tb testing.TB, timeout time.Duration, what string, cond func() bool) bool {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	tb.Logf("等待超时: %s", what)
	return false
}

func waitConnected(tb testing.TB, c *Client, timeout time.Duration) bool {
	tb.Helper()
	return waitCondition(tb, timeout, "客户端握手完成", c.Connected)
}

func waitBacklogDrained(tb testing.TB, c *Client, timeout time.Duration) bool {
	tb.Helper()
	return waitCondition(tb, timeout, "积压排空", func() bool { return c.backlog.len() == 0 })
}

// shortHeartbeat 返回一套「测试友好」的客户端参数：快速心跳与短重连退避。
func shortClientOpts(extra ...Option) []Option {
	base := []Option{
		WithHeartbeat(50 * time.Millisecond),
		WithReconnectBackoff(20*time.Millisecond, 200*time.Millisecond),
		WithGetTimeout(800 * time.Millisecond),
	}
	return append(base, extra...)
}

// shortServerOpts 返回一套「测试友好」的服务端参数：快速扫描与剔除。
func shortServerOpts(extra ...Option) []Option {
	base := []Option{
		WithHeartbeat(100 * time.Millisecond),
		WithOnlineTimeout(500 * time.Millisecond),
		WithScanInterval(100 * time.Millisecond),
		WithWorkers(4),
		WithQueueDepth(256),
	}
	return append(base, extra...)
}
