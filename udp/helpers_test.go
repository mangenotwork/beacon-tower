package udp

// 测试共用脚手架。
//
// 说明（v0.0.3 的已知限制）：Servers.Run / Client.Run 都是永久阻塞、没有 Stop 接口，
// 因此这里的测试 server/client 在用例结束后仍会保留 goroutine。测试进程退出时一并回收，
// 数量很少（每个用例 1c/1s），不影响结论。v0.1 引入 Start/Stop 后应改为 t.Cleanup 优雅关闭。

import (
	"testing"
	"time"
)

// probeLabel 是客户端就绪探针使用的 Get 标签，服务端需注册。
const probeLabel = "__probe"

func startTestServers(tb testing.TB, register func(s *Servers)) *Servers {
	tb.Helper()
	s, err := NewServers("127.0.0.1", 0)
	if err != nil {
		tb.Fatalf("NewServers: %v", err)
	}
	if register != nil {
		register(s)
	}
	go s.Run()
	return s
}

func startTestClient(tb testing.TB, host string, register func(c *Client)) *Client {
	tb.Helper()
	c, err := NewClient(host)
	if err != nil {
		tb.Fatalf("NewClient(%q): %v", host, err)
	}
	if register != nil {
		register(c)
	}
	go c.Run()
	return c
}

func waitFor(tb testing.TB, timeout time.Duration, what string, cond func() bool) bool {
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

// waitClientReady 通过「真的能拿到 Get 应答」判定握手完成，避免直接读 c.state（库内无同步）。
func waitClientReady(tb testing.TB, c *Client, timeout time.Duration) bool {
	tb.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := c.GetTimeOut(probeLabel, nil, 100); err == nil {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	tb.Logf("等待客户端握手超时: %s", timeout)
	return false
}

func waitBacklogEmpty(tb testing.TB, timeout time.Duration) bool {
	tb.Helper()
	return waitFor(tb, timeout, "积压队列清空", func() bool { return backlogLen() == 0 })
}
