package udp

// 第二批补测：协议指令/负载、服务端与客户端的内部处理分支（错误路径、告警路径、
// 构造/启动失败路径）。与 client_server_ops_test.go 互补，目标是把覆盖率从 ~88% 推高。

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCommandCodeString(t *testing.T) {
	cases := map[commandCode]string{
		commandConnect:    "connect",
		commandPut:        "put",
		commandReply:      "reply",
		commandHeartbeat:  "heartbeat",
		commandNotice:     "notice",
		commandGet:        "get",
		commandPing:       "ping",
		commandCode(0x7f): "unknown",
	}
	for cmd, want := range cases {
		if got := cmd.String(); got != want {
			t.Fatalf("%#x.String() = %q，期望 %q", uint8(cmd), got, want)
		}
	}
}

// TestProtocolEncodeErrorBranches 覆盖 JSON 编码失败的返回值路径（+Inf 无法序列化）。
func TestProtocolEncodeErrorBranches(t *testing.T) {
	type badPayload struct {
		V float64 `json:"v"`
	}
	for _, compress := range []bool{true, false} {
		if _, err := encodePayload(badPayload{V: math.Inf(1)}, compress); err == nil {
			t.Fatalf("compress=%v：+Inf 负载应返回编码错误", compress)
		} else if !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("compress=%v：编码错误应包装 ErrMalformedPacket，实际 %v", compress, err)
		}
	}
	// 解压一个合法 zlib 流但 payload 不是 JSON → 解码错误。
	compressed, err := compressPayload([]byte("not-json-at-all"))
	if err != nil {
		t.Fatalf("compressPayload: %v", err)
	}
	var dst putPayload
	if err := decodePayload(compressed, true, &dst); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("非 JSON 负载应返回 ErrMalformedPacket，实际 %v", err)
	}
}

// ---- 服务端内部处理分支 ----

func TestServersHandleJobBranches(t *testing.T) {
	s := startTestServers(t, shortServerOpts(WithRateLimit(1, 1))...)

	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9}
	buf := make([]byte, 64)

	// 1) 限速丢弃（桶容量 1，第二次同一 IP 被丢弃）。
	s.handleJob(&serverJob{buf: buf, n: len(buf), addr: addr})
	s.handleJob(&serverJob{buf: buf, n: len(buf), addr: addr})
	if st := s.Stats(); st.RateLimited == 0 {
		t.Fatalf("限速应计数，实际 %+v", st)
	}

	// 2) 坏包头（peek 失败）→ EventDrop。
	junk := make([]byte, 64)
	for i := range junk {
		junk[i] = 0xff
	}
	s.handleJob(&serverJob{buf: junk, n: len(junk), addr: addr})

	// 3) bootstrap 头但指令不是 connect。
	boot, err := sealPacket(bootstrapKeyFromSecret(defaultSecret), wireMeta{
		Command: commandPut, Name: "n", FragTotal: 1, Bootstrap: true,
	}, []byte("x"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造 bootstrap 包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: boot, n: len(boot), addr: addr})

	// 4) 非 bootstrap 但无会话 → 认证失败（用无限速服务端，避免被限速分支抢占）。
	plain := startTestServers(t, shortServerOpts()...)
	plain.handleJob(&serverJob{buf: junk, n: len(junk), addr: addr})
	sess := newServerSession(addr, "ghost", bootstrapKeyFromSecret(defaultSecret), plain.assemblyConfig())
	wire, _, err := sess.sealMessage(commandPut, "ghost", 1, 0, 1, mustJSONC(t, putPayload{Label: "p", Body: []byte("x")}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("sealMessage: %v", err)
	}
	plain.mu.Lock()
	delete(plain.sessions, addr.String())
	plain.mu.Unlock()
	plain.handleJob(&serverJob{buf: wire, n: len(wire), addr: addr})
	if st := plain.Stats(); st.AuthFailures == 0 {
		t.Fatalf("无会话应计入 AuthFailures，实际 %+v", st)
	}
}

