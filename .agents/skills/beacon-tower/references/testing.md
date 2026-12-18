# 为使用本库的应用写测试

## 基本套路

1. **监听随机端口**：`udp.NewServers("127.0.0.1", 0, ...)`，用 `s.LocalAddr().(*net.UDPAddr).Port` 取端口。端口 0 由内核分配，避免并行测试互抢。
2. **测试凭据**：显式配 `WithConnectCode`/`WithSecret`，或加 `WithInsecureDefaults(true)`（仅测试）。
3. **日志静默**：`udp.WithLogger(udp.NopLogger())`，避免测试输出被日志淹没；要断言日志再注入自己的 `Logger`。
4. **短参数**：`WithHeartbeat(50*time.Millisecond)`、`WithReconnectBackoff(20*time.Millisecond, 200*time.Millisecond)`，避免测试等 5s 心跳。
5. **用轮询等待，不要固定 sleep**：等待条件成立或超时失败。
6. **必做清理**：`t.Cleanup(func(){ _ = s.Stop() })`，否则收包 worker 会泄漏到后续用例。

```go
func startServers(t *testing.T, opts ...udp.Option) *udp.Servers {
	t.Helper()
	args := append([]udp.Option{udp.WithLogger(udp.NopLogger()), udp.WithInsecureDefaults(true)}, opts...)
	s, err := udp.NewServers("127.0.0.1", 0, args...)
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	if err := s.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })
	return s
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("等待超时: %s", what)
	return false
}
```

## 判定「握手完成」的稳妥做法

不要直接读内部状态；用一次真实的 `Get` 探测：

```go
if !waitFor(t, 2*time.Second, "client handshake", func() bool {
	_, err := c.GetTimeout("ping", nil, 100*time.Millisecond)
	return err == nil
}) {
	t.Fatal("client did not connect")
}
```

## 判定「Put 送达」

```go
var delivered int64
s.PutHandleFunc("p", func(_ *udp.Servers, _ *udp.ClientInfo, _ []byte) error {
	atomic.AddInt64(&delivered, 1)
	return nil
})
c.Put("p", []byte("x"))
if !waitFor(t, 2*time.Second, "server receives put", func() bool { return atomic.LoadInt64(&delivered) >= 1 }) {
	t.Fatal("put not delivered")
}
```

## 弱网/丢包测试（只能在库仓库内部做）

仓库的 `udp/internal/testproxy` 是 Go 的 `internal` 包，**外部项目无法导入**。外部测试若需要丢包模拟，请自建 UDP 代理（监听 `127.0.0.1:0`，转发到真实服务端，按概率丢弃），注意单客户端假设。

## 并发与竞态

- 本库对外 API 并发安全；但**你的 handler** 可能被多个 worker 并发调用，共享状态要加锁或用原子量。
- `-race` 需要 cgo/gcc：Linux/macOS 上 `go test -race ./...` 是标准做法；Windows 若无 gcc 需在 CI 的 Linux runner 跑。
- 相关环境变量：`CGO_ENABLED=1`。

## 不要断言的东西（易 flaky）

- 精确的 `Stats.RTT`（桶近似，粗时钟下可能为 0）。
- `PacketsReceived` 的精确数值（心跳、重传、分片数量都会影响）。
- 「一次 Put 只产生一条数据报」——大消息会被分片。
- `NoticeResult.Acked` 的顺序（并发扇出）。
- 依赖固定 `time.Sleep` 后立刻断言：改用轮询 + 超时。
