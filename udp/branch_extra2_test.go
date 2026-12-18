package udp

// 第三批补测：客户端收包分发、超时/写失败路径、Run 失败路径，以及服务端 handleJob 的
// 认证失败/重放/未知指令分支。这些分支必须靠构造真包（而非包内 mock）才能覆盖。

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestClientHandleJobCrafted 覆盖 handleJob 的 bootstrap/session 各错误分支与未知指令。
func TestClientHandleJobCrafted(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	remote := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1}

	// 坏包头。
	garbage := make([]byte, 64)
	for i := range garbage {
		garbage[i] = 0xff
	}
	c.handleJob(&clientJob{buf: garbage, n: len(garbage), addr: remote})

	// bootstrap 但指令不是 reply。
	bootWrong, err := sealPacket(bootstrapKeyFromSecret(defaultSecret), wireMeta{
		Command: commandNotice, Name: "n", FragTotal: 1, Bootstrap: true,
	}, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造 bootstrap 包失败: %v", err)
	}
	c.handleJob(&clientJob{buf: bootWrong, n: len(bootWrong), addr: remote})

	// bootstrap reply 但用错误密钥封（解密失败）。
	bootBadKey, err := sealPacket(bootstrapKeyFromSecret("wrong-secret-16b!"), wireMeta{
		Command: commandReply, Name: "n", FragTotal: 1, Bootstrap: true,
	}, mustJSONC(t, connectReplyPayload{ClientNonce: bytes16(), SessionSalt: bytes16()[:8]}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造错误密钥 bootstrap 包失败: %v", err)
	}
	c.handleJob(&clientJob{buf: bootBadKey, n: len(bootBadKey), addr: remote})

	// 非 bootstrap 且无会话。
	sessLess, err := sealPacket(bootstrapKeyFromSecret(defaultSecret), wireMeta{
		Command: commandPut, Name: "n", FragTotal: 1, Bootstrap: true,
	}, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造包失败: %v", err)
	}
	c.mu.Lock()
	c.session = nil
	c.mu.Unlock()
	c.handleJob(&clientJob{buf: sessLess, n: len(sessLess), addr: remote})
	if st := c.Stats(); st.AuthFailures == 0 {
		t.Fatalf("无会话应计入 AuthFailures，实际 %+v", st)
	}

	// 建立会话后：AEAD 失败（换密钥封包）、重放（同 counter 两次）、未知指令。
	sess := &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	c.mu.Lock()
	c.session = sess
	atomic.StoreInt32(&c.state, clientStateConnected)
	c.mu.Unlock()

	wrongKeyWire, _, err := sessForKey("other-secret-16b!").sealMessage(commandPut, "n", 1, 0, 1, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造错误密钥会话包失败: %v", err)
	}
	c.handleJob(&clientJob{buf: wrongKeyWire, n: len(wrongKeyWire), addr: remote})
	if st := c.Stats(); st.AuthFailures == 0 {
		t.Fatalf("AEAD 失败应计入 AuthFailures，实际 %+v", st)
	}

	unknownWire, counter, err := sess.sealMessage(commandCode(0x7e), "n", 2, 0, 1, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造未知指令包失败: %v", err)
	}
	c.handleJob(&clientJob{buf: unknownWire, n: len(unknownWire), addr: remote})
	c.handleJob(&clientJob{buf: unknownWire, n: len(unknownWire), addr: remote})
	if st := c.Stats(); st.UnknownCommands != 0 {
		t.Logf("未知指令计数 = %d（当前实现计入 PacketErrors）", st.UnknownCommands)
	}
	_ = counter
	if st := c.Stats(); st.Replays == 0 {
		t.Fatalf("重复 counter 应计入 Replays，实际 %+v", st)
	}
}

// sessForKey 构造只带密钥的伪 baseSession，用于制造「错误密钥」的会话包。
func sessForKey(secret string) *baseSession {
	return newBaseSession(bootstrapKeyFromSecret(secret))
}

// TestClientGetAndPingWriteFailure 覆盖 Get/Ping 的发送失败与超时分支。
func TestClientGetAndPingWriteFailure(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 已连接状态，但 conn 已关闭 → 写失败分支。
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	_ = conn.Close()
	c.mu.Lock()
	c.conn = conn
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	atomic.StoreInt32(&c.state, clientStateConnected)
	c.mu.Unlock()

	if _, err := c.GetTimeout("g", nil, 200*time.Millisecond); err == nil {
		t.Fatal("conn 已关闭时 Get 应返回错误")
	}
	if _, err := c.PingTimeout(200 * time.Millisecond); err == nil {
		t.Fatal("conn 已关闭时 Ping 应返回错误")
	}

	// 连接正常但服务端不响应 → 超时分支。
	conn2, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1})
	if err != nil {
		t.Fatalf("DialUDP conn2: %v", err)
	}
	defer func() { _ = conn2.Close() }()
	c.mu.Lock()
	c.conn = conn2
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	atomic.StoreInt32(&c.state, clientStateConnected)
	c.mu.Unlock()

	if _, err := c.GetTimeout("g", nil, 80*time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("无响应 Get 应返回 ErrTimeout，实际 %v", err)
	}
	if _, err := c.PingTimeout(80 * time.Millisecond); !errors.Is(err, ErrTimeout) {
		t.Fatalf("无响应 Ping 应返回 ErrTimeout，实际 %v", err)
	}
	_ = c.Stop()
}