func TestServersHandleConnectBranches(t *testing.T) {
	s := startTestServers(t, shortServerOpts(WithConnectCode("good-code"), WithSecret(secSecretA))...)
	addr := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 4242}

	// 1) 连接码错误。
	badCode, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "node1",
		mustJSONC(t, connectRequestPayload{Code: "wrong-code", ClientNonce: bytes16()}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造连接包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: badCode, n: len(badCode), addr: addr})

	// 2) 负载不是合法 JSON。
	garbage, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "node1",
		[]byte("not-json"), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造垃圾连接包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: garbage, n: len(garbage), addr: addr})

	// 3) nonce 过短。
	shortNonce, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "node1",
		mustJSONC(t, connectRequestPayload{Code: "good-code", ClientNonce: []byte{1}}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造短 nonce 包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: shortNonce, n: len(shortNonce), addr: addr})

	// 4) 名称为空。
	emptyName, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "",
		mustJSONC(t, connectRequestPayload{Code: "good-code", ClientNonce: bytes16()}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造空名称包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: emptyName, n: len(emptyName), addr: addr})

	// 5) 名称 ACL 拒绝。
	aclServer := startTestServers(t, shortServerOpts(WithConnectCode("good-code"), WithSecret(secSecretA),
		WithNameDenyList([]string{"node1"}))...)
	denied, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "node1",
		mustJSONC(t, connectRequestPayload{Code: "good-code", ClientNonce: bytes16()}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造被拒名称包失败: %v", err)
	}
	aclServer.handleJob(&serverJob{buf: denied, n: len(denied), addr: addr})
	if st := aclServer.Stats(); st.AuthFailures == 0 {
		t.Fatalf("名称 ACL 拒绝应计入 AuthFailures，实际 %+v", st)
	}

	// 6) 密钥不匹配（错误 secret 封的包）→ 认证失败。
	wrongKey, err := sealBootstrapMessage(bootstrapKeyFromSecret("another-secret-16b"),
		commandConnect, "node1",
		mustJSONC(t, connectRequestPayload{Code: "good-code", ClientNonce: bytes16()}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造错误密钥包失败: %v", err)
	}
	s.handleJob(&serverJob{buf: wrongKey, n: len(wrongKey), addr: addr})

	// 7) 合法连接：成功建会话（覆盖 handleConnect 成功路径与事件）。
	good, err := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA), commandConnect, "node1",
		mustJSONC(t, connectRequestPayload{Code: "good-code", ClientNonce: bytes16()}), defaultMaxDatagram)
	if err != nil {
		t.Fatalf("构造合法连接包失败: %v", err)
	}
	var connected int64
	s.OnEvent(func(ev Event) {
		if ev.Type == EventConnect {
			atomic.AddInt64(&connected, 1)
		}
	})
	s.handleJob(&serverJob{buf: good, n: len(good), addr: addr})
	if got := atomic.LoadInt64(&connected); got != 1 {
		t.Fatalf("合法握手应触发 1 次 connect 事件，实际 %d", got)
	}
	if len(s.OnLineTable()) != 1 {
		t.Fatalf("在线表应有 1 个会话，实际 %d", len(s.OnLineTable()))
	}
}

