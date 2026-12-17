package udp

// 端到端集成测试（真实 UDP，含弱网代理与进程重启场景）。
//
// 覆盖 PLAN.md 里修复的缺陷：实例隔离（C6）、生命周期（C4）、心跳/重连（C9）、
// 积压排空与去重（C10）、持久化恢复（C11）、Notice 逐目标确认（C8）。

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mangenotwork/beacon-tower/udp/internal/testproxy"
)

func udpPortOf(t *testing.T, s *Servers) int {
	t.Helper()
	addr, ok := s.LocalAddr().(*net.UDPAddr)
	if !ok {
		t.Fatalf("LocalAddr 不是 *net.UDPAddr: %T", s.LocalAddr())
	}
	return addr.Port
}

func TestIntegrationBasicFlows(t *testing.T) {
	putCh := make(chan []byte, 8)
	noticeCh := make(chan []byte, 8)

	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, body []byte) error {
		select {
		case putCh <- append([]byte(nil), body...):
		default:
		}
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	if err := s.GetHandleFunc("s_get", func(_ *Servers, param []byte) (int, []byte) {
		return 0, []byte("server-echo:" + string(param))
	}); err != nil {
		t.Fatalf("注册 get: %v", err)
	}

	c := startTestClient(t, serverAddr(s), shortClientOpts()...)
	if err := c.GetHandleFunc("c_get", func(_ *Client, param []byte) (int, []byte) {
		return 0, []byte("client-echo:" + string(param))
	}); err != nil {
		t.Fatalf("注册客户端 get: %v", err)
	}
	if err := c.NoticeHandleFunc("notice", func(_ *Client, data []byte) {
		select {
		case noticeCh <- append([]byte(nil), data...):
		default:
		}
	}); err != nil {
		t.Fatalf("注册客户端 notice: %v", err)
	}

	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端 2s 内未完成握手")
	}
	if len(s.OnLineTable()) != 1 {
		t.Fatalf("在线表条目 = %d，期望 1", len(s.OnLineTable()))
	}
	for key := range s.OnLineTable() {
		if key != "client@"+c.LocalAddr().String() {
			t.Logf("在线表键 = %q（期望 name@addr 格式）", key)
		}
	}

	// C -> S Put + ACK 删除积压
	if err := c.Put("put", []byte("put-body")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case body := <-putCh:
		if string(body) != "put-body" {
			t.Fatalf("服务端收到的内容 = %q", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("服务端 2s 内未收到 Put")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("Put 已 ACK 但积压未排空")
	}

	// C -> S Get
	rsp, err := c.Get("s_get", []byte("ping"))
	if err != nil {
		t.Fatalf("客户端 Get 服务端失败: %v", err)
	}
	if string(rsp) != "server-echo:ping" {
		t.Fatalf("客户端 Get 返回 %q", rsp)
	}

	// S -> C Get
	rsp, err = s.Get("c_get", "client", []byte("pong"))
	if err != nil {
		t.Fatalf("服务端 Get 客户端失败: %v", err)
	}
	if string(rsp) != "client-echo:pong" {
		t.Fatalf("服务端 Get 返回 %q", rsp)
	}

	// S -> C Notice（逐目标 ACK）
	res, err := s.Notice("client", "notice", []byte("notice-body"), &NoticeRetry{MaxRetry: 2, RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Notice 失败: %v (result=%+v)", err, res)
	}
	if res.Total != 1 || len(res.Acked) != 1 {
		t.Fatalf("Notice 结果不符合预期: %+v", res)
	}
	select {
	case data := <-noticeCh:
		if string(data) != "notice-body" {
			t.Fatalf("Notice 内容 = %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("客户端 2s 内未收到 Notice")
	}

	// 目标不存在应返回 ErrNotFound
	if _, err := s.Notice("nobody", "notice", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Notice 未知目标应返回 ErrNotFound，实际 %v", err)
	}

	st := s.Stats()
	if st.PacketsReceived == 0 || st.PacketsSent == 0 {
		t.Fatalf("服务端统计异常: %+v", st)
	}
	if c.Stats().PacketsReceived == 0 {
		t.Fatalf("客户端统计异常: %+v", c.Stats())
	}
}

// TestIntegrationMultiClientIsolation：同进程多客户端、同名不同节点互不影响（C6/C13）。
func TestIntegrationMultiClientIsolation(t *testing.T) {
	var mu sync.Mutex
	var received []string
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, body []byte) error {
		mu.Lock()
		received = append(received, string(body))
		mu.Unlock()
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}

	c1 := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	c2 := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node2"))...)
	if !waitConnected(t, c1, 2*time.Second) || !waitConnected(t, c2, 2*time.Second) {
		t.Fatal("两个客户端未全部完成握手")
	}
	if !waitCondition(t, 2*time.Second, "在线表 2 个节点", func() bool { return len(s.OnLineTable()) == 2 }) {
		t.Fatalf("在线表条目 = %d，期望 2", len(s.OnLineTable()))
	}

	if err := c1.Put("put", []byte("m1")); err != nil {
		t.Fatalf("c1.Put: %v", err)
	}
	if err := c2.Put("put", []byte("m2")); err != nil {
		t.Fatalf("c2.Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "服务端收到 2 条", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) == 2
	}) {
		t.Fatalf("服务端未收到两条消息: %v", received)
	}
	if !waitBacklogDrained(t, c1, time.Second) || !waitBacklogDrained(t, c2, time.Second) {
		t.Fatal("两个客户端积压未排空")
	}

	// 停掉一个 client，另一个必须不受影响（积压/会话都是实例级）。
	if err := c1.Stop(); err != nil {
		t.Fatalf("c1.Stop: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "在线表回落到 1 个节点", func() bool { return len(s.OnLineTable()) <= 1 }) {
		t.Fatalf("c1 停止后在线表仍有 %d 条", len(s.OnLineTable()))
	}
	if err := c2.Put("put", []byte("m3")); err != nil {
		t.Fatalf("c2.Put(m3): %v", err)
	}
	if !waitCondition(t, 2*time.Second, "服务端收到 m3", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, m := range received {
			if m == "m3" {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("c1 停止后 c2 的消息未被接收: %v", received)
	}
	if !c2.Connected() {
		t.Fatal("c1 停止后 c2 不应断连")
	}
	if !waitBacklogDrained(t, c2, time.Second) {
		t.Fatal("c2 积压未排空")
	}
}

// TestIntegrationLossyRecovery：首个 Put 被确定性丢弃后，应靠在线重传快速补发（C9/C10）。
func TestIntegrationLossyRecovery(t *testing.T) {
	var putN int64
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&putN, 1)
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	proxy, err := testproxy.New(testproxy.Config{TargetAddr: serverAddr(s), Seed: 1})
	if err != nil {
		t.Fatalf("启动 testproxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	c := startTestClient(t, proxy.Addr(), shortClientOpts(WithName("lossy"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("经代理的客户端未完成握手")
	}
	if !waitCondition(t, time.Second, "服务端在线", func() bool { return len(s.OnLineTable()) == 1 }) {
		t.Fatal("服务端未登记客户端")
	}

	proxy.SetDropFirstToServer(1)
	start := time.Now()
	if err := c.Put("put", []byte("first-put-dropped")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "重传送达", func() bool { return atomic.LoadInt64(&putN) >= 1 }) {
		t.Fatal("首个 Put 被丢弃后 2s 内未被在线重传补发")
	}
	elapsed := time.Since(start)
	t.Logf("丢包后在线重传送达耗时 = %v（v0.0.3 基线约 4.79s）", elapsed)
	if elapsed > time.Second {
		t.Fatalf("在线重传恢复过慢: %v", elapsed)
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("补发后积压未排空")
	}
	if got := atomic.LoadInt64(&putN); got != 1 {
		t.Fatalf("丢包重传后 handler 执行 %d 次，期望 1 次（去重失败）", got)
	}
}

// TestIntegrationACKLossDedup：ACK 被确定性丢弃后，重传不得重复执行业务（C10）。
func TestIntegrationACKLossDedup(t *testing.T) {
	var putN int64
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&putN, 1)
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	proxy, err := testproxy.New(testproxy.Config{TargetAddr: serverAddr(s), Seed: 2})
	if err != nil {
		t.Fatalf("启动 testproxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	c := startTestClient(t, proxy.Addr(), shortClientOpts(WithName("ackloss"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("经代理的客户端未完成握手")
	}

	proxy.SetDropFirstToClient(1)
	if err := c.Put("put", []byte("ack-lost-once")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitCondition(t, 3*time.Second, "积压排空（含重传确认）", func() bool { return c.backlog.len() == 0 }) {
		t.Fatal("ACK 丢失后 3s 内积压未排空")
	}
	if got := atomic.LoadInt64(&putN); got != 1 {
		t.Fatalf("ACK 丢失导致业务重复执行：handler=%d，期望 1（服务端 msgID 去重失效）", got)
	}
	if dropped := proxy.Stats().Dropped; dropped == 0 {
		t.Fatalf("代理没有丢弃任何包，本用例未真正制造 ACK 丢失")
	}
	t.Logf("ACK 丢失场景: proxy dropped=%d, handler 执行=%d 次", proxy.Stats().Dropped, putN)
}

// TestIntegrationNoticeRetryDedup：Notice 的 ACK 丢失后重试，客户端不得重复执行业务（C8/C10）。
func TestIntegrationNoticeRetryDedup(t *testing.T) {
	var noticeN int64
	s := startTestServers(t, shortServerOpts()...)
	proxy, err := testproxy.New(testproxy.Config{TargetAddr: serverAddr(s), Seed: 3})
	if err != nil {
		t.Fatalf("启动 testproxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	c := startTestClient(t, proxy.Addr(), shortClientOpts(WithName("notice"))...)
	if err := c.NoticeHandleFunc("notice", func(_ *Client, _ []byte) {
		atomic.AddInt64(&noticeN, 1)
	}); err != nil {
		t.Fatalf("注册 notice: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("经代理的客户端未完成握手")
	}

	proxy.SetDropFirstToClient(1)
	type noticeOutcome struct {
		res NoticeResult
		err error
	}
	outCh := make(chan noticeOutcome, 1)
	go func() {
		res, err := s.Notice("notice", "notice", []byte("notice-body"),
			&NoticeRetry{MaxRetry: 3, RetryInterval: 50 * time.Millisecond})
		outCh <- noticeOutcome{res: res, err: err}
	}()

	if !waitCondition(t, 3*time.Second, "客户端执行业务 1 次", func() bool {
		return atomic.LoadInt64(&noticeN) >= 1
	}) {
		t.Fatal("客户端 3s 内未收到 Notice")
	}
	out := <-outCh
	if out.err != nil {
		t.Fatalf("Notice 最终失败: %v (result=%+v)", out.err, out.res)
	}
	if got := atomic.LoadInt64(&noticeN); got != 1 {
		t.Fatalf("Notice 重试导致业务重复执行：handler=%d，期望 1（客户端 msgID 去重失效）", got)
	}
	t.Logf("Notice 重试场景: proxy dropped=%d, handler 执行=%d 次", proxy.Stats().Dropped, noticeN)
}

// TestIntegrationServerRestartReconnect：服务端重启后客户端应自动重连并继续上报（C9）。
func TestIntegrationServerRestartReconnect(t *testing.T) {
	var delivered int64
	s1 := startTestServers(t, shortServerOpts()...)
	if err := s1.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&delivered, 1)
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	port := udpPortOf(t, s1)

	c := startTestClient(t, serverAddr(s1), shortClientOpts(WithName("reconn"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成首次握手")
	}
	if err := c.Put("put", []byte("before-restart")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "重启前送达", func() bool { return atomic.LoadInt64(&delivered) >= 1 }) {
		t.Fatal("重启前消息未送达")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("重启前积压未排空")
	}

	if err := s1.Stop(); err != nil {
		t.Fatalf("s1.Stop: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "客户端感知断连", func() bool { return !c.Connected() }) {
		t.Fatal("服务端停止后客户端 2s 内未感知断连")
	}

	host := fmt.Sprintf("127.0.0.1:%d", port)
	s2, err := NewServers("127.0.0.1", port, append(shortServerOpts(), WithLogger(NopLogger()), WithInsecureDefaults(true))...)
	if err != nil {
		t.Fatalf("重启服务端监听同端口失败: %v", err)
	}
	if err := s2.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&delivered, 1)
		return nil
	}); err != nil {
		t.Fatalf("s2 注册 put: %v", err)
	}
	if err := s2.Start(); err != nil {
		t.Fatalf("s2.Start: %v", err)
	}
	t.Cleanup(func() { _ = s2.Stop() })

	if !waitConnected(t, c, 3*time.Second) {
		t.Fatalf("服务端重启后客户端 3s 内未自动重连（host=%s）", host)
	}
	if err := c.Put("put", []byte("after-restart")); err != nil {
		t.Fatalf("重连后 Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "重启后送达", func() bool { return atomic.LoadInt64(&delivered) >= 2 }) {
		t.Fatal("重连后消息未送达")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("重连后积压未排空")
	}
}

// TestIntegrationBacklogPersistence：客户端停机时未确认积压必须落盘，重启后补发（C11）。
func TestIntegrationBacklogPersistence(t *testing.T) {
	// 先借一个临时服务端拿到端口，再释放，模拟「先离线后恢复」。
	probeServer := startTestServers(t, shortServerOpts()...)
	port := udpPortOf(t, probeServer)
	_ = probeServer.Stop()

	dir := t.TempDir()
	host := fmt.Sprintf("127.0.0.1:%d", port)
	clientOpts := append(shortClientOpts(WithName("persist")), WithBacklogDir(dir))

	c1, err := NewClient(host, append(clientOpts, WithLogger(NopLogger()), WithInsecureDefaults(true))...)
	if err != nil {
		t.Fatalf("NewClient c1: %v", err)
	}
	if err := c1.Start(); err != nil {
		t.Fatalf("c1.Start: %v", err)
	}
	if c1.Connected() {
		t.Fatal("服务端不存在时不应连接成功")
	}
	if err := c1.Put("put", []byte("persisted-payload")); err != nil {
		t.Fatalf("c1.Put: %v", err)
	}
	if got := c1.backlog.len(); got != 1 {
		t.Fatalf("c1 积压 = %d，期望 1", got)
	}
	if err := c1.Stop(); err != nil {
		t.Fatalf("c1.Stop: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("读取积压目录失败: %v", err)
	}
	found := false
	for _, e := range entries {
		if !e.IsDir() {
			info, ierr := e.Info()
			if ierr == nil && info.Size() > 0 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("积压未落盘（目录 %s 中没有非空文件）", dir)
	}

	var delivered int64
	s2, err := NewServers("127.0.0.1", port, append(shortServerOpts(), WithLogger(NopLogger()), WithInsecureDefaults(true))...)
	if err != nil {
		t.Fatalf("监听重启后的服务端失败: %v", err)
	}
	if err := s2.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, body []byte) error {
		if string(body) != "persisted-payload" {
			t.Errorf("补发内容 = %q，期望 persisted-payload", body)
		}
		atomic.AddInt64(&delivered, 1)
		return nil
	}); err != nil {
		t.Fatalf("s2 注册 put: %v", err)
	}
	if err := s2.Start(); err != nil {
		t.Fatalf("s2.Start: %v", err)
	}
	t.Cleanup(func() { _ = s2.Stop() })

	c2, err := NewClient(host, append(clientOpts, WithLogger(NopLogger()), WithInsecureDefaults(true))...)
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	if err := c2.Start(); err != nil {
		t.Fatalf("c2.Start: %v", err)
	}
	t.Cleanup(func() { _ = c2.Stop() })

	if !waitConnected(t, c2, 2*time.Second) {
		t.Fatal("重启后的客户端未完成握手")
	}
	if !waitCondition(t, 3*time.Second, "落盘积压补发", func() bool { return atomic.LoadInt64(&delivered) >= 1 }) {
		t.Fatal("重启后落盘积压未被补发")
	}
	if !waitBacklogDrained(t, c2, 2*time.Second) {
		t.Fatal("补发后积压未排空")
	}
}
