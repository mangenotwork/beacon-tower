package udp

// 收尾补测：生命周期重复调用错误分支、发送失败分支、消息尺寸边界。

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestLifecycleStartAfterStopErrors 覆盖 Run/Start 在「已停止」状态下的错误返回分支。
func TestLifecycleStartAfterStopErrors(t *testing.T) {
	s, err := NewServers("127.0.0.1", 0, WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := s.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Start 应返回 ErrClosed，实际 %v", err)
	}
	if err := s.Run(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Run 应透传 ErrClosed，实际 %v", err)
	}

	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.Start(); err != nil {
		t.Fatalf("c.Start: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("c.Stop: %v", err)
	}
	if err := c.Start(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后客户端 Start 应返回 ErrClosed，实际 %v", err)
	}
	if err := c.Run(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Stop 后 Client.Run 应透传 ErrClosed，实际 %v", err)
	}
}

// TestServersGetFromSessionWriteError 覆盖 getFromSession 的发送失败分支。
func TestServersGetFromSessionWriteError(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	dead := newServerSession(&net.UDPAddr{IP: net.ParseIP("10.255.255.1"), Port: 1},
		"dead", bootstrapKeyFromSecret("k"), s.assemblyConfig())
	if _, err := s.getFromSession(context.Background(), time.Second, dead, "g", nil); err == nil {
		t.Fatal("不可达会话应返回发送错误")
	}
}

// TestMessageSizeBoundaries 覆盖 checkMessageSize 与 writeMessage 的尺寸边界。
func TestMessageSizeBoundaries(t *testing.T) {
	s := startTestServers(t, shortServerOpts(WithMaxDatagram(256), WithMaxMessage(8<<10))...)
	ss := newServerSession(&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 1},
		"n", bootstrapKeyFromSecret("k"), s.assemblyConfig())

	// 超过 maxMessage → ErrMessageTooLarge（不会尝试分片发送）。
	if err := s.writeMessage(ss, commandPut, 1, make([]byte, s.cfg.maxMessage+1)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("超 maxMessage 应返回 ErrMessageTooLarge，实际 %v", err)
	}
	// 恰好 maxMessage → 允许（分片写入本地端口，成功与否取决于系统，不断言）。
	if err := s.writeMessage(ss, commandPut, 2, make([]byte, s.cfg.maxMessage)); err != nil {
		if !strings.Contains(err.Error(), "发送") && !strings.Contains(err.Error(), "write") {
			t.Fatalf("意外错误: %v", err)
		}
	}

	c, err := NewClient("127.0.0.1:9", WithMaxDatagram(256), WithMaxMessage(8<<10),
		WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()
	if err := c.checkMessageSize(make([]byte, c.cfg.maxMessage+1)); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("超 maxMessage 应返回 ErrMessageTooLarge，实际 %v", err)
	}
	if err := c.checkMessageSize(make([]byte, 128)); err != nil {
		t.Fatalf("小消息应通过 checkMessageSize，实际 %v", err)
	}
}

// TestClientSendPutWriteFailure 覆盖 sendPut 的写失败分支（markDisconnected）。
func TestClientSendPutWriteFailure(t *testing.T) {
	c, err := NewClient("127.0.0.1:9", WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Stop() }()

	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	_ = conn.Close()

	c.mu.Lock()
	c.conn = conn
	c.session = &clientSession{baseSession: newBaseSession(bootstrapKeyFromSecret(defaultSecret))}
	c.mu.Unlock()
	atomic.StoreInt32(&c.state, clientStateConnected)

	item := backlogItem{ID: 1, Label: "p", Body: mustJSONC(t, putPayload{Label: "p", Body: []byte("x")})}
	if c.sendPut(item) {
		t.Fatal("写失败时 sendPut 应返回 false")
	}
	if c.Connected() {
		t.Fatal("写失败应触发断连")
	}
}
