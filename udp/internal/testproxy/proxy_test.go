package testproxy_test

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/mangenotwork/beacon-tower/udp/internal/testproxy"
)

// ---------- 测试基础设施 ----------

// echoServer 起一个 UDP echo 后端：收到什么就原样回给发送方。
func echoServer(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听 echo 后端: %v", err)
	}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if _, err := conn.WriteToUDP(buf[:n], addr); err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return conn.LocalAddr().String()
}

// capture 是一个只收不回的 UDP 后端，用于确定性地断言到达的包数与内容。
type capture struct {
	conn *net.UDPConn

	mu    sync.Mutex
	items [][]byte
}

func newCapture(t *testing.T) *capture {
	t.Helper()
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听 capture 后端: %v", err)
	}
	c := &capture{conn: conn}
	go func() {
		buf := make([]byte, 2048)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			item := append([]byte(nil), buf[:n]...)
			c.mu.Lock()
			c.items = append(c.items, item)
			c.mu.Unlock()
		}
	}()
	t.Cleanup(func() { _ = conn.Close() })
	return c
}

func (c *capture) addr() string {
	return c.conn.LocalAddr().String()
}

func (c *capture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.items)
}

func (c *capture) snapshot() [][]byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([][]byte(nil), c.items...)
}

func newProxy(t *testing.T, cfg testproxy.Config) *testproxy.Proxy {
	t.Helper()
	p, err := testproxy.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return p
}

func dialProxy(t *testing.T, addr string) *net.UDPConn {
	t.Helper()
	raddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatalf("解析代理地址 %q: %v", addr, err)
	}
	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatalf("连接代理: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writePacket(t *testing.T, conn *net.UDPConn, payload string) {
	t.Helper()
	if _, err := conn.Write([]byte(payload)); err != nil {
		t.Fatalf("发送 %q: %v", payload, err)
	}
}

func readPacket(t *testing.T, conn *net.UDPConn, timeout time.Duration) ([]byte, error) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		t.Fatalf("设置读超时: %v", err)
	}
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func requireTimeout(t *testing.T, conn *net.UDPConn, timeout time.Duration) {
	t.Helper()
	_, err := readPacket(t, conn, timeout)
	if err == nil {
		t.Fatalf("期望超时，却收到了数据")
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("期望超时错误，实际: %v", err)
	}
}

func requirePacket(t *testing.T, conn *net.UDPConn, timeout time.Duration, want string) {
	t.Helper()
	got, err := readPacket(t, conn, timeout)
	if err != nil {
		t.Fatalf("期望收到 %q，读失败: %v", want, err)
	}
	if string(got) != want {
		t.Fatalf("收到 %q，期望 %q", string(got), want)
	}
}

// waitFor 轮询 cond 直到为真或超时；替代固定 sleep。
func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待超时: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitStats(t *testing.T, p *testproxy.Proxy, timeout time.Duration, what string, cond func(testproxy.Stats) bool) testproxy.Stats {
	t.Helper()
	waitFor(t, timeout, what, func() bool { return cond(p.Stats()) })
	return p.Stats()
}

// ---------- 核心场景（契约要求） ----------

func TestZeroDamageRoundTrip(t *testing.T) {
	echo := echoServer(t)
	p := newProxy(t, testproxy.Config{TargetAddr: echo})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "hello-beacon")
	requirePacket(t, conn, 500*time.Millisecond, "hello-beacon")

	st := waitStats(t, p, 300*time.Millisecond, "零损伤往返统计", func(s testproxy.Stats) bool {
		return s.Received >= 2 && s.Forwarded >= 2 && s.Dropped == 0
	})
	if st.Duplicated != 0 || st.Reordered != 0 {
		t.Fatalf("零损伤配置下不应出现复制/乱序: %+v", st)
	}
}

func TestLossRateOneDropsAll(t *testing.T) {
	cap := newCapture(t)
	p := newProxy(t, testproxy.Config{TargetAddr: cap.addr(), LossRate: 1})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "dropped")
	// 丢包在代理内就发生，后端不应收到任何数据；短等后确认。
	time.Sleep(60 * time.Millisecond)
	if got := cap.count(); got != 0 {
		t.Fatalf("LossRate=1 时后端应收到 0 个包，实际 %d", got)
	}
	st := p.Stats()
	if st.Received != 1 || st.Dropped != 1 || st.Forwarded != 0 {
		t.Fatalf("统计不符合丢包预期: %+v", st)
	}
}

