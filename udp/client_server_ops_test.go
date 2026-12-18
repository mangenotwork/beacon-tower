package udp

// 客户端/服务端对外 API 与内部处理分支的补充覆盖（配合 log_obs/config_options/
// assembler_branch/backlog_branch/wire_edge 等补测文件，目标是把整体覆盖率推到 90%+）。

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ---- 客户端访问器与生命周期 ----

func TestClientAccessorsAndLifecycle(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithName("ops"), WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if got := c.GetName(); got != "ops" {
		t.Fatalf("GetName() = %q，期望 ops", got)
	}
	if c.LocalAddr() != nil {
		t.Fatalf("未 Start 时 LocalAddr 应为 nil，实际 %v", c.LocalAddr())
	}
	if c.Connected() {
		t.Fatal("未 Start 时不应处于已连接状态")
	}
	if st := c.Stats(); st.PacketsReceived != 0 || st.OnlineClients != 0 {
		t.Fatalf("未 Start 时 Stats 应为零值，实际 %+v", st)
	}

	// ClearEventHook：注册后触发、清空后不再触发。
	var events int64
	c.OnEvent(func(Event) { atomic.AddInt64(&events, 1) })
	c.events.emit(Event{Type: EventConnect})
	if got := atomic.LoadInt64(&events); got != 1 {
		t.Fatalf("注册 Hook 后应触发 1 次，实际 %d", got)
	}
	c.ClearEventHook()
	c.events.emit(Event{Type: EventConnect})
	if got := atomic.LoadInt64(&events); got != 1 {
		t.Fatalf("ClearEventHook 后不应再触发，实际 %d", got)
	}

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if c.LocalAddr() == nil {
		t.Fatal("Start 后 LocalAddr 不应为 nil")
	}

	// StopContext：正常路径返回 nil；已取消 ctx 返回 context.Canceled。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := c.StopContext(ctx); err != nil {
		cancel()
		t.Fatalf("StopContext 正常路径应返回 nil，实际 %v", err)
	}
	cancel()

	c2, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	if err := c2.Start(); err != nil {
		t.Fatalf("c2.Start: %v", err)
	}
	deadCtx, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	if err := c2.StopContext(deadCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("StopContext 已取消 ctx 应返回 context.Canceled，实际 %v", err)
	}
	// StopContext 即使 ctx 已取消，后台 Stop 仍会完成；等待 Wait 返回以清理。
	c2.Wait()
}

func TestClientRunAndWaitContext(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	runErr := make(chan error, 1)
	go func() { runErr <- c.Run() }()

	// Run 会阻塞；用 Stop 解除，Run 应返回 nil。
	time.Sleep(20 * time.Millisecond)
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run 在 Stop 后应返回 nil，实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 后 Run 未返回")
	}

	// WaitContext 在已停止的实例上应立即返回 nil。
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := c.WaitContext(ctx); err != nil {
		t.Fatalf("已停止实例 WaitContext 应返回 nil，实际 %v", err)
	}

	// 运行中实例 + 超时 ctx → context.DeadlineExceeded。
	c2, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	if err := c2.Start(); err != nil {
		t.Fatalf("c2.Start: %v", err)
	}
	short, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	if err := c2.WaitContext(short); !errors.Is(err, context.DeadlineExceeded) {
		shortCancel()
		_ = c2.Stop()
		t.Fatalf("运行中 WaitContext 超时应返回 DeadlineExceeded，实际 %v", err)
	}
	shortCancel()
	_ = c2.Stop()
}

