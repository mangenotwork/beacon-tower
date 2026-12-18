# 场景代码模板

> 所有片段都按 v1.0.0 API 编写；`s`/`c` 指已构造的 `*udp.Servers`/`*udp.Client`，`udp` 是库包名。
> 凭据统一变量：`code := "your-connect-code"`、`secret := "your-16-byte-secret!"`。

## 1. 周期上报 + 观察最终结果

```go
// 服务端
if err := s.PutHandleFunc("metric", func(_ *udp.Servers, c *udp.ClientInfo, body []byte) error {
	if len(body) == 0 {
		return errors.New("empty metric") // 客户端会收到 StatusHandlerError 并放弃该消息
	}
	log.Printf("metric from %s(%s): %s", c.Name, c.Addr, body)
	return nil
}); err != nil {
	return err
}

// 客户端：结果回调（在收包 worker 里执行，不能阻塞）
if err := c.PutResultHandleFunc(func(_ *udp.Client, r udp.PutResult) {
	if r.Err != nil {
		log.Printf("上报被拒 label=%s status=%s err=%v", r.Label, r.Status, r.Err)
	}
}); err != nil {
	return err
}
_ = c.Put("metric", []byte(`{"cpu":0.42}`)) // 只代表入队；网络问题由积压+重传兜底
```

## 2. 服务端下发指令（单播 / 广播 / Put 回推）

```go
// 客户端必须先注册，否则服务端只拿到「已送达」而业务未执行
if err := c.NoticeHandleFunc("config", func(_ *udp.Client, data []byte) {
	log.Printf("new config: %s", data)
}); err != nil {
	return err
}

// 单播（第一个参数是客户端 name；"" 等价于 "client"）
res, err := s.Notice("node1", "config", cfgBytes, &udp.NoticeRetry{MaxRetry: 3, RetryInterval: 200 * time.Millisecond})
if errors.Is(err, udp.ErrNoticePartial) {
	log.Printf("partial: failed=%v", res.Failed) // "name@addr" 列表
} else if err != nil {
	return err
}

// 广播
res, err = s.NoticeAll("config", cfgBytes, nil)

// 在 Put 回调里用 ClientInfo 直接回推（无需知道 name）
if err := s.PutHandleFunc("hello", func(sv *udp.Servers, ci *udp.ClientInfo, _ []byte) error {
	_, _ = sv.Set(ci, "config", cfgBytes, nil)
	return nil
}); err != nil {
	return err
}
```

## 3. 请求-响应（双向 Get）

```go
// 客户端问服务端
rsp, err := c.GetTimeout("status", []byte("query"), time.Second)
switch {
case errors.Is(err, udp.ErrTimeout), errors.Is(err, udp.ErrNotConnected):
	// 可重试
case errors.Is(err, udp.ErrRemoteError):
	var re *udp.RemoteError
	if errors.As(err, &re) {
		log.Printf("业务码=%d status=%s data=%s", re.HandlerCode, re.Status, rsp)
	}
case err != nil:
	return err
}

// 服务端问客户端：handler 注册在客户端！
if err := c.GetHandleFunc("runtime", func(_ *udp.Client, param []byte) (int, []byte) {
	return udp.HandlerOK, []byte("ok")
}); err != nil {
	return err
}
rsp, err = s.Get("runtime", "node1", nil)

// 带 ctx 取消
if _, err = c.GetContext(ctx, "status", nil); err != nil && errors.Is(err, context.Canceled) {
	// 调用方主动放弃
}

// Put 回调里直接针对 ClientInfo 问
rsp, err = s.GetFromClientTimeout(ci, time.Second, "runtime", nil)
```

## 4. 断网补发（弱网/停机必配）

```go
c, err := udp.NewClient("10.0.0.1:9000",
	udp.WithName("node1"),
	udp.WithConnectCode(code),
	udp.WithSecret(secret),
	udp.WithBacklogDir("/var/lib/agent"), // 关键：显式开启落盘（文件名 <name>.udb）
	udp.WithBacklogMemMax(5000),          // 内存上限，超出落盘
	udp.WithBacklogBatch(64),             // 每次补发条数，防恢复瞬间雪崩
	udp.WithReconnectBackoff(500*time.Millisecond, 30*time.Second),
)
if err != nil {
	return err
}
if err := c.Start(); err != nil { // Start 会加载已落盘积压
	return err
}
defer c.Stop() // Stop 会 compact 落盘；SIGKILL 前未落盘的消息会丢
```

## 5. 大消息（自动分片，双端一致）