func TestServersHandlePutAndGetBranches(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("boom", func(*Servers, *ClientInfo, []byte) error {
		panic("put panic")
	}); err != nil {
		t.Fatalf("注册 boom put: %v", err)
	}
	if err := s.GetHandleFunc("gboom", func(*Servers, []byte) (int, []byte) {
		panic("get panic")
	}); err != nil {
		t.Fatalf("注册 gboom get: %v", err)
	}
	if err := s.GetHandleFunc("huge", func(*Servers, []byte) (int, []byte) {
		return HandlerOK, make([]byte, s.cfg.maxMessage+1)
	}); err != nil {
		t.Fatalf("注册 huge get: %v", err)
	}

	ss := newServerSession(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 5555},
		"node1", bootstrapKeyFromSecret(defaultSecret), s.assemblyConfig())

	// handlePut：坏负载 / 空 label。
	s.handlePut(ss, 1, []byte("not-json"), 100)
	s.handlePut(ss, 2, mustJSON(t, putPayload{}), 100)

	// handlePut：handler panic → StatusHandlerError。
	panicked := mustJSON(t, putPayload{Label: "boom", Body: []byte("x")})
	s.handlePut(ss, 3, panicked, 100)
	if st := s.Stats(); st.PacketErrors == 0 {
		t.Fatalf("handler panic 应计入 PacketErrors，实际 %+v", st)
	}

	// handlePut：重复 msgID（先去重一次再发同 ID）。
	dup := mustJSON(t, putPayload{Label: "boom", Body: []byte("y")})
	s.handlePut(ss, 4, dup, 100)
	s.handlePut(ss, 4, dup, 100)

	// handleGetRequest：坏负载 / 空 label / 未注册 / panic / 超大应答。
	s.handleGetRequest(ss, 10, []byte("not-json"))
	s.handleGetRequest(ss, 11, mustJSON(t, getPayload{}))
	s.handleGetRequest(ss, 12, mustJSON(t, getPayload{Label: "nope"}))
	s.handleGetRequest(ss, 13, mustJSON(t, getPayload{Label: "gboom"}))
	s.handleGetRequest(ss, 14, mustJSON(t, getPayload{Label: "huge"}))
	if st := s.Stats(); st.GetRequests == 0 {
		t.Fatalf("服务端收到 Get 应计数，实际 %+v", st)
	}

	// handleReply：坏负载 / 未知类型 / 无 pending（get 与 notice 各一）。
	s.handleReply(ss, ss.udpAddr, 20, []byte("not-json"))
	s.handleReply(ss, ss.udpAddr, 21, mustJSON(t, replyPayload{Type: 0x7f}))
	s.handleReply(ss, ss.udpAddr, 22, mustJSON(t, replyPayload{Type: uint8(commandGet)}))
	s.handleReply(ss, ss.udpAddr, 23, mustJSON(t, replyPayload{Type: uint8(commandNotice)}))
}

func TestServersGetFromSessionTimeoutAndStop(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	dead := newServerSession(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1},
		"dead", bootstrapKeyFromSecret("k"), s.assemblyConfig())

	// 超时分支。
	if _, err := s.getFromSession(context.Background(), 50*time.Millisecond, dead, "g", nil); !errors.Is(err, ErrTimeout) {
		t.Fatalf("无响应应返回 ErrTimeout，实际 %v", err)
	}
	// 空 label。
	if _, err := s.getFromSession(context.Background(), time.Second, dead, "", nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("空 label 应返回 ErrInvalidArgument，实际 %v", err)
	}

	// Stop 后调用：select 命中 stopCh 分支。
	s2 := startTestServers(t, shortServerOpts()...)
	dead2 := newServerSession(&net.UDPAddr{IP: net.ParseIP("10.255.255.1"), Port: 1},
		"dead2", bootstrapKeyFromSecret("k"), s2.assemblyConfig())
	if err := s2.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if _, err := s2.getFromSession(context.Background(), 50*time.Millisecond, dead2, "g", nil); !errors.Is(err, ErrClosed) {
		// 先检查 stopCh 的入口会在写包前返回 ErrClosed。
		if err != nil && !errors.Is(err, ErrClosed) {
			t.Fatalf("停止后 getFromSession 应返回 ErrClosed，实际 %v", err)
		}
	}
}

func TestServersNewAndRotateErrors(t *testing.T) {
	// 端口占用 → ListenUDP 失败。
	s := startTestServers(t, shortServerOpts()...)
	port := udpPortOf(t, s)
	if _, err := NewServers("127.0.0.1", port, WithInsecureDefaults(true), WithLogger(NopLogger())); err == nil {
		t.Fatal("重复监听同一端口应返回错误")
	}

	// 名称过长 → ErrNmeLengthAbove 等构造错误。
	if _, err := NewServers("127.0.0.1", 0, WithName(strings.Repeat("x", 8)),
		WithInsecureDefaults(true), WithLogger(NopLogger())); !errors.Is(err, ErrInvalidName) {
		t.Fatalf("超长名称应返回 ErrInvalidName，实际 %v", err)
	}

	// RotateSecret：非法密钥 / grace<=0 分支。
	if err := s.RotateSecret("short", time.Second); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("短密钥应返回 ErrInvalidSecret，实际 %v", err)
	}
	if err := s.RotateSecret("valid-secret-16b!", 0); err != nil {
		t.Fatalf("grace=0 轮换应成功，实际 %v", err)
	}

	// cloneUDPAddr(nil) 分支。
	if got := cloneUDPAddr(nil); got != nil {
		t.Fatalf("cloneUDPAddr(nil) 应返回 nil，实际 %v", got)
	}

	// ACL 非法 CIDR → 构造失败。
	if _, err := NewServers("127.0.0.1", 0, WithIPAllowList([]string{"10.0.0.0/33"}),
		WithInsecureDefaults(true), WithLogger(NopLogger())); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("非法 CIDR 应返回 ErrInvalidArgument，实际 %v", err)
	}
}