func TestClientRemoveHandlers(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	getFn := func(*Client, []byte) (int, []byte) { return HandlerOK, nil }
	noticeFn := func(*Client, []byte) {}

	if err := c.GetHandleFunc("g", getFn); err != nil {
		t.Fatalf("GetHandleFunc: %v", err)
	}
	if err := c.GetHandleFunc("", getFn); err == nil {
		t.Fatal("空 get label 应返回错误")
	}
	if err := c.GetHandleFunc("nil", nil); err == nil {
		t.Fatal("nil get handler 应返回错误")
	}
	if err := c.RemoveGetHandleFunc("g"); err != nil {
		t.Fatalf("RemoveGetHandleFunc: %v", err)
	}
	if err := c.RemoveGetHandleFunc("g"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复注销 get 应返回 ErrNotFound，实际 %v", err)
	}

	if err := c.NoticeHandleFunc("n", noticeFn); err != nil {
		t.Fatalf("NoticeHandleFunc: %v", err)
	}
	if err := c.NoticeHandleFunc("", noticeFn); err == nil {
		t.Fatal("空 notice label 应返回错误")
	}
	if err := c.NoticeHandleFunc("nil", nil); err == nil {
		t.Fatal("nil notice handler 应返回错误")
	}
	if err := c.RemoveNoticeHandleFunc("n"); err != nil {
		t.Fatalf("RemoveNoticeHandleFunc: %v", err)
	}
	if err := c.RemoveNoticeHandleFunc("n"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复注销 notice 应返回 ErrNotFound，实际 %v", err)
	}
	_ = c.Stop()
}

// TestClientStartLoadFailureResetsStarted 覆盖 resetStarted：积压加载失败时 Start 可重试。
// 通过把 `<name>.udb` 建成目录，让 os.ReadFile 返回非 IsNotExist 错误。
func TestClientStartLoadFailureResetsStarted(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "ops.udb"), 0o755); err != nil {
		t.Fatalf("mkdir fake udb: %v", err)
	}

	c, err := NewClient("127.0.0.1:9",
		WithName("ops"), WithBacklogDir(dir),
		WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.mu.Lock()
	started := c.started
	c.mu.Unlock()
	_ = started

	if err := c.Start(); !errors.Is(err, ErrPersistence) {
		t.Fatalf("积压文件为目录时 Start 应返回 ErrPersistence，实际 %v", err)
	}
	c.lifeMu.Lock()
	stillStarted := c.started
	c.lifeMu.Unlock()
	if stillStarted {
		t.Fatal("Start 失败后应回滚 started，以便修复后重试")
	}

	// 修复（删除假目录）后应能重新 Start。
	if err := os.RemoveAll(filepath.Join(dir, "ops.udb")); err != nil {
		t.Fatalf("remove fake udb: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("修复后 Start 应成功，实际 %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestClientPingContextBranches(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	// 未连接：即使 ctx 正常也快速失败。
	if _, err := c.PingContext(context.Background()); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("未连接 PingContext 应返回 ErrNotConnected，实际 %v", err)
	}
	// 已取消的 ctx 优先返回 ctx.Err()。
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.PingContext(dead); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 的 PingContext 应返回 context.Canceled，实际 %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := c.PingContext(dead); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 的 PingContext（已 Start）应返回 context.Canceled，实际 %v", err)
	}
	_ = c.Stop()
}

// ---- 服务端访问器与生命周期 ----

func TestServersAccessorsAndLifecycle(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)

	if got := s.GetServersName(); got != "servers" {
		t.Fatalf("默认服务端名 = %q，期望 servers", got)
	}
	if s.LocalAddr() == nil {
		t.Fatal("LocalAddr 不应为 nil")
	}

	var events int64
	s.OnEvent(func(Event) { atomic.AddInt64(&events, 1) })
	s.events.emit(Event{Type: EventDrop})
	if got := atomic.LoadInt64(&events); got != 1 {
		t.Fatalf("注册 Hook 后应触发 1 次，实际 %d", got)
	}
	s.ClearEventHook()
	s.events.emit(Event{Type: EventDrop})
	if got := atomic.LoadInt64(&events); got != 1 {
		t.Fatalf("ClearEventHook 后不应再触发，实际 %d", got)
	}

	if err := s.RotateConnectCode(""); !errors.Is(err, ErrInvalidConnectCode) {
		t.Fatalf("空连接码应返回 ErrInvalidConnectCode，实际 %v", err)
	}
	if err := s.RotateConnectCode("new-code"); err != nil {
		t.Fatalf("RotateConnectCode: %v", err)
	}
	if got := s.currentConnectCode(); got != "new-code" {
		t.Fatalf("轮换后连接码 = %q", got)
	}

	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// 已停止实例：Notice/NoticeAll 返回 ErrClosed。
	if _, err := s.Notice("x", "n", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("停止后 Notice 应返回 ErrClosed，实际 %v", err)
	}
	if _, err := s.NoticeAll("n", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("停止后 NoticeAll 应返回 ErrClosed，实际 %v", err)
	}
}

