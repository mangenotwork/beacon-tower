package udp

// §4.5 可观测性（OBS-01~04）测试：Stats 扩展、事件 Hook、日志级别/包轨迹、Prometheus 文本。

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOBS01StatsSnapshot(t *testing.T) {
	var noticeN int64
	s := startTestServers(t, shortServerOpts()...)
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	if err := s.GetHandleFunc("echo", func(_ *Servers, param []byte) (int, []byte) {
		return HandlerOK, param
	}); err != nil {
		t.Fatalf("注册 get: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	if err := c.GetHandleFunc("cget", func(_ *Client, _ []byte) (int, []byte) {
		return HandlerOK, []byte("ok")
	}); err != nil {
		t.Fatalf("注册 cget: %v", err)
	}
	if err := c.NoticeHandleFunc("notice", func(*Client, []byte) { noticeN++ }); err != nil {
		t.Fatalf("注册 notice: %v", err)
	}
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}

	if err := c.Put("put", []byte("x")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitBacklogDrained(t, c, time.Second) {
		t.Fatal("Put 未确认")
	}
	if _, err := c.GetTimeout("echo", []byte("y"), time.Second); err != nil {
		t.Fatalf("客户端 Get: %v", err)
	}
	if _, err := s.Get("cget", "node1", nil); err != nil {
		t.Fatalf("服务端 Get: %v", err)
	}
	if _, err := c.Ping(); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if _, err := s.Notice("node1", "notice", []byte("n"), &NoticeRetry{MaxRetry: 1, RetryInterval: 50 * time.Millisecond}); err != nil {
		t.Fatalf("Notice: %v", err)
	}
	if !waitCondition(t, time.Second, "客户端收到通知", func() bool { return noticeN == 1 }) {
		t.Fatal("客户端未收到通知")
	}

	cs := c.Stats()
	if cs.PacketsReceived == 0 || cs.PacketsSent == 0 || cs.BytesReceived == 0 || cs.BytesSent == 0 {
		t.Fatalf("客户端网络计数异常: %+v", cs)
	}
	if cs.BacklogLength != 0 {
		t.Fatalf("客户端积压长度 = %d，期望 0", cs.BacklogLength)
	}
	if cs.GetRequests < 1 || cs.GetSuccesses < 1 {
		t.Fatalf("客户端 Get 计数异常: %+v", cs)
	}
	if cs.RTT.Count < 1 {
		t.Fatalf("客户端 RTT 样本数 = %d，期望 >=1", cs.RTT.Count)
	}
	if cs.RTT.P50 > cs.RTT.P95 || cs.RTT.P95 > cs.RTT.P99 {
		t.Fatalf("RTT 分位不单调: %+v", cs.RTT)
	}
	if cs.RTT.Max < 0 || cs.RTT.Avg < 0 {
		t.Fatalf("RTT 统计出现负值: %+v", cs.RTT)
	}

	ss := s.Stats()
	if ss.OnlineClients != 1 {
		t.Fatalf("服务端在线数 = %d，期望 1", ss.OnlineClients)
	}
	if ss.BytesReceived == 0 || ss.BytesSent == 0 {
		t.Fatalf("服务端字节计数异常: %+v", ss)
	}
	if ss.GetRequests < 1 || ss.GetSuccesses < 1 {
		t.Fatalf("服务端 Get 计数异常: %+v", ss)
	}
	if ss.NoticeSent < 1 || ss.NoticeAcked < 1 {
		t.Fatalf("服务端 Notice 计数异常: %+v", ss)
	}
}

func TestOBS01RTTHistogram(t *testing.T) {
	var tr rttTracker
	tr.observe(1 * time.Millisecond)
	tr.observe(10 * time.Millisecond)
	tr.observe(100 * time.Millisecond)
	st := tr.snapshot()
	if st.Count != 3 {
		t.Fatalf("Count = %d，期望 3", st.Count)
	}
	if st.Max != 100*time.Millisecond {
		t.Fatalf("Max = %v，期望 100ms", st.Max)
	}
	if st.P50 > st.P95 || st.P95 > st.P99 {
		t.Fatalf("分位不单调: %+v", st)
	}
	if st.Avg <= 0 || st.Avg >= st.Max {
		t.Fatalf("Avg = %v 异常", st.Avg)
	}
	if st.P99 > st.Max {
		t.Fatalf("P99=%v 不应大于 Max=%v", st.P99, st.Max)
	}
	if tr.snapshot().Count != 3 {
		t.Fatal("snapshot 不应改变计数")
	}
}