func TestDropFirstToServer(t *testing.T) {
	cap := newCapture(t)
	p := newProxy(t, testproxy.Config{TargetAddr: cap.addr(), DropFirstToServer: 1})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "first")
	time.Sleep(60 * time.Millisecond)
	if got := cap.count(); got != 0 {
		t.Fatalf("首包应被丢弃，后端却收到 %d 个包", got)
	}

	writePacket(t, conn, "second")
	waitFor(t, 300*time.Millisecond, "第二包到达后端", func() bool { return cap.count() >= 1 })
	if items := cap.snapshot(); len(items) != 1 || string(items[0]) != "second" {
		t.Fatalf("后端收到 %v，期望恰好一条 \"second\"", items)
	}
	st := waitStats(t, p, 300*time.Millisecond, "DropFirst 统计", func(s testproxy.Stats) bool {
		return s.Dropped == 1 && s.Forwarded == 1 && s.Received == 2
	})
	if st.Forwarded != 1 {
		t.Fatalf("统计不符合 DropFirst 预期: %+v", st)
	}
}

func TestDuplicateRateOne(t *testing.T) {
	cap := newCapture(t)
	p := newProxy(t, testproxy.Config{TargetAddr: cap.addr(), DuplicateRate: 1})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "dup")
	waitFor(t, 300*time.Millisecond, "复制包到达后端", func() bool { return cap.count() >= 2 })
	items := cap.snapshot()
	if len(items) != 2 {
		t.Fatalf("DuplicateRate=1 应恰好复制一份，后端收到 %d 个包", len(items))
	}
	for i, item := range items {
		if string(item) != "dup" {
			t.Fatalf("第 %d 个副本内容为 %q，期望 \"dup\"", i, string(item))
		}
	}
	st := waitStats(t, p, 300*time.Millisecond, "复制统计", func(s testproxy.Stats) bool {
		return s.Duplicated == 1 && s.Forwarded == 2 && s.Received == 1 && s.Dropped == 0
	})
	if st.Forwarded != 2 {
		t.Fatalf("统计不符合复制预期: %+v", st)
	}
}

func TestReorderStillDelivers(t *testing.T) {
	echo := echoServer(t)
	p := newProxy(t, testproxy.Config{
		TargetAddr:   echo,
		ReorderRate:  1,
		ReorderDelay: 25 * time.Millisecond,
	})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "a")
	writePacket(t, conn, "b")

	got := make(map[string]bool)
	for i := 0; i < 2; i++ {
		payload, err := readPacket(t, conn, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("第 %d 个回包读取失败: %v", i+1, err)
		}
		got[string(payload)] = true
	}
	if !got["a"] || !got["b"] {
		t.Fatalf("乱序路径不应丢包，实际收到 %v", got)
	}
	waitFor(t, 300*time.Millisecond, "乱序计数", func() bool { return p.Stats().Reordered >= 2 })
}

// TestDropFirstDirectionSeparation 验证 DropFirst 严格按方向计数：
// 只给 s→c 装填丢弃，c→s 必须照常转发（请求能到后端，回包被丢）。
func TestDropFirstDirectionSeparation(t *testing.T) {
	echo := echoServer(t)
	p := newProxy(t, testproxy.Config{TargetAddr: echo, DropFirstToClient: 2})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "a")
	requireTimeout(t, conn, 120*time.Millisecond)
	writePacket(t, conn, "b")
	requireTimeout(t, conn, 120*time.Millisecond)
	writePacket(t, conn, "c")
	requirePacket(t, conn, 300*time.Millisecond, "c")

	st := waitStats(t, p, 300*time.Millisecond, "方向分离统计", func(s testproxy.Stats) bool {
		return s.Dropped == 2 && s.Forwarded >= 4
	})
	// a/b 两个请求各 1 次转发，c 请求 1 次 + c 回包 1 次 = 4。
	if st.Forwarded != 4 || st.Received != 6 {
		t.Fatalf("c→s 不应被 s→c 的 DropFirst 影响: %+v", st)
	}
}

// ---------- 运行中重装填 / 动态设置 ----------

func TestSetDropFirstAtRuntime(t *testing.T) {
	echo := echoServer(t)
	p := newProxy(t, testproxy.Config{TargetAddr: echo})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "r1")
	requirePacket(t, conn, 300*time.Millisecond, "r1")

	p.SetDropFirstToServer(1)
	writePacket(t, conn, "r2")
	requireTimeout(t, conn, 120*time.Millisecond)

	writePacket(t, conn, "r3")
	requirePacket(t, conn, 300*time.Millisecond, "r3")

	p.SetDropFirstToClient(1)
	writePacket(t, conn, "r4")
	requireTimeout(t, conn, 150*time.Millisecond)

	writePacket(t, conn, "r5")
	requirePacket(t, conn, 300*time.Millisecond, "r5")

	// r2 丢了请求，r4 丢了回包：两次丢弃、没有额外丢包。
	st := p.Stats()
	if st.Dropped != 2 {
		t.Fatalf("动态 DropFirst 丢弃数应为 2: %+v", st)
	}
}