func TestServersLifecycleContexts(t *testing.T) {
	// Serve.Run 在 Stop 后返回 nil。
	s, err := NewServers("127.0.0.1", 0, WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run() }()
	time.Sleep(20 * time.Millisecond)
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case err := <-runErr:
		if err != nil {
			t.Fatalf("Run 在 Stop 后应返回 nil，实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 后 Run 未返回")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := s.WaitContext(ctx); err != nil {
		t.Fatalf("已停止实例 WaitContext 应返回 nil，实际 %v", err)
	}

	// 运行中实例 + 超时 ctx → DeadlineExceeded。
	s2 := startTestServers(t, shortServerOpts()...)
	short, shortCancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	if err := s2.WaitContext(short); !errors.Is(err, context.DeadlineExceeded) {
		shortCancel()
		t.Fatalf("运行中 WaitContext 超时应返回 DeadlineExceeded，实际 %v", err)
	}
	shortCancel()

	// StopContext：正常与已取消两种分支。
	s3, err := NewServers("127.0.0.1", 0, WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewServers s3: %v", err)
	}
	if err := s3.StopContext(context.Background()); err != nil {
		t.Fatalf("StopContext 正常路径应返回 nil，实际 %v", err)
	}
	dead, deadCancel := context.WithCancel(context.Background())
	deadCancel()
	if err := s3.StopContext(dead); !errors.Is(err, context.Canceled) {
		t.Fatalf("StopContext 已取消 ctx 应返回 context.Canceled，实际 %v", err)
	}
	// StopContext 的后台 Stop 会完成；Wait 用于同步清理。
	s3.Wait()
}

func TestServersGetHandleFuncErrors(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	fn := func(*Servers, []byte) (int, []byte) { return HandlerOK, nil }

	if err := s.GetHandleFunc("g", fn); err != nil {
		t.Fatalf("GetHandleFunc: %v", err)
	}
	if err := s.GetHandleFunc("g", fn); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("重复注册应返回 ErrHandlerExists，实际 %v", err)
	}
	if err := s.GetHandleFunc("", fn); errors.Is(err, nil) || err == nil {
		t.Fatal("空 label 应返回错误")
	}
	if err := s.GetHandleFunc("nil", nil); err == nil {
		t.Fatal("nil handler 应返回错误")
	}
}

// ---- 服务端 GetAtIP / Set / Notice 分支 ----

