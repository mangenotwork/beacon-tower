package udp

// 性能基线（v0.1 重构后）。CI 里由 `go test -bench . -benchmem -run '^$'` 执行，
// 数字记录在 docs/bench-baseline.md。

import (
	"crypto/rand"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func benchRandom(n int) []byte {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	return buf
}

func benchmarkKey(b *testing.B) wireKey {
	b.Helper()
	salt := make([]byte, wireSaltSize)
	if _, err := rand.Read(salt); err != nil {
		b.Fatalf("随机盐失败: %v", err)
	}
	key, err := sessionKeyFromSecret(testSecret, salt)
	if err != nil {
		b.Fatalf("派生会话密钥失败: %v", err)
	}
	return key
}

func BenchmarkSealOpenPacket(b *testing.B) {
	key := benchmarkKey(b)
	payload := benchRandom(256)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		counter := uint32(i) + 1
		meta := wireMeta{
			Command:   commandPut,
			Name:      "node1",
			Counter:   counter,
			MsgID:     uint64(i + 1),
			FragIndex: 0,
			FragTotal: 1,
		}
		wire, err := sealPacket(key, meta, payload, defaultMaxDatagram)
		if err != nil {
			b.Fatalf("sealPacket: %v", err)
		}
		if _, err := openPacket(key, false, wire, len(wire)); err != nil {
			b.Fatalf("openPacket: %v", err)
		}
	}
}

func BenchmarkEncodePayload(b *testing.B) {
	for _, size := range []int{64, 512} {
		b.Run(fmt.Sprintf("%dB", size), func(b *testing.B) {
			body := benchRandom(size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := encodePayload(putPayload{Label: "put", Body: body}, true); err != nil {
					b.Fatalf("encodePayload: %v", err)
				}
			}
		})
	}
}

func BenchmarkDecodePayload(b *testing.B) {
	body := benchRandom(512)
	encoded, err := encodePayload(putPayload{Label: "put", Body: body}, true)
	if err != nil {
		b.Fatalf("encodePayload: %v", err)
	}
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var dst putPayload
		if err := decodePayload(encoded, true, &dst); err != nil {
			b.Fatalf("decodePayload: %v", err)
		}
	}
}

func BenchmarkIDGenerator(b *testing.B) {
	g, err := newIDGenerator(-1)
	if err != nil {
		b.Fatalf("newIDGenerator: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = g.nextID()
	}
}

func BenchmarkBacklogAddDel(b *testing.B) {
	bl, err := newBacklog(backlogConfig{FileName: "bench.udb", MemMax: 1 << 20, BatchSize: 64}, NopLogger())
	if err != nil {
		b.Fatalf("newBacklog: %v", err)
	}
	body := benchRandom(128)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := int64(i + 1)
		if err := bl.add(backlogItem{ID: id, Label: "put", Body: body}); err != nil {
			b.Fatalf("add: %v", err)
		}
		bl.del(id)
	}
}

