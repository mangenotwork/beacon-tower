package udp

// §4.4 性能与容量（PERF-01/03/05）行为测试：背压策略、Notice 扇出、持久化 fsync 配置。

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestPERF01QueueFullBlock：队列满时阻塞策略不丢包，慢 handler 仍能处理完所有数据。
func TestPERF01QueueFullBlock(t *testing.T) {
	var handled int64
	s := startTestServers(t, shortServerOpts(
		WithWorkers(1),
		WithQueueDepth(16),
		WithQueueFullPolicy(QueueFullBlock),
	)...)
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error {
		time.Sleep(time.Millisecond) // 慢 handler，制造队列压力
		atomic.AddInt64(&handled, 1)
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("blk"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("握手后积压应为空")
	}

	const n = 50
	for i := 0; i < n; i++ {
		if err := c.Put("put", []byte("payload")); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	if !waitCondition(t, 5*time.Second, "慢 handler 处理完 50 条", func() bool {
		return atomic.LoadInt64(&handled) >= n
	}) {
		t.Fatalf("阻塞背压下仅处理 %d/%d 条", atomic.LoadInt64(&handled), n)
	}
	if !waitBacklogDrained(t, c, 5*time.Second) {
		t.Fatal("阻塞背压下积压未排空")
	}
	if got := atomic.LoadInt64(&handled); got != n {
		t.Fatalf("handler 执行 %d 次，期望 %d（阻塞策略不应丢包）", got, n)
	}
}

// TestPERF03NoticeFanout：多节点广播经有限 worker 池扇出，逐节点 ACK 全部成功。
func TestPERF03NoticeFanout(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	var received int64
	const nodes = 4
	for i := 0; i < nodes; i++ {
		name := "n" + string(rune('1'+i))
		c := startTestClient(t, serverAddr(s), shortClientOpts(WithName(name))...)
		if err := c.NoticeHandleFunc("notice", func(_ *Client, _ []byte) {
			atomic.AddInt64(&received, 1)
		}); err != nil {
			t.Fatalf("注册 notice: %v", err)
		}
		if !waitConnected(t, c, 2*time.Second) {
			t.Fatalf("客户端 %s 未完成握手", name)
		}
	}
	if !waitCondition(t, 2*time.Second, "4 个节点在线", func() bool {
		return len(s.OnLineTable()) == nodes
	}) {
		t.Fatalf("在线表节点数 = %d，期望 %d", len(s.OnLineTable()), nodes)
	}

	res, err := s.NoticeAll("notice", []byte("fanout"),
		&NoticeRetry{MaxRetry: 2, RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NoticeAll: %v (result=%+v)", err, res)
	}
	if res.Total != nodes || len(res.Acked) != nodes {
		t.Fatalf("NoticeAll 结果 = %+v，期望 total/acked = %d", res, nodes)
	}
	if !waitCondition(t, 2*time.Second, "每个节点各收到一次", func() bool {
		return atomic.LoadInt64(&received) == nodes
	}) {
		t.Fatalf("通知到达次数 = %d，期望 %d", atomic.LoadInt64(&received), nodes)
	}
}

// TestPERF05BacklogFsyncOption：fsync 策略可配，并正确传递到积压队列。
func TestPERF05BacklogFsyncOption(t *testing.T) {
	dir := t.TempDir()
	c, err := NewClient("127.0.0.1:9",
		WithBacklogDir(dir),
		WithBacklogFsync(false),
		WithInsecureDefaults(true),
		WithLogger(NopLogger()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()
	if c.cfg.backlogFsync {
		t.Fatal("cfg.backlogFsync 应为 false")
	}
	if !c.backlog.cfg.DisableSync {
		t.Fatal("backlog DisableSync 应随 fsync=false 生效")
	}
	if err := c.Put("p", []byte("x")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// 默认应为 fsync 开启。
	c2, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	if !c2.cfg.backlogFsync || c2.backlog.cfg.DisableSync {
		t.Fatal("默认 backlogFsync 应为 true")
	}
	_ = c2.Stop()
}