```go
opts := []udp.Option{
	udp.WithConnectCode(code),
	udp.WithSecret(secret),
	udp.WithMaxMessage(256 << 10), // 单条上限（1KiB–1MiB）
	udp.WithMaxDatagram(1400),    // 单包上限（含 30B 头+16B tag）
}
s, err := udp.NewServers("0.0.0.0", 9000, opts...)
if err != nil {
	return err
}
c, err := udp.NewClient("host:9000", append(opts, udp.WithName("node1"), udp.WithBacklogDir("/var/lib/agent"))...)
if err != nil {
	return err
}
if err := s.Start(); err != nil {
	return err
}
if err := c.Start(); err != nil {
	return err
}
defer c.Stop()
defer s.Stop()
// 单分片明文 = maxDatagram-46（1400 → 1354B）；Get 请求/应答与 Notice 同样自动分片
```

## 6. 嵌入宿主程序（不接管信号）

```go
s, err := udp.NewServers("127.0.0.1", 9000, udp.WithConnectCode(code), udp.WithSecret(secret))
if err != nil {
	return err
}
c, err := udp.NewClient("127.0.0.1:9000", udp.WithName("node1"), udp.WithConnectCode(code), udp.WithSecret(secret))
if err != nil {
	return err
}
if err := s.Start(); err != nil {
	return err
}
if err := c.Start(); err != nil {
	return err
}

ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
defer cancel()
_ = c.StopContext(ctx) // 超时返回 ctx.Err()，后台仍会完成停止
_ = s.StopContext(ctx)
// 同进程可起任意多套实例（状态全实例级，无全局变量）
```

## 7. 安全上线

```go
s, err := udp.NewServers("0.0.0.0", 9000,
	udp.WithConnectCode(code),
	udp.WithSecret(secret),
	udp.WithIPAllowList([]string{"10.0.0.0/8"}),
	udp.WithIPDenyList([]string{"10.9.9.9"}),
	udp.WithNameAllowList([]string{"node1", "node2"}),
	udp.WithRateLimit(500, 100), // 每 IP 令牌桶
)
if err != nil {
	return err
}
c, err := udp.NewClient("10.0.0.1:9000",
	udp.WithConnectCode(code),
	udp.WithSecret(secret),
	udp.WithServerName("center"), // 校验服务端身份，防假中心端
)
if err != nil {
	return err
}

// 轮换（不停机）：服务端先给宽限期，客户端逐个轮换
if err := s.RotateSecret(newSecret, 10*time.Minute); err != nil {
	return err
}
if err := c.RotateSecret(newSecret); err != nil { // 立即用新密钥重握手
	return err
}
```

## 8. 可观测性（接监控）

```go
s.OnEvent(func(ev udp.Event) {
	log.Printf("event=%s name=%s addr=%s reason=%s", ev.Type, ev.Name, ev.Addr, ev.Reason)
})
http.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = fmt.Fprint(w, s.Stats().PrometheusText("beacon_tower"))
})
// 排障时临时打开：debug 日志 + 脱敏数据报轨迹
// udp.WithLogger(udp.NewDebugLogger(os.Stderr)), udp.WithLogLevel(udp.LogLevelDebug), udp.WithPacketTrace(true)
```

## 9. 业务编解码（库只传 `[]byte`）

```go
// 推荐：在负载里自己 JSON/protobuf，不要改库的线格式
type metricPayload struct {
	Name string    `json:"name"`
	At   time.Time `json:"at"`
	Vals map[string]float64 `json:"vals"`
}
body, err := json.Marshal(metricPayload{Name: "cpu", At: time.Now(), Vals: map[string]float64{"load": 0.42}})
if err != nil {
	return err
}
if err := c.Put("metric", body); err != nil {
	return err
}

// 服务端侧解码
if err := s.PutHandleFunc("metric", func(_ *udp.Servers, _ *udp.ClientInfo, body []byte) error {
	var m metricPayload
	if err := json.Unmarshal(body, &m); err != nil {
		return err // 返回 error 客户端会放弃（数据格式坏，重试无意义）
	}
	return nil
}); err != nil {
	return err
}
```

## 10. 客户端侧也要能收指令 + 上报（常见 Agent 形态）

```go
// 指令处理器：签名必须是 func(*udp.Client, []byte)
onCommand := func(_ *udp.Client, data []byte) {
	log.Printf("cmd: %s", data)
}

c, err := udp.NewClient(host,
	udp.WithName("agent-01"),
	udp.WithConnectCode(code),
	udp.WithSecret(secret),
	udp.WithServerName("center"),
	udp.WithBacklogDir("data/"), // 断网补发
)
if err != nil {
	return err
}
if err := c.NoticeHandleFunc("cmd", onCommand); err != nil { // 收指令
	return err
}
if err := c.GetHandleFunc("probe", func(_ *udp.Client, _ []byte) (int, []byte) { // 被服务端问
	return udp.HandlerOK, []byte("alive")
}); err != nil {
	return err
}
if err := c.Start(); err != nil {
	return err
}
defer c.Stop()
```
