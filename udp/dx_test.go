package udp

// §4.3 易用性与 API（DX-02/03/07）测试：
// Context 化、handler 错误语义/状态码/可注销/Put 结果回调、Set/GetFromClient/Ping。

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestDX02ContextAPIs(t *testing.T) {
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	if err := s.GetHandleFunc("slow", func(_ *Servers, _ []byte) (int, []byte) {
		time.Sleep(300 * time.Millisecond)
		return 0, []byte("slow-rsp")
	}); err != nil {
		t.Fatalf("注册 slow get: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts()...)
	if err := c.GetHandleFunc("slow", func(_ *Client, _ []byte) (int, []byte) {
		time.Sleep(300 * time.Millisecond)
		return 0, []byte("slow-rsp")
	}); err != nil {
		t.Fatalf("客户端注册 slow get: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}

	// 已取消的 ctx：Put/Get 立即返回 ctx.Err()。
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.PutContext(canceled, "put", []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("PutContext 已取消应返回 context.Canceled，实际 %v", err)
	}
	if _, err := c.GetContext(canceled, "slow", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetContext 已取消应返回 context.Canceled，实际 %v", err)
	}
	if _, err := s.GetContext(canceled, "slow", "client", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("Servers.GetContext 已取消应返回 context.Canceled，实际 %v", err)
	}

	// 超时 ctx：应在 deadline 附近返回 DeadlineExceeded（远小于 handler 的 300ms + 默认 1.5s）。
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel()
	start := time.Now()
	if _, err := c.GetContext(shortCtx, "slow", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("GetContext 超时应返回 DeadlineExceeded，实际 %v", err)
	}
	if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
		t.Fatalf("GetContext 未及时响应 ctx 超时，耗时 %v", elapsed)
	}

	shortCtx2, shortCancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer shortCancel2()
	if _, err := s.GetContext(shortCtx2, "slow", "client", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Servers.GetContext 超时应返回 DeadlineExceeded，实际 %v", err)
	}

	// 正常 ctx：Put 与 Get 都能工作。
	if err := c.PutContext(context.Background(), "put", []byte("ok")); err != nil {
		t.Fatalf("PutContext: %v", err)
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("Put 未确认")
	}
}

func TestDX03HandlerErrorSemantics(t *testing.T) {
	var putResultCh = make(chan PutResult, 4)
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("errput", func(*Servers, *ClientInfo, []byte) error {
		return errors.New("business rejected")
	}); err != nil {
		t.Fatalf("注册 errput: %v", err)
	}
	if err := s.GetHandleFunc("notfound", func(*Servers, []byte) (int, []byte) {
		return HandlerNotFound, []byte("partial-data")
	}); err != nil {
		t.Fatalf("注册 notfound: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts()...)
	if err := c.PutResultHandleFunc(func(_ *Client, r PutResult) {
		select {
		case putResultCh <- r:
		default:
		}
	}); err != nil {
		t.Fatalf("PutResultHandleFunc: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}

	// Put handler 返回 error → 服务端回 StatusHandlerError，客户端回调拿到结果。
	if err := c.Put("errput", []byte("will-fail")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case r := <-putResultCh:
		if r.Status != StatusHandlerError {
			t.Fatalf("PutResult Status = %s，期望 %s", r.Status, StatusHandlerError)
		}
		if r.Label != "errput" {
			t.Fatalf("PutResult Label = %q", r.Label)
		}
		var re *RemoteError
		if !errors.As(r.Err, &re) || re.Status != StatusHandlerError {
			t.Fatalf("PutResult Err 应为 *RemoteError(StatusHandlerError)，实际 %v", r.Err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到 Put 结果回调")
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("被拒绝的 Put 应从积压移除")
	}

	// Get handler 返回非 0 业务码 → 数据返回 + *RemoteError（errors.Is 兼容 ErrRemoteError）。
	data, err := c.GetTimeout("notfound", nil, 2*time.Second)
	if err == nil {
		t.Fatal("非 0 业务码应返回 RemoteError")
	}
	if !errors.Is(err, ErrRemoteError) {
		t.Fatalf("RemoteError 应可 errors.Is ErrRemoteError，实际 %v", err)
	}
	var re *RemoteError
	if !errors.As(err, &re) || re.HandlerCode != HandlerNotFound {
		t.Fatalf("RemoteError HandlerCode = %+v，期望 %d", re, HandlerNotFound)
	}
	if string(data) != "partial-data" {
		t.Fatalf("非 0 业务码时应同时返回数据，实际 %q", data)
	}

	// 未知 label → StatusBadRequest，客户端 Put 结果回调可观察。
	if err := c.Put("unregistered", []byte("x")); err != nil {
		t.Fatalf("Put unregistered: %v", err)
	}
	select {
	case r := <-putResultCh:
		if r.Status != StatusBadRequest {
			t.Fatalf("未注册 label 的 PutResult Status = %s，期望 %s", r.Status, StatusBadRequest)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("未收到未注册 label 的 Put 结果回调")
	}

	// 注销处理器后不再处理。
	if err := s.RemovePutHandleFunc("errput"); err != nil {
		t.Fatalf("RemovePutHandleFunc: %v", err)
	}
	if err := s.RemovePutHandleFunc("errput"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复注销应返回 ErrNotFound，实际 %v", err)
	}
	if err := s.RemoveGetHandleFunc("notfound"); err != nil {
		t.Fatalf("RemoveGetHandleFunc: %v", err)
	}
	c.ClearPutResultHandleFunc()
}

func TestDX07SetGetFromClientPing(t *testing.T) {
	infoCh := make(chan *ClientInfo, 1)
	noticeCh := make(chan []byte, 1)
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, c *ClientInfo, _ []byte) error {
		select {
		case infoCh <- c:
		default:
		}
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	if err := c.GetHandleFunc("cget", func(c *Client, param []byte) (int, []byte) {
		return 0, append([]byte("ok:"), param...)
	}); err != nil {
		t.Fatalf("注册 cget: %v", err)
	}
	if err := c.NoticeHandleFunc("notice", func(_ *Client, data []byte) {
		select {
		case noticeCh <- append([]byte(nil), data...):
		default:
		}
	}); err != nil {
		t.Fatalf("注册 notice: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}

	var gotInfo *ClientInfo
	if err := c.Put("put", []byte("trigger")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	select {
	case info := <-infoCh:
		gotInfo = info
	case <-time.After(2 * time.Second):
		t.Fatal("Put 处理器未拿到 ClientInfo")
	}

	// DX-07 Set：直接针对 ClientInfo 下发通知。
	res, err := s.Set(gotInfo, "notice", []byte("set-body"), &NoticeRetry{MaxRetry: 2, RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if res.Total != 1 || len(res.Acked) != 1 {
		t.Fatalf("Set 结果异常: %+v", res)
	}
	select {
	case data := <-noticeCh:
		if string(data) != "set-body" {
			t.Fatalf("Set 通知内容 = %q", data)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("客户端未收到 Set 下发的通知")
	}

	// DX-07 GetFromClient：直接针对 ClientInfo 发起 Get。
	rsp, err := s.GetFromClient(gotInfo, "cget", []byte("p1"))
	if err != nil {
		t.Fatalf("GetFromClient: %v", err)
	}
	if string(rsp) != "ok:p1" {
		t.Fatalf("GetFromClient 返回 %q", rsp)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.GetFromClientContext(ctx, gotInfo, time.Second, "cget", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetFromClientContext 已取消应返回 context.Canceled，实际 %v", err)
	}
	// 伪造/过期 ClientInfo → ErrNotFound。
	if _, err := s.GetFromClient(&ClientInfo{Name: "node1", Addr: &net.UDPAddr{IP: net.ParseIP("10.0.0.1"), Port: 12345}}, "cget", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("未知 ClientInfo 应返回 ErrNotFound，实际 %v", err)
	}

	// DX-07 Ping：客户端测量 RTT。
	rtt, err := c.Ping()
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if rtt < 0 {
		t.Fatalf("Ping RTT = %v，不应为负", rtt)
	}
	if rtt == 0 {
		t.Logf("Ping RTT = 0（本机 Go 单调时钟粒度较粗，仅用于验证往返成功）")
	} else {
		t.Logf("Ping RTT = %v", rtt)
	}

	// 小超时 Ping 仍应成功（本地回环）。
	if rtt, err := c.PingTimeout(2 * time.Second); err != nil || rtt < 0 {
		t.Fatalf("PingTimeout: rtt=%v err=%v", rtt, err)
	}

	// 断线后 Ping 立即返回 ErrNotConnected。
	if err := c.Stop(); err != nil {
		t.Fatalf("c.Stop: %v", err)
	}
	if _, err := c.Ping(); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("停止后 Ping 应返回 ErrNotConnected，实际 %v", err)
	}
}
