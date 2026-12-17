package udp

// §4.2 安全（SEC-01 ~ SEC-09）测试：
// 随机源、默认凭据失败、凭据不进线上/日志、挑战应答双向认证、限速、黑白名单、密钥轮换。

import (
	"bytes"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	secSecretA    = "0123456789abcdef" // 16B
	secSecretB    = "fedcba9876543210" // 16B
	secSecretWeak = "short-secret"     // 12B < minSecretLen
	secConnect    = "sec-connect-code"
	secServerName = "center"
)

// secRecordingLogger 收集日志行，用于断言凭据不外泄（SEC-05）。
type secRecordingLogger struct {
	mu    sync.Mutex
	lines []string
}

func (l *secRecordingLogger) append(level, format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, level+" "+format)
	for _, a := range args {
		if s, ok := a.(string); ok {
			l.lines = append(l.lines, level+" "+s)
		}
	}
}

func (l *secRecordingLogger) Debugf(format string, args ...interface{}) {
	l.append("debug", format, args...)
}
func (l *secRecordingLogger) Infof(format string, args ...interface{}) {
	l.append("info", format, args...)
}
func (l *secRecordingLogger) Warnf(format string, args ...interface{}) {
	l.append("warn", format, args...)
}
func (l *secRecordingLogger) Errorf(format string, args ...interface{}) {
	l.append("error", format, args...)
}

func (l *secRecordingLogger) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.lines))
	copy(out, l.lines)
	return out
}

func TestSEC01RandomSourcesDistinct(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		b, err := randomBytes(16)
		if err != nil {
			t.Fatalf("randomBytes: %v", err)
		}
		key := string(b)
		if _, ok := seen[key]; ok {
			t.Fatal("randomBytes 出现重复值")
		}
		seen[key] = struct{}{}
	}
}

func TestSEC02InsecureDefaultsRejected(t *testing.T) {
	if _, err := NewServers("127.0.0.1", 0, WithLogger(NopLogger())); !errors.Is(err, ErrInsecureDefaults) {
		t.Fatalf("默认凭据的 NewServers 应返回 ErrInsecureDefaults，实际 %v", err)
	}
	if _, err := NewClient("127.0.0.1:9", WithLogger(NopLogger())); !errors.Is(err, ErrInsecureDefaults) {
		t.Fatalf("默认凭据的 NewClient 应返回 ErrInsecureDefaults，实际 %v", err)
	}
	// 只改一半仍不安全。
	if _, err := NewServers("127.0.0.1", 0, WithSecret(secSecretA), WithLogger(NopLogger())); !errors.Is(err, ErrInsecureDefaults) {
		t.Fatalf("仅配置 secret 仍应拒绝（connectCode 还是默认值），实际 %v", err)
	}
	// 显式允许可用于测试/开发。
	s, err := NewServers("127.0.0.1", 0, WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("WithInsecureDefaults(true) 应允许构造: %v", err)
	}
	_ = s.Stop()
	if _, err = NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger())); err != nil {
		t.Fatalf("WithInsecureDefaults(true) 应允许客户端构造: %v", err)
	}
	// 弱密钥直接拒绝。
	if _, err := NewServers("127.0.0.1", 0, WithSecret(secSecretWeak), WithLogger(NopLogger())); !errors.Is(err, ErrInvalidSecret) {
		t.Fatalf("弱密钥应返回 ErrInvalidSecret，实际 %v", err)
	}
	if len(defaultSecret) < minSecretLen {
		t.Fatalf("默认 secret 长度 %d < %d", len(defaultSecret), minSecretLen)
	}
}