func TestServersGetAtIPVariants(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	if err := s.GetHandleFunc("echo", func(_ *Servers, param []byte) (int, []byte) {
		return HandlerOK, param
	}); err != nil {
		t.Fatalf("注册 get: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	// 服务端 Get 发往客户端，因此 handler 必须注册在客户端。
	if err := c.GetHandleFunc("echo", func(_ *Client, param []byte) (int, []byte) {
		return HandlerOK, param
	}); err != nil {
		t.Fatalf("客户端注册 get: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成握手")
	}
	ip := "127.0.0.1"

	for _, tc := range []struct {
		name    string
		call    func() ([]byte, error)
		wantErr error
	}{
		{"GetAtIP", func() ([]byte, error) { return s.GetAtIP("echo", "node1", ip, []byte("a")) }, nil},
		{"GetAtIPTimeOut", func() ([]byte, error) {
			return s.GetAtIPTimeOut(time.Second, "echo", "node1", ip, []byte("b"))
		}, nil},
		{"GetAtIPContext", func() ([]byte, error) {
			return s.GetAtIPContext(context.Background(), "echo", "node1", ip, []byte("c"))
		}, nil},
		{"GetAtIP 错误IP", func() ([]byte, error) { return s.GetAtIP("echo", "node1", "10.0.0.1", nil) }, ErrNotFound},
		{"GetAtIPTimeOut 错误IP", func() ([]byte, error) {
			return s.GetAtIPTimeOut(200*time.Millisecond, "echo", "node1", "10.0.0.1", nil)
		}, ErrNotFound},
		{"GetAtIPContext 错误IP", func() ([]byte, error) {
			return s.GetAtIPContext(context.Background(), "echo", "node1", "10.0.0.1", nil)
		}, ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rsp, err := tc.call()
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("期望 %v，实际 %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("期望成功，实际 %v", err)
			}
			if len(rsp) != 1 {
				t.Fatalf("应答长度 = %d，期望 1", len(rsp))
			}
		})
	}

	// 已取消 ctx → context.Canceled。
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.GetAtIPContext(dead, "echo", "node1", ip, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 应返回 context.Canceled，实际 %v", err)
	}
}

func TestServersSetErrors(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	if _, err := s.Set(nil, "n", []byte("x"), nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil ClientInfo 应返回 ErrInvalidArgument，实际 %v", err)
	}
	if _, err := s.Set(&ClientInfo{Name: "node1"}, "n", nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("空 Addr 应返回 ErrInvalidArgument，实际 %v", err)
	}
	info := &ClientInfo{Name: "node1", Addr: &net.UDPAddr{IP: net.ParseIP("10.1.2.3"), Port: 1234}}
	if _, err := s.Set(info, "", nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("空 label 应返回 ErrInvalidArgument，实际 %v", err)
	}
	if _, err := s.Set(info, "n", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知会话应返回 ErrNotFound，实际 %v", err)
	}
}

// TestServersNoticeAllAndPartial：覆盖 NoticeAll 空/多目标与部分失败（ErrNoticePartial）。
func TestServersNoticeAllAndPartial(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)

	// 无在线客户端。
	if _, err := s.NoticeAll("n", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("无在线客户端 NoticeAll 应返回 ErrNotFound，实际 %v", err)
	}
	if _, err := s.Notice("node1", "", nil, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("空 label 应返回 ErrInvalidArgument，实际 %v", err)
	}

	var got int64
	const nodes = 3
	for i := 0; i < nodes; i++ {
		name := "n" + string(rune('1'+i))
		c := startTestClient(t, serverAddr(s), shortClientOpts(WithName(name))...)
		if err := c.NoticeHandleFunc("n", func(*Client, []byte) { atomic.AddInt64(&got, 1) }); err != nil {
			t.Fatalf("注册 notice: %v", err)
		}
		if !waitConnected(t, c, 2*time.Second) {
			t.Fatalf("客户端 %s 未完成握手", name)
		}
	}
	if !waitCondition(t, 2*time.Second, "3 个节点在线", func() bool { return len(s.OnLineTable()) == nodes }) {
		t.Fatalf("在线数 = %d，期望 %d", len(s.OnLineTable()), nodes)
	}
	res, err := s.NoticeAll("n", []byte("all"), &NoticeRetry{MaxRetry: 1, RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("NoticeAll: %v (result=%+v)", err, res)
	}
	if res.Total != nodes || len(res.Acked) != nodes {
		t.Fatalf("NoticeAll 结果 = %+v，期望 total/acked=%d", res, nodes)
	}
	if !waitCondition(t, 2*time.Second, "客户端收到通知", func() bool { return atomic.LoadInt64(&got) == nodes }) {
		t.Fatalf("收到通知次数 = %d，期望 %d", atomic.LoadInt64(&got), nodes)
	}

	// 部分失败：人为插入一个写不出去的 session（非法地址）。
	var failed int64
	s.OnEvent(func(ev Event) {
		if ev.Type == EventDrop {
			atomic.AddInt64(&failed, 1)
		}
	})
	s.mu.Lock()
	dead := newServerSession(&net.UDPAddr{IP: net.ParseIP("10.255.255.1"), Port: 1}, "gone",
		bootstrapKeyFromSecret("x"), s.assemblyConfig())
	s.sessions[dead.addr] = dead
	if byName, ok := s.names["gone"]; ok {
		byName[dead.addr] = dead
	} else {
		s.names["gone"] = map[string]*serverSession{dead.addr: dead}
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.removeSessionLocked(dead.addr, dead)
		s.mu.Unlock()
	}()

	res, err = s.NoticeAll("n", []byte("partial"), &NoticeRetry{MaxRetry: 1, RetryInterval: 20 * time.Millisecond})
	if !errors.Is(err, ErrNoticePartial) {
		t.Fatalf("含不可达目标时应返回 ErrNoticePartial，实际 %v (result=%+v)", err, res)
	}
	if len(res.Failed) == 0 {
		t.Fatalf("部分失败结果应含 Failed 明细，实际 %+v", res)
	}
	if st := s.Stats(); st.NoticeFailed == 0 {
		t.Fatalf("NoticeFailed 应增长，实际 %+v", st)
	}
}

// TestServersReplyWriteFailure：会话地址不可达时，reply/heartbeat/ping 写入失败但不得 panic。
func TestServersReplyWriteFailure(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	dead := newServerSession(&net.UDPAddr{IP: net.ParseIP("10.255.255.1"), Port: 1},
		"dead", bootstrapKeyFromSecret("k"), s.assemblyConfig())

	s.replyCode(dead, commandPut, 42, stateCodeOK)
	s.handleHeartbeat(dead, 43)
	s.handlePing(dead, 44)

	if st := s.Stats(); st.PacketErrors == 0 {
		t.Fatalf("写入失败应计入 PacketErrors，实际 %+v", st)
	}
}

// ---- 客户端内部处理分支 ----

func TestClientHandleJobBranches(t *testing.T) {
	c := startTestClient(t, "127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	_ = c.Stop()
	_ = c.Start()

	// 坏包头（短包 / 垃圾字节）。
	short := &clientJob{buf: make([]byte, 8), n: 8, addr: &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}}
	c.handleJob(short)
	garbage := &clientJob{buf: make([]byte, 64), n: 64, addr: short.addr}
	for i := range garbage.buf {
		garbage.buf[i] = 0xff
	}
	c.handleJob(garbage)

	// bootstrap 头但指令不是 reply。
	buf, err := sealPacket(bootstrapKeyFromSecret(defaultSecret), wireMeta{
		Command: commandConnect, Name: "n", FragTotal: 1, Bootstrap: true,
	}, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造 bootstrap 包失败: %v", err)
	}
	c.handleJob(&clientJob{buf: buf, n: len(buf), addr: short.addr})

	// 非 bootstrap 但无会话 → 认证失败分支。
	wire, err := sealPacket(bootstrapKeyFromSecret(defaultSecret), wireMeta{
		Command: commandPut, Name: "n", FragTotal: 1, Bootstrap: true,
	}, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造包失败: %v", err)
	}
	c.mu.Lock()
	c.session = nil
	c.mu.Unlock()
	c.handleJob(&clientJob{buf: wire, n: len(wire), addr: short.addr})

	// 未知指令（auth 通不过 → 也走错误分支）。
	if st := c.Stats(); st.PacketErrors == 0 && st.AuthFailures == 0 {
		t.Fatalf("分支处理应产生错误或认证失败计数，实际 %+v", st)
	}
}

func TestClientReplyAndNoticeBranches(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		t.Fatal("会话不应为空")
	}

	// handleReply：坏负载 / 未知应答类型 / 无 pending。
	c.handleReply(1, []byte("not-json"))
	badRep, err := encodePayload(replyPayload{Type: byte(0x7f)}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码坏应答失败: %v", err)
	}
	c.handleReply(2, badRep)
	okRep, err := encodePayload(replyPayload{Type: uint8(commandGet), StateCode: stateCodeOK}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码应答失败: %v", err)
	}
	c.handleReply(999999, okRep)

	// handleGetRequest：空 label / 未注册 label / handler panic。
	emptyReq, err := encodePayload(getPayload{}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码空 get 失败: %v", err)
	}
	c.handleGetRequest(sess, 100, emptyReq)

	unregReq, err := encodePayload(getPayload{Label: "nope"}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码未注册 get 失败: %v", err)
	}
	c.handleGetRequest(sess, 101, unregReq)

	if err := c.GetHandleFunc("boom", func(*Client, []byte) (int, []byte) {
		panic("client get panic")
	}); err != nil {
		t.Fatalf("注册 boom: %v", err)
	}
	boomReq, err := encodePayload(getPayload{Label: "boom"}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码 boom get 失败: %v", err)
	}
	c.handleGetRequest(sess, 102, boomReq)

	// handleNotice：空 label / 未注册 label / 重复 msgID。
	emptyNotice, err := encodePayload(noticePayload{}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码空 notice 失败: %v", err)
	}
	c.handleNotice(sess, 200, emptyNotice)

	unregNotice, err := encodePayload(noticePayload{Label: "nope", Data: []byte("x")}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码未注册 notice 失败: %v", err)
	}
	c.handleNotice(sess, 201, unregNotice)

	var noticeCount int64
	if err := c.NoticeHandleFunc("dup", func(*Client, []byte) { atomic.AddInt64(&noticeCount, 1) }); err != nil {
		t.Fatalf("注册 dup notice: %v", err)
	}
	dupNotice, err := encodePayload(noticePayload{Label: "dup", Data: []byte("y")}, c.cfg.compression)
	if err != nil {
		t.Fatalf("编码 dup notice 失败: %v", err)
	}
	c.handleNotice(sess, 202, dupNotice)
	c.handleNotice(sess, 202, dupNotice) // 重复 msgID：只补 ACK，不再执行业务
	if got := atomic.LoadInt64(&noticeCount); got != 1 {
		t.Fatalf("重复 notice 应只执行 1 次，实际 %d", got)
	}
}