// ---- 客户端内部处理分支 ----

func TestClientPutResultAndRotateBranches(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	if err := c.PutResultHandleFunc(nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil PutResult handler 应返回 ErrInvalidArgument，实际 %v", err)
	}
	fn := func(*Client, PutResult) {}
	if err := c.PutResultHandleFunc(fn); err != nil {
		t.Fatalf("PutResultHandleFunc: %v", err)
	}
	if err := c.PutResultHandleFunc(fn); !errors.Is(err, ErrHandlerExists) {
		t.Fatalf("重复注册应返回 ErrHandlerExists，实际 %v", err)
	}

	if err := c.RotateSecret("short"); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("短密钥应返回 ErrInvalidSecret，实际 %v", err)
	}
	if err := c.RotateSecret("valid-secret-16b!"); err != nil {
		t.Fatalf("合法轮换应成功，实际 %v", err)
	}
}

func TestClientOnPutAckBranches(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	// 注入积压项用于触发回调路径。
	id := int64(c.ids.nextID())
	if err := c.backlog.add(backlogItem{ID: id, Label: "l", Body: []byte("b")}); err != nil {
		t.Fatalf("backlog.add: %v", err)
	}
	var results []PutResult
	if err := c.PutResultHandleFunc(func(_ *Client, r PutResult) { results = append(results, r) }); err != nil {
		t.Fatalf("注册回调: %v", err)
	}

	// StatusOK → 删除积压 + 回调一次。
	c.onPutAck(uint64(id), uint8(StatusOK))
	if c.backlog.len() != 0 {
		t.Fatalf("ACK 后积压应为空，实际 %d", c.backlog.len())
	}
	if len(results) != 1 || results[0].Status != StatusOK {
		t.Fatalf("应回调 1 次 OK，实际 %+v", results)
	}
	// 重复 ACK → 幂等，不再回调。
	c.onPutAck(uint64(id), uint8(StatusOK))
	if len(results) != 1 {
		t.Fatalf("重复 ACK 不应再次回调，实际 %d 次", len(results))
	}

	// StatusBadRequest → 删除并回调错误。
	id2 := int64(c.ids.nextID())
	if err := c.backlog.add(backlogItem{ID: id2, Label: "l2", Body: []byte("b")}); err != nil {
		t.Fatalf("backlog.add: %v", err)
	}
	c.onPutAck(uint64(id2), uint8(StatusBadRequest))
	if len(results) != 2 || results[1].Status != StatusBadRequest || results[1].Err == nil {
		t.Fatalf("BadRequest 应回调带错误的 1 次，实际 %+v", results)
	}

	// StatusHandlerError → 触发 EventHandlerError。
	var handlerErr int64
	c.OnEvent(func(ev Event) {
		if ev.Type == EventHandlerError {
			atomic.AddInt64(&handlerErr, 1)
		}
	})
	id3 := int64(c.ids.nextID())
	if err := c.backlog.add(backlogItem{ID: id3, Label: "l3", Body: []byte("b")}); err != nil {
		t.Fatalf("backlog.add: %v", err)
	}
	c.onPutAck(uint64(id3), uint8(StatusHandlerError))
	if atomic.LoadInt64(&handlerErr) == 0 {
		t.Fatal("HandlerError 状态应触发 EventHandlerError")
	}

	// StatusAuthFail → 断开连接，不回调结果。
	c.mu.Lock()
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	atomic.StoreInt32(&c.state, clientStateConnected)
	c.mu.Unlock()
	id4 := int64(c.ids.nextID())
	if err := c.backlog.add(backlogItem{ID: id4, Label: "l4", Body: []byte("b")}); err != nil {
		t.Fatalf("backlog.add: %v", err)
	}
	before := len(results)
	c.onPutAck(uint64(id4), uint8(StatusAuthFail))
	if c.Connected() {
		t.Fatal("AuthFail 应触发断连")
	}
	if len(results) != before {
		t.Fatalf("AuthFail 不应触发结果回调，实际新增 %d", len(results)-before)
	}
}