// TestSEC03CredentialsEncryptedOnWire：连接码只在 AEAD 密文里，线上看不到明文（SEC-03）。
func TestSEC03CredentialsEncryptedOnWire(t *testing.T) {
	payload, err := encodePayload(connectRequestPayload{
		Code:        secConnect,
		ClientNonce: bytes.Repeat([]byte{7}, 16),
	}, false)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	key := bootstrapKeyFromSecret(secSecretA)
	wire, err := sealBootstrapMessage(key, commandConnect, "node1", payload, defaultMaxDatagram)
	if err != nil {
		t.Fatalf("sealBootstrapMessage: %v", err)
	}
	if bytes.Contains(wire, []byte(secConnect)) {
		t.Fatal("连接码以明文出现在线格式数据报中")
	}
	if bytes.Contains(wire, []byte(secSecretA)) {
		t.Fatal("secret 以明文出现在线格式数据报中")
	}
	pkt, err := openPacket(key, true, wire, len(wire))
	if err != nil {
		t.Fatalf("openPacket: %v", err)
	}
	var req connectRequestPayload
	if err := decodePayload(pkt.Data, false, &req); err != nil {
		t.Fatalf("decodePayload: %v", err)
	}
	if req.Code != secConnect {
		t.Fatalf("解密后的连接码 = %q", req.Code)
	}
}

// TestSEC05LogsDoNotLeakCredentials：日志不得包含 secret / connectCode（SEC-05）。
func TestSEC05LogsDoNotLeakCredentials(t *testing.T) {
	rec := &secRecordingLogger{}
	s := startTestServers(t, WithLogger(rec), WithConnectCode(secConnect), WithSecret(secSecretA), WithName(secServerName))
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), WithLogger(rec), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("node1"))
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成握手")
	}
	if err := c.Put("put", []byte("x")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitBacklogDrained(t, c, 2*time.Second) {
		t.Fatal("Put 未确认")
	}
	for _, line := range rec.snapshot() {
		if strings.Contains(line, secSecretA) {
			t.Fatalf("日志泄漏 secret: %q", line)
		}
		if strings.Contains(line, secConnect) {
			t.Fatalf("日志泄漏 connectCode: %q", line)
		}
	}
}