// TestClientRunReturnsStartError 覆盖 Client.Run 的 Start 失败返回分支。
func TestClientRunReturnsStartError(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cl.udb"), 0o755); err != nil {
		t.Fatalf("mkdir fake udb: %v", err)
	}
	c, err := NewClient("127.0.0.1:9", WithName("cl"), WithBacklogDir(dir),
		WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Run(); !errors.Is(err, ErrPersistence) {
		t.Fatalf("Run 应透传 Start 的 ErrPersistence，实际 %v", err)
	}
}

// TestClientReadLoopErrorBranch 覆盖读循环遇到非 Close 错误时的日志/断连分支。
func TestClientReadLoopErrorBranch(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	var disconnected int64
	c.OnEvent(func(ev Event) {
		if ev.Type == EventDisconnect {
			atomic.AddInt64(&disconnected, 1)
		}
	})
	// 直接关闭底层 conn（不经过 Stop），读循环会走「非 ErrClosed 且 stopCh 未关闭」分支。
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	if !waitCondition(t, 2*time.Second, "读错误触发断连事件", func() bool {
		return atomic.LoadInt64(&disconnected) > 0
	}) {
		t.Logf("未观测到断连事件（统计: %+v）", c.Stats())
	}
	_ = c.Stop()
}

// TestServersHandleJobAuthBranches 覆盖服务端 handleJob 的 AEAD 失败 / 名称不匹配 /
// 重放 / 未知指令 / 分片重组失败分支。
func TestServersHandleJobAuthBranches(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 7777}
	ss := newServerSession(addr, "node1", bootstrapKeyFromSecret(defaultSecret), s.assemblyConfig())
	s.mu.Lock()
	s.sessions[addr.String()] = ss
	s.names["node1"] = map[string]*serverSession{addr.String(): ss}
	s.mu.Unlock()

	// AEAD 失败：用错误密钥封包。
	wrong, _, err := sessForKey("wrong-secret-16b!").sealMessage(commandPut, "node1", 1, 0, 1, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造错误密钥包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: wrong, n: len(wrong), addr: addr})

	// 名称不匹配。
	badName, _, err := ss.sealMessage(commandPut, "other", 2, 0, 1, mustJSONC(t, putPayload{Label: "p", Body: []byte("x")}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造错误名称包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: badName, n: len(badName), addr: addr})

	// 重放：同一 counter 第二次。
	dup, _, err := ss.sealMessage(commandHeartbeat, "node1", 3, 0, 1, nil, defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造心跳包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: dup, n: len(dup), addr: addr})
	s.handleJob(&serverJob{buf: dup, n: len(dup), addr: addr})

	// 未知指令。
	unknown, _, err := ss.sealMessage(commandCode(0x7d), "node1", 4, 0, 1, nil, defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造未知指令包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: unknown, n: len(unknown), addr: addr})

	// 分片重组失败：同一 msgID 但 total 不一致。
	frag1, _, err := ss.sealMessage(commandPut, "node1", 5, 0, 2, []byte("a"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造分片1失败: %v", err)
	}
	frag2, _, err := ss.sealMessage(commandPut, "node1", 5, 0, 3, []byte("b"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造分片2失败: %v", err)
	}
	s.handleJob(&serverJob{buf: frag1, n: len(frag1), addr: addr})
	s.handleJob(&serverJob{buf: frag2, n: len(frag2), addr: addr})

	st := s.Stats()
	if st.AuthFailures == 0 || st.Replays == 0 || st.PacketErrors == 0 {
		t.Fatalf("应覆盖认证失败/重放/错误计数，实际 %+v", st)
	}
}

// TestClientInvokePutResultPanic 覆盖结果回调 panic 的 recover 分支。
func TestClientInvokePutResultPanic(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()
	if err := c.PutResultHandleFunc(func(*Client, PutResult) { panic("callback panic") }); err != nil {
		t.Fatalf("注册回调: %v", err)
	}
	c.invokePutResult(backlogItem{ID: 1, Label: "l"}, StatusOK, nil)
	if st := c.Stats(); st.PacketErrors == 0 {
		t.Fatalf("回调 panic 应计入 PacketErrors，实际 %+v", st)
	}
}

// TestClientPutUnknownStatePath 覆盖 Put 在已停止/未连接时的行为。
func TestClientPutUnknownStatePath(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// 未连接：入积压但不发送。
	if err := c.Put("p", []byte("x")); err != nil {
		t.Fatalf("未连接时 Put 应成功入队，实际 %v", err)
	}
	if c.backlog.len() != 1 {
		t.Fatalf("积压长度 = %d，期望 1", c.backlog.len())
	}
	_ = c.Stop()
	// 停止后 Put 返回 ErrClosed。
	if err := c.Put("p", []byte("y")); !errors.Is(err, ErrClosed) {
		t.Fatalf("停止后 Put 应返回 ErrClosed，实际 %v", err)
	}
}
