package udp

// REL-06 分片重组端到端测试：> 单包上限的消息必须自动分片、重组后内容完全一致，
// 且分片丢失时能靠整条消息重传 + 去重完成补发。

import (
	"bytes"
	"crypto/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mangenotwork/beacon-tower/udp/internal/testproxy"
)

const largeBodySize = 40 << 10 // 40KiB 随机体，JSON+base64 编码后约 54KB，仍 < 默认 maxMessage 64KiB

func randomBody(t *testing.T, n int) []byte {
	t.Helper()
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("生成随机体失败: %v", err)
	}
	return buf
}

func TestIntegrationLargePutFragmented(t *testing.T) {
	body := randomBody(t, largeBodySize)
	gotCh := make(chan []byte, 1)
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, b []byte) error {
		select {
		case gotCh <- append([]byte(nil), b...):
		default:
		}
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts()...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成握手")
	}

	if err := c.Put("put", body); err != nil {
		t.Fatalf("大消息 Put 失败: %v", err)
	}
	select {
	case got := <-gotCh:
		if !bytes.Equal(got, body) {
			t.Fatalf("大消息重组后内容不一致: got=%d want=%d", len(got), len(body))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("5s 内未收到分片重组后的 Put")
	}
	if !waitBacklogDrained(t, c, 3*time.Second) {
		t.Fatal("大消息 ACK 后积压未排空")
	}
	t.Logf("大消息 Put: body=%d 字节，分片发送成功", len(body))
}

func TestIntegrationLargeGetReplyFragmented(t *testing.T) {
	body := randomBody(t, largeBodySize)
	s := startTestServers(t, shortServerOpts()...)
	if err := s.GetHandleFunc("big", func(_ *Servers, _ []byte) (int, []byte) {
		return 0, body
	}); err != nil {
		t.Fatalf("注册 get: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts()...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成握手")
	}

	rsp, err := c.GetTimeout("big", nil, 5*time.Second)
	if err != nil {
		t.Fatalf("大应答 Get 失败: %v", err)
	}
	if !bytes.Equal(rsp, body) {
		t.Fatalf("大应答重组后内容不一致: got=%d want=%d", len(rsp), len(body))
	}
}

func TestIntegrationLargeNoticeFragmented(t *testing.T) {
	body := randomBody(t, largeBodySize)
	gotCh := make(chan []byte, 1)
	s := startTestServers(t, shortServerOpts()...)
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("notice"))...)
	if err := c.NoticeHandleFunc("big", func(_ *Client, data []byte) {
		select {
		case gotCh <- append([]byte(nil), data...):
		default:
		}
	}); err != nil {
		t.Fatalf("注册 notice: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("客户端未完成握手")
	}

	res, err := s.Notice("notice", "big", body, &NoticeRetry{MaxRetry: 3, RetryInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("大 Notice 下发失败: %v (result=%+v)", err, res)
	}
	select {
	case got := <-gotCh:
		if !bytes.Equal(got, body) {
			t.Fatalf("大 Notice 重组后内容不一致: got=%d want=%d", len(got), len(body))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("5s 内未收到分片重组后的 Notice")
	}
}

// TestIntegrationFragmentLossRecovery：丢掉首个分片后，整条消息重传应能补齐缺片（REL-06 + REL-08）。
func TestIntegrationFragmentLossRecovery(t *testing.T) {
	body := randomBody(t, 20<<10) // 编码后约 27KB，约 24 个分片
	var putN int64
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&putN, 1)
		return nil
	}); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	proxy, err := testproxy.New(testproxy.Config{TargetAddr: serverAddr(s), Seed: 11})
	if err != nil {
		t.Fatalf("启动 testproxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	c := startTestClient(t, proxy.Addr(), shortClientOpts(WithName("fragls"))...)
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("经代理的客户端未完成握手")
	}

	proxy.SetDropFirstToServer(1)
	start := time.Now()
	if err := c.Put("put", body); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitCondition(t, 5*time.Second, "缺片补发后送达", func() bool { return atomic.LoadInt64(&putN) >= 1 }) {
		t.Fatal("首个分片丢失后 5s 内未通过整条重传补齐")
	}
	t.Logf("分片丢失补发耗时 = %v（proxy dropped=%d）", time.Since(start), proxy.Stats().Dropped)
	if !waitBacklogDrained(t, c, 3*time.Second) {
		t.Fatal("补发后积压未排空")
	}
	if got := atomic.LoadInt64(&putN); got != 1 {
		t.Fatalf("补发后 handler 执行 %d 次，期望 1 次（去重失效）", got)
	}
}