// TestSEC06ServerIdentityChecks：客户端校验服务端回显 nonce 与可选服务端名称（SEC-03/06）。
func TestSEC06ServerIdentityChecks(t *testing.T) {
	c, err := NewClient("127.0.0.1:9",
		WithConnectCode(secConnect),
		WithSecret(secSecretA),
		WithServerName(secServerName),
		WithLogger(NopLogger()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	// 手工准备一次「握手中」状态，再喂入伪造应答。
	nonce := bytes.Repeat([]byte{9}, 16)
	c.secretMu.Lock()
	c.pendingNonce = nonce
	c.pendingSecret = secSecretA
	c.secretMu.Unlock()

	salt, _ := randomBytes(wireSaltSize)
	forge := func(replyNonce []byte, serverName string) []byte {
		payload, encErr := encodePayload(connectReplyPayload{
			ClientNonce: replyNonce,
			SessionSalt: salt,
			ServerName:  serverName,
		}, c.cfg.compression)
		if encErr != nil {
			t.Fatalf("编码伪造应答失败: %v", encErr)
		}
		_, sealErr := sealBootstrapMessage(bootstrapKeyFromSecret(secSecretA),
			commandReply, secServerName, payload, defaultMaxDatagram)
		if sealErr != nil {
			t.Fatalf("封伪造应答失败: %v", sealErr)
		}
		return payload
	}

	// 1) nonce 不匹配 → 拒绝。
	c.handleConnectReply(secSecretA, forge([]byte("wrongnonce000000"), secServerName))
	if c.Connected() {
		t.Fatal("nonce 校验失败时不应进入已连接状态")
	}
	if c.Stats().AuthFailures == 0 {
		t.Fatal("nonce 校验失败应计入 AuthFailures")
	}

	// 2) nonce 正确但服务端名称不符 → 拒绝。
	c.secretMu.Lock()
	c.pendingNonce = nonce
	c.pendingSecret = secSecretA
	c.secretMu.Unlock()
	c.handleConnectReply(secSecretA, forge(nonce, "imposter"))
	if c.Connected() {
		t.Fatal("服务端名称不符时不应进入已连接状态")
	}

	// 3) nonce + 名称都正确 → 接受。
	c.secretMu.Lock()
	c.pendingNonce = nonce
	c.pendingSecret = secSecretA
	c.secretMu.Unlock()
	c.handleConnectReply(secSecretA, forge(nonce, secServerName))
	if !c.Connected() {
		t.Fatal("合法应答应完成握手")
	}
	c.mu.RLock()
	hasSession := c.session != nil
	c.mu.RUnlock()
	if !hasSession {
		t.Fatal("合法应答后应建立会话")
	}

	// 防重放：已连接后再喂入同一应答不应回退会话密钥（函数应直接忽略）。
	c.handleConnectReply(secSecretA, forge(nonce, secServerName))
}

// TestSEC07RateLimit：超过每 IP 令牌桶的包被丢弃并计入 RateLimited，窗口恢复后正常通信（SEC-07）。
func TestSEC07RateLimit(t *testing.T) {
	s := startTestServers(t, WithRateLimit(1000, 10), WithConnectCode(secConnect), WithSecret(secSecretA))
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}

	raw, err := net.Dial("udp", serverAddr(s))
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer func() { _ = raw.Close() }()
	garbage := bytes.Repeat([]byte{0xff}, 64)
	for i := 0; i < 40; i++ {
		if _, err := raw.Write(garbage); err != nil {
			t.Fatalf("raw write: %v", err)
		}
	}
	if !waitCondition(t, time.Second, "限速丢弃计数增长", func() bool {
		return s.Stats().RateLimited > 0
	}) {
		t.Fatalf("限速计数未增长: %+v", s.Stats())
	}

	// 令牌桶 1000/s 补充，稍等即可恢复；合法客户端必须仍能接入。
	time.Sleep(50 * time.Millisecond)
	c := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("node1"))
	if !waitConnected(t, c, 3*time.Second) {
		t.Fatalf("限速窗口恢复后客户端仍无法握手: %+v", s.Stats())
	}
	if err := c.Put("put", []byte("after-limit")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitBacklogDrained(t, c, 2*time.Second) {
		t.Fatal("限速恢复后 Put 未确认")
	}
}

// TestSEC08ACL：IP/名称黑白名单（deny 优先，allow 为空不限制）（SEC-08）。
func TestSEC08ACL(t *testing.T) {
	t.Run("IP 黑名单拒绝本机", func(t *testing.T) {
		s := startTestServers(t, WithIPDenyList([]string{"127.0.0.1"}), WithConnectCode(secConnect), WithSecret(secSecretA))
		c := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA))
		if waitConnected(t, c, time.Second) {
			t.Fatal("黑名单 IP 不应握手成功")
		}
		if s.Stats().AuthFailures == 0 {
			t.Fatalf("ACL 拒绝应计入 AuthFailures: %+v", s.Stats())
		}
	})

	t.Run("IP 白名单不含本机则拒绝", func(t *testing.T) {
		s := startTestServers(t, WithIPAllowList([]string{"10.0.0.0/8"}), WithConnectCode(secConnect), WithSecret(secSecretA))
		c := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA))
		if waitConnected(t, c, time.Second) {
			t.Fatal("不在白名单的 IP 不应握手成功")
		}
	})

	t.Run("IP 白名单包含本机则放行", func(t *testing.T) {
		s := startTestServers(t, WithIPAllowList([]string{"127.0.0.1/32"}),
			WithConnectCode(secConnect), WithSecret(secSecretA))
		if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
			t.Fatalf("注册 put: %v", err)
		}
		c := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("node1"))
		if !waitConnected(t, c, 2*time.Second) {
			t.Fatal("白名单内的 IP 应握手成功")
		}
		if err := c.Put("put", []byte("acl-ok")); err != nil {
			t.Fatalf("Put: %v", err)
		}
		if !waitBacklogDrained(t, c, 2*time.Second) {
			t.Fatal("白名单场景 Put 未确认")
		}
	})

	t.Run("名称黑名单拒绝", func(t *testing.T) {
		s := startTestServers(t, WithNameDenyList([]string{"bad"}),
			WithConnectCode(secConnect), WithSecret(secSecretA))
		bad := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("bad"))
		if waitConnected(t, bad, time.Second) {
			t.Fatal("黑名单名称不应握手成功")
		}
		good := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("good"))
		if !waitConnected(t, good, 2*time.Second) {
			t.Fatal("未在黑名单的名称应可握手")
		}
	})

	t.Run("名称白名单只放行指定名称", func(t *testing.T) {
		s := startTestServers(t, WithNameAllowList([]string{"good"}),
			WithConnectCode(secConnect), WithSecret(secSecretA))
		bad := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("bad"))
		if waitConnected(t, bad, time.Second) {
			t.Fatal("白名单外的名称不应握手成功")
		}
		good := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("good"))
		if !waitConnected(t, good, 2*time.Second) {
			t.Fatal("白名单内的名称应可握手")
		}
	})

	t.Run("非法 ACL 条目构造失败", func(t *testing.T) {
		if _, err := NewServers("127.0.0.1", 0, WithIPAllowList([]string{"not-an-ip"}),
			WithConnectCode(secConnect), WithSecret(secSecretA), WithLogger(NopLogger())); err == nil {
			t.Fatal("非法 ACL 条目应在构造时报错")
		}
	})
}

