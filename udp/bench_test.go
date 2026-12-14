package udp

// v0.0.3 性能基线。CI 里由 `go test -bench . -benchmem -run '^$'` 执行。
// 具体数字记录在 docs/bench-baseline.md（每次重大改动后更新）。

import (
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
)

func benchPayload(size int) []byte {
	buf := make([]byte, size)
	rnd := rand.New(rand.NewSource(int64(size)))
	if _, err := rnd.Read(buf); err != nil {
		panic(err)
	}
	return buf
}

func BenchmarkPacketEncoder(b *testing.B) {
	for _, size := range []int{64, 512} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			payload := benchPayload(size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := PacketEncoder(CommandPut, "node1", "abcdefg", testSecret, payload); err != nil {
					b.Fatalf("PacketEncoder: %v", err)
				}
			}
		})
	}
}

func BenchmarkPacketDecrypt(b *testing.B) {
	payload := benchPayload(512)
	wire, err := PacketEncoder(CommandPut, "node1", "abcdefg", testSecret, payload)
	if err != nil {
		b.Fatalf("准备密文失败: %v", err)
	}
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := PacketDecrypt(testSecret, wire, len(wire)); err != nil {
			b.Fatalf("PacketDecrypt: %v", err)
		}
	}
}

func BenchmarkEncodeDecodeRoundTrip(b *testing.B) {
	payload := benchPayload(512)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wire, err := PacketEncoder(CommandPut, "node1", "abcdefg", testSecret, payload)
		if err != nil {
			b.Fatalf("PacketEncoder: %v", err)
		}
		if _, err := PacketDecrypt(testSecret, wire, len(wire)); err != nil {
			b.Fatalf("PacketDecrypt: %v", err)
		}
	}
}

func BenchmarkZlibRoundTrip(b *testing.B) {
	payload := benchPayload(1024)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ZlibDecompress(ZlibCompress(payload)); err != nil {
			b.Fatalf("zlib 往返: %v", err)
		}
	}
}

func BenchmarkDESECBEncrypt(b *testing.B) {
	payload := benchPayload(512)
	key := []byte(testSecret)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DesECBEncrypt(payload, key)
	}
}

func BenchmarkDESECBDecrypt(b *testing.B) {
	payload := benchPayload(512)
	key := []byte(testSecret)
	cipher := DesECBEncrypt(payload, key)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = DesECBDecrypt(cipher, key)
	}
}

func BenchmarkID64(b *testing.B) {
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ID64(); err != nil {
			b.Fatalf("ID64: %v", err)
		}
	}
}

// BenchmarkEndToEndPut 测「客户端 Put → 服务端 handler」的本机吞吐。
// 注意：v0.0.3 的 Put 在 ACK 丢失时没有在线重传（要等 5s 心跳触发 SendBacklog），
// 所以这里观测到的 lost 就是弱网下的真实基线，不能当成功标准。
func BenchmarkEndToEndPut(b *testing.B) {
	if testing.Short() {
		b.Skip("端到端 bench 在 -short 下跳过")
	}

	// 高频 Put 会触发「积压 > 10000 落盘」逻辑，基准测量期间临时提高阈值，避免写盘干扰。
	oldMax := backlogCountMax
	backlogCountMax = 1 << 40
	defer func() { backlogCountMax = oldMax }()

	var delivered int64
	s := startTestServers(b, func(s *Servers) {
		s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) {
			atomic.AddInt64(&delivered, 1)
		})
		s.GetHandleFunc(probeLabel, func(*Servers, []byte) (int, []byte) { return 0, []byte("ok") })
	})
	c := startTestClient(b, s.Conn.LocalAddr().String(), nil)
	if !waitClientReady(b, c, 3*time.Second) {
		b.Fatal("客户端握手失败")
	}
	resetBacklog(b)

	payload := []byte("0123456789abcdef0123456789abcdef")
	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		c.Put("put", payload)
		if i%128 == 127 {
			// 轻微节流，避免把本机 loopback 的接收缓冲打满造成与协议无关的丢包
			time.Sleep(100 * time.Microsecond)
		}
	}
	sendDuration := time.Since(start)
	b.StopTimer()

	if !waitBacklogEmpty(b, 10*time.Second) {
		b.Logf("积压未在 10s 内排空，当前 backlogLen=%d", backlogLen())
	}
	got := atomic.LoadInt64(&delivered)
	b.ReportMetric(float64(b.N)/sendDuration.Seconds(), "put/s")
	b.ReportMetric(float64(int64(b.N)-got), "lost")
	if got != int64(b.N) {
		b.Logf("端到端投递 %d/%d：本机 loopback 观测丢包（v0.0.3 无在线重传）", got, b.N)
	}
}