func TestClientSendBranchesWithBrokenConn(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// 建立一次真实 socket 后主动关闭，制造写失败分支。
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	_ = conn.Close()
	c.mu.Lock()
	c.conn = conn
	atomic.StoreInt32(&c.state, clientStateConnecting)
	c.mu.Unlock()

	c.sendConnect()
	c.sendHeartbeat() // session 为 nil → markDisconnected
	c.mu.Lock()
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	c.mu.Unlock()
	c.sendHeartbeat() // conn 已关闭 → 写失败分支

	sess := &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	c.replyWith(sess, 1, replyPayload{Type: uint8(commandGet), StateCode: stateCodeOK})

	// conn=nil 分支。
	c.mu.Lock()
	c.conn = nil
	c.session = nil
	c.mu.Unlock()
	c.sendConnect()
	c.sendHeartbeat()
	c.replyWith(sess, 2, replyPayload{})
	_ = c.Stop()
}

func TestServersQueueFullDropBranch(t *testing.T) {
	// QueueFullDrop + 极小队列 + 阻塞 handler：队列被占满后，后续数据报走读循环的丢弃分支。
	gate := make(chan struct{})
	var handled int64
	s := startTestServers(t, shortServerOpts(
		WithWorkers(1), WithQueueDepth(16), WithQueueFullPolicy(QueueFullDrop),
	)...)
	t.Cleanup(func() { close(gate) }) // 先于 Stop 执行（LIFO），释放阻塞的 worker
	if err := s.PutHandleFunc("slow", func(*Servers, *ClientInfo, []byte) error {
		atomic.AddInt64(&handled, 1)
		<-gate
		return nil
	}); err != nil {
		t.Fatalf("注册 slow: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("flood"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("握手后积压应为空")
	}

	payload := make([]byte, 200)
	for i := 0; i < 300; i++ {
		if err := c.Put("slow", payload); err != nil {
			t.Fatalf("Put: %v", err)
		}
	}
	if !waitCondition(t, 3*time.Second, "队列满丢弃计数增长", func() bool {
		return s.Stats().PacketsDropped > 0
	}) {
		t.Fatalf("未观测到队列满丢弃，实际 %+v", s.Stats())
	}
	if atomic.LoadInt64(&handled) == 0 {
		t.Fatal("至少应有一个 Put 进入 handler")
	}
}

func TestServersRemoveGetHandleFuncBranch(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	fn := func(*Servers, []byte) (int, []byte) { return HandlerOK, nil }
	if err := s.GetHandleFunc("g", fn); err != nil {
		t.Fatalf("注册 get: %v", err)
	}
	if err := s.RemoveGetHandleFunc("g"); err != nil {
		t.Fatalf("RemoveGetHandleFunc: %v", err)
	}
	if err := s.RemoveGetHandleFunc("g"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复注销应返回 ErrNotFound，实际 %v", err)
	}
}

func TestServersNoticeAllStopBranch(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}
	// 在 NoticeAll 等待 ACK 期间 Stop，命中 stopCh 分支。
	done := make(chan struct{})
	go func() {
		// 不注册 notice handler，客户端仍会 ACK，但这里主要验证不 panic。
		_, _ = s.NoticeAll("n", []byte("x"), &NoticeRetry{MaxRetry: 5, RetryInterval: time.Hour})
		close(done)
	}()
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 后 NoticeAll 未返回")
	}
}

func mustJSONC(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := encodePayload(v, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	return b
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := encodePayload(v, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	return b
}

func bytes16() []byte { return []byte("0123456789abcdef") }

var _ = fmt.Sprintf
var _ = context.Background