func TestOBS02Events(t *testing.T) {
	var mu sync.Mutex
	var serverEvents, clientEvents []Event
	record := func(dst *[]Event) func(Event) {
		return func(ev Event) {
			mu.Lock()
			*dst = append(*dst, ev)
			mu.Unlock()
		}
	}
	snapshot := func(src *[]Event) []Event {
		mu.Lock()
		defer mu.Unlock()
		out := make([]Event, len(*src))
		copy(out, *src)
		return out
	}
	hasType := func(evs []Event, typ EventType) bool {
		for _, ev := range evs {
			if ev.Type == typ {
				return true
			}
		}
		return false
	}

	s := startTestServers(t, shortServerOpts()...)
	s.OnEvent(record(&serverEvents))
	if err := s.PutHandleFunc("bad", func(*Servers, *ClientInfo, []byte) error {
		return ErrInvalidArgument
	}); err != nil {
		t.Fatalf("注册 bad put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), shortClientOpts(WithName("node1"))...)
	c.OnEvent(record(&clientEvents))
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}
	if !waitCondition(t, 2*time.Second, "服务端 connect 事件", func() bool {
		return hasType(snapshot(&serverEvents), EventConnect)
	}) {
		t.Fatalf("服务端未收到 connect 事件: %+v", snapshot(&serverEvents))
	}
	if !waitCondition(t, 2*time.Second, "客户端 connect 事件", func() bool {
		return hasType(snapshot(&clientEvents), EventConnect)
	}) {
		t.Fatalf("客户端未收到 connect 事件: %+v", snapshot(&clientEvents))
	}

	// Put handler 返回 error → 服务端 EventHandlerError，客户端结果回调路径也会发事件。
	if err := c.Put("bad", []byte("x")); err != nil {
		t.Fatalf("Put bad: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "服务端 handler_error 事件", func() bool {
		return hasType(snapshot(&serverEvents), EventHandlerError)
	}) {
		t.Fatalf("服务端未收到 handler_error 事件: %+v", snapshot(&serverEvents))
	}

	// 原始 UDP 发垃圾包 → 服务端按 auth 失败/丢弃处理并发事件。
	raw, err := net.Dial("udp", serverAddr(s))
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer func() { _ = raw.Close() }()
	if _, err := raw.Write([]byte("not-a-beacon-packet")); err != nil {
		t.Fatalf("raw write: %v", err)
	}
	if !waitCondition(t, 2*time.Second, "服务端 drop/auth 事件", func() bool {
		evs := snapshot(&serverEvents)
		return hasType(evs, EventAuthFailure) || hasType(evs, EventDrop)
	}) {
		t.Fatalf("服务端未收到 auth/drop 事件: %+v", snapshot(&serverEvents))
	}

	// 客户端主动停止 → 服务端超时后 EventDisconnect。
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !waitCondition(t, 3*time.Second, "服务端 disconnect 事件", func() bool {
		return hasType(snapshot(&serverEvents), EventDisconnect)
	}) {
		t.Fatalf("服务端未收到 disconnect 事件: %+v", snapshot(&serverEvents))
	}

	// 积压溢出事件：纯内存模式、MemMax=1，第二次 Put 触发 ErrBacklogFull。
	c2, err := NewClient("127.0.0.1:9", WithBacklogMemMax(1),
		WithInsecureDefaults(true), WithLogger(NopLogger()))
	if err != nil {
		t.Fatalf("NewClient c2: %v", err)
	}
	defer func() { _ = c2.Stop() }()
	var overflow int64
	c2.OnEvent(func(ev Event) {
		if ev.Type == EventBacklogOverflow {
			overflow++
		}
	})
	if err := c2.Put("p", []byte("1")); err != nil {
		t.Fatalf("Put1: %v", err)
	}
	if err := c2.Put("p", []byte("2")); err == nil {
		t.Fatal("MemMax=1 的第二次 Put 应失败")
	}
	if overflow == 0 {
		t.Fatal("未触发 backlog_overflow 事件")
	}
}

func TestOBS03LogLevelAndPacketTrace(t *testing.T) {
	rec := &secRecordingLogger{}
	s := startTestServers(t, WithLogger(rec), WithLogLevel(LogLevelDebug), WithPacketTrace(true),
		WithConnectCode(secConnect), WithSecret(secSecretA))
	if err := s.PutHandleFunc("put", func(*Servers, *ClientInfo, []byte) error { return nil }); err != nil {
		t.Fatalf("注册 put: %v", err)
	}
	c := startTestClient(t, serverAddr(s), WithLogger(rec), WithConnectCode(secConnect),
		WithSecret(secSecretA), WithName("node1"))
	if !waitConnected(t, c, 2*time.Second) {
		t.Fatal("未完成握手")
	}
	if err := c.Put("put", []byte("x")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if !waitBacklogDrained(t, c, 2*time.Second) {
		t.Fatal("Put 未确认")
	}

	lines := rec.snapshot()
	var hasConfig, hasTrace bool
	for _, line := range lines {
		if strings.Contains(line, "配置") && strings.Contains(line, "role=") {
			hasConfig = true
		}
		if strings.Contains(line, "packet rx") || strings.Contains(line, "packet tx") {
			hasTrace = true
		}
		for _, bad := range []string{secSecretA, secConnect} {
			if strings.Contains(line, bad) {
				t.Fatalf("日志泄漏凭据: %q", line)
			}
		}
	}
	if !hasConfig {
		t.Fatal("未输出脱敏生效配置")
	}
	if !hasTrace {
		t.Fatal("WithPacketTrace 未输出数据报轨迹")
	}

	// 只开 trace 不开 Debug 时不应输出轨迹（级别过滤生效）。
	rec2 := &secRecordingLogger{}
	s2 := startTestServers(t, WithLogger(rec2), WithLogLevel(LogLevelWarn), WithPacketTrace(true),
		WithConnectCode(secConnect), WithSecret(secSecretA))
	_ = s2
	for _, line := range rec2.snapshot() {
		if strings.Contains(line, "packet rx") {
			t.Fatal("Info/Warn 级别不应输出 debug 轨迹")
		}
	}
}

func TestOBS04PrometheusText(t *testing.T) {
	st := Stats{
		PacketsReceived: 10,
		PacketsSent:     9,
		PacketsDropped:  1,
		BytesReceived:   100,
		BytesSent:       90,
		AuthFailures:    2,
		RateLimited:     3,
		Replays:         4,
		GetRequests:     5,
		GetSuccesses:    4,
		GetTimeouts:     1,
		NoticeSent:      6,
		NoticeAcked:     6,
		NoticeFailed:    0,
		BacklogLength:   2,
		OnlineClients:   7,
		RTT: RTTStats{
			Count: 1,
			P50:   1 * time.Millisecond,
			P95:   2 * time.Millisecond,
			P99:   3 * time.Millisecond,
			Avg:   1500 * time.Microsecond,
			Max:   3 * time.Millisecond,
		},
	}
	text := st.PrometheusText("beacon-test") // 非法字符 - 会被规整为 _
	for _, want := range []string{
		"# HELP beacon_test_packets_received_total",
		"# TYPE beacon_test_packets_received_total counter",
		"beacon_test_packets_received_total 10",
		"beacon_test_packets_sent_total 9",
		"beacon_test_bytes_received_total 100",
		"beacon_test_rate_limited_total 3",
		"beacon_test_get_requests_total 5",
		"beacon_test_notice_acked_total 6",
		"beacon_test_backlog_length 2",
		"beacon_test_online_clients 7",
		"beacon_test_rtt_samples_total 1",
		"beacon_test_rtt_p50_nanoseconds 1000000",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Prometheus 输出缺少 %q\n%s", want, text)
		}
	}
	if strings.Contains(text, " ") == false {
		t.Fatal("输出为空")
	}

	// 无 RTT 样本时不输出 rtt 分位 gauge。
	empty := Stats{}.PrometheusText("")
	if !strings.Contains(empty, "beacon_tower_packets_received_total 0") {
		t.Fatal("空 Stats 应输出默认前缀的 0 值指标")
	}
	if strings.Contains(empty, "rtt_p50") {
		t.Fatal("无样本时不应输出 RTT 分位")
	}
}
