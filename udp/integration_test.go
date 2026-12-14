//go:build !race

package udp

// 集成测试：真实 UDP C/S 往返 + 经 testproxy 的确定性丢包场景。
//
// 两个重要约束：
//
//  1. 为什么带 !race 构建约束：v0.0.3 的 client/servers 存在无锁读写（PLAN.md C2），
//     集成测试在 -race 下必然报告库内数据竞态。v0.1 修复 REL-01/REL-12 后应移除该约束，
//     让集成测试也进入 -race 门禁。
//
//  2. 为什么整个包只创建一个 client：`backlog` / `GetDataMap` / `NoticeDataMap` 是包级全局
//     （PLAN.md REL-13/C6），同进程里的第二个 client 会在心跳时 SendBacklog 全局积压，
//     把别的 client 待确认的数据发到自己的服务端并被「确认删除」。实测中这会让丢包补发
//     用例随机失败。因此这里共享 1 个 server + 1 个 proxy + 1 个 client，用子用例串行复用。
//
//     TODO(v0.2 REL-13)：状态实例化后，改为每个子用例独立的 server/client，并移除上述约束。
//
//  3. 同理，本测试只支持 `go test -count=1`；`-count>1` 会在同进程重复创建客户端而
//     触发上述全局积压串台。REL-13 修复后才适合开启 count 重复回归。

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mangenotwork/beacon-tower/udp/internal/testproxy"
)