func BenchmarkBacklogPending64(b *testing.B) {
	bl, err := newBacklog(backlogConfig{FileName: "bench.udb", MemMax: 1 << 20, BatchSize: 64}, NopLogger())
	if err != nil {
		b.Fatalf("newBacklog: %v", err)
	}
	for i := 0; i < 64; i++ {
		if err := bl.add(backlogItem{ID: int64(i + 1), Label: "put", Body: []byte("payload")}); err != nil {
			b.Fatalf("add: %v", err)
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = bl.pending(64)
	}
}

// BenchmarkGetRoundTrip 测「客户端 Get → 服务端 handler → 应答」的完整往返延迟（PERF-04）。
func BenchmarkGetRoundTrip(b *testing.B) {
	s := startTestServers(b, WithLogger(NopLogger()))
	if err := s.GetHandleFunc("echo", func(_ *Servers, param []byte) (int, []byte) {
		return HandlerOK, param
	}); err != nil {
		b.Fatalf("注册 get: %v", err)
	}
	c := startTestClient(b, serverAddr(s), WithLogger(NopLogger()), WithInsecureDefaults(true))
	if !waitConnected(b, c, 3*time.Second) {
		b.Fatal("客户端未完成握手")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.GetTimeout("echo", []byte("x"), 2*time.Second); err != nil {
			b.Fatalf("Get: %v", err)
		}
	}
}

// BenchmarkPingRoundTrip 测 Ping 空包探测的完整往返延迟（PERF-04 / DX-07）。
func BenchmarkPingRoundTrip(b *testing.B) {
	s := startTestServers(b, WithLogger(NopLogger()))
	c := startTestClient(b, serverAddr(s), WithLogger(NopLogger()), WithInsecureDefaults(true))
	if !waitConnected(b, c, 3*time.Second) {
		b.Fatal("客户端未完成握手")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.PingTimeout(2 * time.Second); err != nil {
			b.Fatalf("Ping: %v", err)
		}
	}
}

// BenchmarkBacklogFlush64 测积压批量落盘（关闭 fsync，衡量批量写吞吐，PERF-05）。
func BenchmarkBacklogFlush64(b *testing.B) {
	bl, err := newBacklog(backlogConfig{
		Dir:         b.TempDir(),
		FileName:    "bench.udb",
		MemMax:      1 << 20,
		BatchSize:   64,
		DisableSync: true,
	}, NopLogger())
	if err != nil {
		b.Fatalf("newBacklog: %v", err)
	}
	body := benchRandom(100)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := 0; j < 64; j++ {
			if err := bl.add(backlogItem{ID: int64(i*64 + j + 1), Label: "put", Body: body}); err != nil {
				b.Fatalf("add: %v", err)
			}
		}
		if err := bl.flush(); err != nil {
			b.Fatalf("flush: %v", err)
		}
	}
}

// BenchmarkEndToEndPut 测「客户端 Put → 服务端 handler」的本机吞吐（含压缩 + AEAD）。
// 本机 loopback 偶发丢包会被计入 lost，不代表协议错误（服务端有重传/去重，但基准不做等待）。
func BenchmarkEndToEndPut(b *testing.B) {
	if testing.Short() {
		b.Skip("端到端 bench 在 -short 下跳过")
	}

	var delivered int64
	s := startTestServers(b, WithLogger(NopLogger()), WithWorkers(8), WithQueueDepth(2048))
	if err := s.PutHandleFunc("put", func(_ *Servers, _ *ClientInfo, _ []byte) error {
		atomic.AddInt64(&delivered, 1)
		return nil
	}); err != nil {
		b.Fatalf("注册 put: %v", err)
	}

	c := startTestClient(b, serverAddr(s), WithLogger(NopLogger()),
		WithName("bench"), WithHeartbeat(200*time.Millisecond),
		WithDrainInterval(10*time.Millisecond), WithBacklogBatch(256), WithBacklogMemMax(1<<24))
	if !waitConnected(b, c, 3*time.Second) {
		b.Fatal("客户端未完成握手")
	}
	if got := c.backlog.len(); got != 0 {
		b.Fatalf("初始积压 = %d，期望 0", got)
	}

	payload := []byte("0123456789abcdef0123456789abcdef")
	b.ResetTimer()
	start := time.Now()
	for i := 0; i < b.N; i++ {
		if err := c.Put("put", payload); err != nil {
			b.Fatalf("Put: %v", err)
		}
		if i%64 == 63 {
			// 轻微节流，避免把本机 loopback 接收缓冲打满造成与协议无关的丢包。
			time.Sleep(50 * time.Microsecond)
		}
	}
	sendDuration := time.Since(start)
	b.StopTimer()

	want := int64(b.N)
	if !waitCondition(b, 10*time.Second, "端到端投递完成", func() bool { return atomic.LoadInt64(&delivered) >= want }) {
		b.Logf("10s 内只投递 %d/%d 条（本机 loopback 观测丢包）", atomic.LoadInt64(&delivered), want)
	}
	got := atomic.LoadInt64(&delivered)
	b.ReportMetric(float64(b.N)/sendDuration.Seconds(), "put/s")
	b.ReportMetric(float64(want-got), "lost")
}