func TestClientSendPutTooLargeDropsItem(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithMaxMessage(1024), WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// 直接注入一条超长积压项，模拟历史数据/外部插入。
	msgID := int64(c.ids.nextID())
	huge := backlogItem{ID: msgID, Label: "p", Body: make([]byte, c.cfg.maxMessage+1)}
	if err := c.backlog.add(huge); err != nil {
		t.Fatalf("backlog.add: %v", err)
	}
	c.mu.Lock()
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	atomic.StoreInt32(&c.state, clientStateConnected)
	c.mu.Unlock()

	if !c.sendPut(huge) {
		t.Fatal("超长积压项应被丢弃并继续（返回 true）")
	}
	if got := c.backlog.len(); got != 0 {
		t.Fatalf("超长积压项应被删除，剩余 %d", got)
	}
}

func TestClientWriteMessageNotStarted(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()
	sess := &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	if err := c.writeMessage(sess, commandPut, 1, []byte("x")); !errors.Is(err, ErrNotStarted) {
		t.Fatalf("未 Start 时 writeMessage 应返回 ErrNotStarted，实际 %v", err)
	}
	// 超长消息 → ErrMessageTooLarge。
	if err := c.writeMessage(sess, commandPut, 2, make([]byte, c.cfg.maxMessage+1)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("超长消息应返回 ErrMessageTooLarge，实际 %v", err)
	}
}

// ---- 其它小分支 ----

func TestBacklogFileNameFallback(t *testing.T) {
	if got := backlogFileName(""); got != "client.udb" {
		t.Fatalf("空名称应回退为 client.udb，实际 %q", got)
	}
	if got := backlogFileName("node1"); got != "node1.udb" {
		t.Fatalf("名称应拼成 node1.udb，实际 %q", got)
	}
}

func TestRemoteErrorFormatting(t *testing.T) {
	re := &RemoteError{Status: StatusHandlerError, HandlerCode: HandlerNotFound}
	if got := re.Error(); !strings.Contains(got, "handler_error") || !strings.Contains(got, "2") {
		t.Fatalf("RemoteError.Error() = %q，应包含状态与业务码", got)
	}
	if !errors.Is(re, ErrRemoteError) {
		t.Fatal("RemoteError 应可 errors.Is(ErrRemoteError)")
	}
	if got := StatusCode(250).String(); got != "unknown" {
		t.Fatalf("未知状态码应返回 unknown，实际 %q", got)
	}
}