func TestIntegration(t *testing.T) {
	var putN int64
	noticeCh := make(chan []byte, 4)

	s := startTestServers(t, func(s *Servers) {
		s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) {
			atomic.AddInt64(&putN, 1)
		})
		s.GetHandleFunc("s_get", func(_ *Servers, param []byte) (int, []byte) {
			return 0, []byte("server-echo:" + string(param))
		})
		s.GetHandleFunc(probeLabel, func(_ *Servers, _ []byte) (int, []byte) { return 0, []byte("ok") })
	})

	// 全程走 testproxy（默认零损伤），保证丢包场景与常规场景用同一条已验证的转发路径。
	proxy, err := testproxy.New(testproxy.Config{
		TargetAddr: s.Conn.LocalAddr().String(),
		Seed:       1,
	})
	if err != nil {
		t.Fatalf("启动 testproxy: %v", err)
	}
	t.Cleanup(func() { _ = proxy.Close() })

	c := startTestClient(t, proxy.Addr(), func(c *Client) {
		c.GetHandleFunc("c_get", func(_ *Client, param []byte) (int, []byte) {
			return 0, []byte("client-echo:" + string(param))
		})
		c.NoticeHandleFunc("notice", func(_ *Client, data []byte) {
			select {
			case noticeCh <- append([]byte(nil), data...):
			default:
			}
		})
	})

	if !waitClientReady(t, c, 3*time.Second) {
		t.Fatal("经代理的客户端握手超时")
	}

	t.Run("BasicFlows", func(t *testing.T) {
		// 握手结果：动态签名 7 字节、状态置 1、在线表 1 条
		if len(c.sign) != 7 {
			t.Errorf("握手后签名长度 = %d，期望 7", len(c.sign))
		}
		if c.state != 1 {
			t.Errorf("握手后 state = %d，期望 1", c.state)
		}
		if got := len(s.OnLineTable()); got != 1 {
			t.Errorf("在线表条目数 = %d，期望 1", got)
		}
		for k := range s.OnLineTable() {
			if !strings.HasPrefix(k, "client") {
				t.Logf("在线表键 = %q（v0.0.3 为 name@ip 格式）", k)
			}
		}

		// C -> S Put：服务端 handler 收到，ACK 后积压清空
		resetBacklog(t)
		base := atomic.LoadInt64(&putN)
		c.Put("put", []byte("put-body-1"))
		if !waitFor(t, 3*time.Second, "服务端收到 Put", func() bool {
			return atomic.LoadInt64(&putN) > base
		}) {
			t.Fatalf("服务端 3s 内未收到 Put")
		}
		if !waitBacklogEmpty(t, 3*time.Second) {
			t.Errorf("Put 已 ACK 但客户端积压未清空（backlogLen=%d）", backlogLen())
		}

		// C -> S Get
		rsp, err := c.Get("s_get", []byte("ping"))
		if err != nil {
			t.Fatalf("客户端 Get 服务端失败: %v", err)
		}
		if string(rsp) != "server-echo:ping" {
			t.Errorf("客户端 Get 返回 %q，期望 %q", rsp, "server-echo:ping")
		}

		// S -> C Get
		rsp, err = s.Get("c_get", "", []byte("pong"))
		if err != nil {
			t.Fatalf("服务端 Get 客户端失败: %v", err)
		}
		if string(rsp) != "client-echo:pong" {
			t.Errorf("服务端 Get 返回 %q，期望 %q", rsp, "client-echo:pong")
		}

		// S -> C Notice（ACK + 重试）
		ret, err := s.Notice("", "notice", []byte("notice-body"), s.SetNoticeRetry(2, 100))
		if err != nil {
			t.Fatalf("Notice 下发失败: %v", err)
		}
		select {
		case got := <-noticeCh:
			if string(got) != "notice-body" {
				t.Errorf("Notice 内容 = %q，期望 %q", got, "notice-body")
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("客户端 2s 内未收到 Notice（返回 %q）", ret)
		}
	})

	t.Run("LossyRecoveryViaHeartbeat", func(t *testing.T) {
		if !waitBacklogEmpty(t, 3*time.Second) {
			t.Fatalf("前置条件失败：积压未清空（backlogLen=%d）", backlogLen())
		}
		base := atomic.LoadInt64(&putN)

		// 确定性丢弃下一个 c→s 数据报（即本次 Put），服务端第一次收不到。
		proxy.SetDropFirstToServer(1)
		dropAt := time.Now()
		c.Put("put", []byte("first-put-dropped"))

		// 当前唯一恢复路径：5s 心跳回包触发 SendBacklog 重发。
		if !waitFor(t, 8*time.Second, "心跳补发送达", func() bool {
			return atomic.LoadInt64(&putN) > base
		}) {
			t.Fatalf("首个 Put 被丢弃后 8s 内未被补发（putN=%d）", atomic.LoadInt64(&putN)-base)
		}
		t.Logf("丢包补发基线: 首个 Put 被丢弃后 %v 才送达（靠 5s 心跳触发 SendBacklog；v0.2 REL-08 应降到亚秒级）",
			time.Since(dropAt))
		if !waitBacklogEmpty(t, 3*time.Second) {
			t.Errorf("补发后客户端积压未清空（backlogLen=%d）", backlogLen())
		}
	})

	t.Run("ACKLossCausesDuplicateDelivery", func(t *testing.T) {
		if !waitBacklogEmpty(t, 3*time.Second) {
			t.Fatalf("前置条件失败：积压未清空（backlogLen=%d）", backlogLen())
		}
		base := atomic.LoadInt64(&putN)

		// 确定性丢弃下一个 s→c 数据报（即本次 Put 的 ACK），客户端收不到确认。
		proxy.SetDropFirstToClient(1)
		ackAt := time.Now()
		c.Put("put", []byte("ack-lost-once"))

		// 关键不变量：ACK 丢失后必须最终确认（积压排空），否则积压会无限累积。
		// 恢复同样依赖心跳回包触发的 SendBacklog。
		if !waitBacklogEmpty(t, 8*time.Second) {
			t.Fatalf("ACK 丢失后 8s 内积压仍未清空（backlogLen=%d），确认路径失效", backlogLen())
		}
		delivered := atomic.LoadInt64(&putN) - base
		t.Logf("ACK 丢失基线: %v 后积压清空，服务端 handler 执行 %d 次（v0.2 REL-07 去重后应稳定为 1 次）",
			time.Since(ackAt), delivered)
	})
}