// TestSEC09SecretRotation：服务端宽限期轮换 + 客户端主动轮换（SEC-09）。
func TestSEC09SecretRotation(t *testing.T) {
	var delivered int64
	s := startTestServers(t, WithConnectCode(secConnect), WithSecret(secSecretA))
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error { atomic.AddInt64(&delivered, 1); return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("node1"))
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("初次握手失败")
	}
	if err := c.Put("put", []byte("before-rotate")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitBacklogDrained(t, c, 2*time.Second) {
		t.Fatal("轮换前 Put 未确认")
	}

	// 服务端轮换（旧密钥保留 2s）：已建立会话不受影响。
	if err := s.RotateSecret(secSecretB, 2*time.Second); err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	if err := c.Put("put", []byte("existing-session")); err != nil {
		t.Fatalf("轮换后已有会话 Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "已有会话仍可通信", func() bool { return atomic.LoadInt64(&delivered) >= 2 }) {
		t.Fatal("轮换后已有会话不应中断")
	}

	// 客户端主动轮换到新密钥：应自动重新握手成功。
	if err := c.RotateSecret(secSecretB); err != nil {
		t.Fatalf("客户端 RotateSecret: %v", err)
	}
	if !waitConnected(t, c, 3*time.Second) {
		t.Fatalf("客户端轮换后未能重新握手: %+v", s.Stats())
	}
	if err := c.Put("put", []byte("after-client-rotate")); err != nil {
		t.Fatalf("轮换后 Put: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "轮换后通信恢复", func() bool { return atomic.LoadInt64(&delivered) >= 3 }) {
		t.Fatal("客户端轮换后消息未送达")
	}

	// 新密钥客户端可直接握手。
	c2 := startTestClient(t, serverAddr(s), WithConnectCode(secConnect), WithSecret(secSecretB), WithName("node2"))
	if !waitConnected(t, c2, 2*time.Second) {
		t.Fatal("新密钥客户端未握手成功")
	}

	// 宽限期外的旧密钥客户端应无法握手。
	s2 := startTestServers(t, WithConnectCode(secConnect), WithSecret(secSecretA))
	if err := s2.RotateSecret(secSecretB, 100*time.Millisecond); err != nil {
		t.Fatalf("RotateSecret: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	old := startTestClient(t, serverAddr(s2), WithConnectCode(secConnect), WithSecret(secSecretA), WithName("legacy"))
	if waitConnected(t, old, time.Second) {
		t.Fatal("宽限期外旧密钥不应握手成功")
	}
	if s2.Stats().AuthFailures == 0 {
		t.Fatalf("旧密钥拒绝应计入 AuthFailures: %+v", s2.Stats())
	}
}