func TestSetLossRateAtRuntime(t *testing.T) {
	cap := newCapture(t)
	p := newProxy(t, testproxy.Config{TargetAddr: cap.addr()})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "l1")
	waitFor(t, 300*time.Millisecond, "首个包到达", func() bool { return cap.count() >= 1 })

	p.SetLossRate(1, 0)
	writePacket(t, conn, "l2")
	writePacket(t, conn, "l3")
	time.Sleep(60 * time.Millisecond)
	if got := cap.count(); got != 1 {
		t.Fatalf("SetLossRate(1,0) 后 c→s 应全丢，后端收到 %d 个包", got)
	}

	p.SetLossRate(0, 0)
	writePacket(t, conn, "l4")
	waitFor(t, 300*time.Millisecond, "恢复后包到达", func() bool { return cap.count() >= 2 })

	if got := cap.count(); got != 2 {
		t.Fatalf("恢复后应恰好累计 2 个包，实际 %d", got)
	}
	st := waitStats(t, p, 300*time.Millisecond, "动态丢包统计", func(s testproxy.Stats) bool {
		return s.Received == 4 && s.Dropped == 2 && s.Forwarded == 2
	})
	if st.Forwarded != 2 {
		t.Fatalf("动态丢包统计不符: %+v", st)
	}
}

func TestResetStats(t *testing.T) {
	echo := echoServer(t)
	p := newProxy(t, testproxy.Config{TargetAddr: echo})
	conn := dialProxy(t, p.Addr())

	writePacket(t, conn, "with-stats")
	requirePacket(t, conn, 300*time.Millisecond, "with-stats")
	if p.Stats() == (testproxy.Stats{}) {
		t.Fatal("往返后统计不应为零")
	}

	p.ResetStats()
	if got := p.Stats(); got != (testproxy.Stats{}) {
		t.Fatalf("ResetStats 后应全零，实际 %+v", got)
	}
}

// ---------- 生命周期 / 确定性 / 配置校验 ----------

func TestCloseIdempotent(t *testing.T) {
	cap := newCapture(t)
	p, err := testproxy.New(testproxy.Config{TargetAddr: cap.addr()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	addr := p.Addr()
	if addr == "" {
		t.Fatal("Addr 不应为空")
	}
	if err := p.Close(); err != nil {
		t.Fatalf("首次 Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil: %v", err)
	}
	if p.Addr() != addr {
		t.Fatalf("Close 后 Addr 应保持稳定: %q -> %q", addr, p.Addr())
	}
	// Close 之后再取统计不应阻塞或 panic。
	_ = p.Stats()
	p.ResetStats()
}

func TestDeterministicSeed(t *testing.T) {
	capA, capB := newCapture(t), newCapture(t)
	baseCfg := testproxy.Config{
		LossRateToServer: 0.5,
		DuplicateRate:    0.5,
		Seed:             20261212,
	}
	cfgA, cfgB := baseCfg, baseCfg
	cfgA.TargetAddr = capA.addr()
	cfgB.TargetAddr = capB.addr()

	pA := newProxy(t, cfgA)
	pB := newProxy(t, cfgB)
	connA := dialProxy(t, pA.Addr())
	connB := dialProxy(t, pB.Addr())

	const n = 40
	for i := 0; i < n; i++ {
		payload := fmt.Sprintf("pkt-%02d", i)
		writePacket(t, connA, payload)
		writePacket(t, connB, payload)
	}

	waitFor(t, 600*time.Millisecond, "同种子两个代理输出一致", func() bool {
		sA, sB := pA.Stats(), pB.Stats()
		return sA == sB &&
			sA.Received == n &&
			uint64(capA.count()) == sA.Forwarded &&
			uint64(capB.count()) == sB.Forwarded
	})

	sA, sB := pA.Stats(), pB.Stats()
	if sA != sB {
		t.Fatalf("同 Seed 结果应一致: A=%+v B=%+v", sA, sB)
	}
	if capA.count() != capB.count() {
		t.Fatalf("同 Seed 到达数应一致: A=%d B=%d", capA.count(), capB.count())
	}
	if sA.Dropped == 0 || sA.Duplicated == 0 {
		t.Fatalf("该种子下应同时出现丢包与复制（用于验证确定性有意义）: %+v", sA)
	}
}

func TestConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  testproxy.Config
	}{
		{"空目标地址", testproxy.Config{}},
		{"目标地址不可解析", testproxy.Config{TargetAddr: "definitely-not-an-addr"}},
		{"LossRate 超上限", testproxy.Config{TargetAddr: "127.0.0.1:1", LossRate: 1.5}},
		{"DuplicateRate 为负", testproxy.Config{TargetAddr: "127.0.0.1:1", DuplicateRate: -0.1}},
		{"ReorderRate 超上限", testproxy.Config{TargetAddr: "127.0.0.1:1", ReorderRate: 2}},
		{"Delay 为负", testproxy.Config{TargetAddr: "127.0.0.1:1", Delay: -time.Millisecond}},
		{"LossRateToClient 为负", testproxy.Config{TargetAddr: "127.0.0.1:1", LossRateToClient: -1}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			p, err := testproxy.New(tc.cfg)
			if err == nil {
				_ = p.Close()
				t.Fatalf("期望配置校验失败，实际成功")
			}
		})
	}
}
