package testproxy

// 边界测试（task-16）：clampRate / SetDropFirst* 负值归一化 / Close 之后调用 /
// write 错误路径 / plan 抖动延迟 / deliver 取消 / run 的「尚无客户端」丢弃路径。
//
// 同目录 proxy_test.go 使用 package testproxy_test（外部测试）；本文件需要访问
// clampRate、Proxy 私有字段等实现细节，所以使用 package testproxy。
//
// 约定：不 sleep；等待异步 goroutine 时只轮询统计 + runtime.Gosched()，或利用
// Close 的 wg.Wait 做确定性同步。

import (
	"math"
	"math/rand"
	"net"
	"runtime"
	"strings"
	"testing"
	"time"
)

// edgeTargetAddr 是只用地址解析、不会真正收发的后端地址（这些用例不依赖后端）。
const edgeTargetAddr = "127.0.0.1:1"

// edgeNewProxy 创建真实代理并保证测试结束时 Close。
func edgeNewProxy(t *testing.T, cfg Config) *Proxy {
	t.Helper()
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New(%+v): %v", cfg, err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return p
}

// edgeProxyState 在锁内读取损伤参数，用于断言归一化/覆盖结果。
func edgeProxyState(p *Proxy) (lossToServer, lossToClient float64, dropToServer, dropToClient int, reorderDelay time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lossToServer, p.lossToClient, p.dropFirstToServer, p.dropFirstToClient, p.reorderDelay
}

// TestTestproxyEdge_ClampRate 表驱动覆盖 clampRate 的 NaN / ±Inf / 负值 /
// 大于 1 / 0 / 1 / 区间内取值。
func TestTestproxyEdge_ClampRate(t *testing.T) {
	cases := []struct {
		name string
		in   float64
		want float64
	}{
		// 修复后：NaN 显式夹到 0（此前只用 <0 / >1 比较会让 NaN 绕过校验）。
		{"NaN 夹到 0", math.NaN(), 0},
		{"+Inf 夹到 1", math.Inf(1), 1},
		{"-Inf 夹到 0", math.Inf(-1), 0},
		{"负值夹到 0", -2.5, 0},
		{"负零", math.Copysign(0, -1), 0},
		{"0 保持 0", 0, 0},
		{"1 保持 1", 1, 1},
		{"大于 1 夹到 1", 3.5, 1},
		{"区间内保持原值", 0.375, 0.375},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got := clampRate(tc.in)
			if math.IsNaN(got) || got != tc.want {
				t.Fatalf("clampRate(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestTestproxyEdge_ConfigNormalization 覆盖 New 的损伤参数归一化分支：
// 方向覆盖值生效、ReorderDelay 覆盖生效、负值 DropFirst 不生效（保持 0）、
// 未覆盖时回落到 LossRate 与默认乱序延迟。
func TestTestproxyEdge_ConfigNormalization(t *testing.T) {
	p := edgeNewProxy(t, Config{
		TargetAddr:        edgeTargetAddr,
		LossRate:          0.25,
		LossRateToServer:  0.5,
		LossRateToClient:  0.75,
		Delay:             2 * time.Millisecond,
		Jitter:            time.Millisecond,
		ReorderDelay:      3 * time.Millisecond,
		DropFirstToServer: -4,
		DropFirstToClient: -9,
	})
	lossS, lossC, dropS, dropC, reorder := edgeProxyState(p)
	if lossS != 0.5 || lossC != 0.75 {
		t.Fatalf("方向丢包覆盖值 = (%v, %v), want (0.5, 0.75)", lossS, lossC)
	}
	if reorder != 3*time.Millisecond {
		t.Fatalf("ReorderDelay = %v, want 3ms", reorder)
	}
	if dropS != 0 || dropC != 0 {
		t.Fatalf("负值 DropFirst 应保持 0，实际 server=%d client=%d", dropS, dropC)
	}

	// 未配置方向覆盖与 ReorderDelay：两侧都用 LossRate，乱序延迟用默认值。
	q := edgeNewProxy(t, Config{TargetAddr: edgeTargetAddr, LossRate: 0.25})
	lossS, lossC, _, _, reorder = edgeProxyState(q)
	if lossS != 0.25 || lossC != 0.25 {
		t.Fatalf("LossRate 应双向生效，实际 (%v, %v)", lossS, lossC)
	}
	if reorder != defaultReorderDelay {
		t.Fatalf("默认 ReorderDelay = %v, want %v", reorder, defaultReorderDelay)
	}
}

// TestTestproxyEdge_SetLossRateClamping 覆盖 SetLossRate 的夹取语义（含 NaN 归一）。
func TestTestproxyEdge_SetLossRateClamping(t *testing.T) {
	p := edgeNewProxy(t, Config{TargetAddr: edgeTargetAddr})

	p.SetLossRate(-2, 5)
	lossS, lossC, _, _, _ := edgeProxyState(p)
	if lossS != 0 || lossC != 1 {
		t.Fatalf("SetLossRate(-2, 5) = (%v, %v), want (0, 1)", lossS, lossC)
	}

	p.SetLossRate(0.25, 0.75)
	lossS, lossC, _, _, _ = edgeProxyState(p)
	if lossS != 0.25 || lossC != 0.75 {
		t.Fatalf("SetLossRate(0.25, 0.75) = (%v, %v), want (0.25, 0.75)", lossS, lossC)
	}

	p.SetLossRate(math.NaN(), 0.5)
	lossS, lossC, _, _, _ = edgeProxyState(p)
	if math.IsNaN(lossS) || lossS != 0 || lossC != 0.5 {
		t.Fatalf("SetLossRate(NaN, 0.5) = (%v, %v), want (0, 0.5)", lossS, lossC)
	}
}

// TestTestproxyEdge_SetDropFirstNegativeClampsToZero 覆盖 SetDropFirst* 的
// 「覆盖旧值、负值归零」语义。
func TestTestproxyEdge_SetDropFirstNegativeClampsToZero(t *testing.T) {
	p := edgeNewProxy(t, Config{TargetAddr: edgeTargetAddr})

	p.SetDropFirstToServer(3)
	p.SetDropFirstToClient(5)
	_, _, dropS, dropC, _ := edgeProxyState(p)
	if dropS != 3 || dropC != 5 {
		t.Fatalf("SetDropFirst* 正数覆盖 = (%d, %d), want (3, 5)", dropS, dropC)
	}

	p.SetDropFirstToServer(-1)
	p.SetDropFirstToClient(-1)
	_, _, dropS, dropC, _ = edgeProxyState(p)
	if dropS != 0 || dropC != 0 {
		t.Fatalf("负值应归零，实际 server=%d client=%d", dropS, dropC)
	}
}

// TestTestproxyEdge_CallsAfterClose 覆盖 Close 之后重复 Close、Set/Stats/ResetStats
// 与 Addr 必须安全（不 panic、不阻塞）。
func TestTestproxyEdge_CallsAfterClose(t *testing.T) {
	p, err := New(Config{TargetAddr: edgeTargetAddr})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("重复 Close 应返回 nil: %v", err)
	}
	addr := p.Addr()

	// Close 之后再次 Set 必须走同一条锁路径且正常。
	p.SetDropFirstToServer(-3)
	p.SetDropFirstToClient(-7)
	p.SetLossRate(1, 0)
	_, _, dropS, dropC, _ := edgeProxyState(p)
	if dropS != 0 || dropC != 0 {
		t.Fatalf("Close 后 SetDropFirst 负值应归零，实际 server=%d client=%d", dropS, dropC)
	}
	if st := p.Stats(); st != (Stats{}) {
		t.Fatalf("Close 后 Stats 应为零，实际 %+v", st)
	}
	p.ResetStats()
	if st := p.Stats(); st != (Stats{}) {
		t.Fatalf("Close 后 ResetStats 应清零，实际 %+v", st)
	}
	if p.Addr() != addr {
		t.Fatalf("Close 后 Addr 应保持稳定: %q -> %q", addr, p.Addr())
	}
}

// TestTestproxyEdge_NewValidation 覆盖 checkRate 的方向丢包分支错误返回，
// 并确认出错时返回 nil Proxy。
func TestTestproxyEdge_NewValidation(t *testing.T) {
	p, err := New(Config{TargetAddr: edgeTargetAddr, LossRateToServer: -0.1})
	if err == nil {
		_ = p.Close()
		t.Fatal("LossRateToServer=-0.1 应被拒绝")
	}
	if p != nil {
		t.Fatalf("出错时应返回 nil Proxy，实际 %v", p)
	}
	if !strings.Contains(err.Error(), "LossRateToServer") {
		t.Fatalf("错误信息应指明字段名，实际 %v", err)
	}
}

// TestTestproxyEdge_WriteSuccessAndFailure 覆盖 write 的成功与失败分支：
// 失败不得计入 Forwarded；同时覆盖 Close 的 nil 连接防御分支。
func TestTestproxyEdge_WriteSuccessAndFailure(t *testing.T) {
	p := &Proxy{done: make(chan struct{})}
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}

	// 写已关闭的 socket：错误路径，Forwarded 保持 0。
	dead, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听临时 socket: %v", err)
	}
	if err := dead.Close(); err != nil {
		t.Fatalf("关闭临时 socket: %v", err)
	}
	p.write(dead, dst, []byte("lost"))
	if got := p.Stats().Forwarded; got != 0 {
		t.Fatalf("写失败不应计入 Forwarded，实际 %d", got)
	}

	// 正常写：Forwarded 恰好 +1。
	live, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听 live socket: %v", err)
	}
	defer func() { _ = live.Close() }()
	p.write(live, dst, []byte("ok"))
	if got := p.Stats().Forwarded; got != 1 {
		t.Fatalf("写成功应计入 1 次 Forwarded，实际 %d", got)
	}

	// 手工构造的 Proxy 没有 front/back：Close 必须走 nil 防御分支。
	if err := p.Close(); err != nil {
		t.Fatalf("Close(nil conn Proxy): %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("重复 Close(nil conn Proxy): %v", err)
	}
}

// TestTestproxyEdge_DeliverCanceledByClose 覆盖 deliver 的 select done 分支：
// 延迟极长、Close 先到，必须被取消且不计 Forwarded。
func TestTestproxyEdge_DeliverCanceledByClose(t *testing.T) {
	live, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听 live socket: %v", err)
	}
	defer func() { _ = live.Close() }()

	p := &Proxy{done: make(chan struct{})}
	// 1 小时延迟：测试内 timer 不会就绪，可确定性命中 <-p.done 分支。
	// Close 的 wg.Wait 保证异步 goroutine 已退出，无需 sleep。
	p.deliver(live, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, []byte("late"), time.Hour)
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := p.Stats().Forwarded; got != 0 {
		t.Fatalf("被 Close 取消的延迟发送不应写出，Forwarded=%d", got)
	}
}

// TestTestproxyEdge_PlanJitterDelay 覆盖 plan 的抖动分支：基础延迟为 0 时，
// 有抖动也不得出现 0 延迟（抖动取值域为 (0, Jitter]），且不依赖真实时间。
func TestTestproxyEdge_PlanJitterDelay(t *testing.T) {
	p := &Proxy{
		done:         make(chan struct{}),
		rndToServer:  rand.New(rand.NewSource(11)),
		rndToClient:  rand.New(rand.NewSource(12)),
		jitter:       time.Millisecond,
		reorderDelay: defaultReorderDelay,
	}

	copies, delay := p.plan(true)
	if copies != 1 {
		t.Fatalf("无丢包/复制时 copies = %d, want 1", copies)
	}
	if delay <= 0 || delay > p.jitter {
		t.Fatalf("抖动延迟 = %v, want (0, %v]", delay, p.jitter)
	}
	if got := p.Stats().Received; got != 1 {
		t.Fatalf("plan 后 Received = %d, want 1", got)
	}

	// 反向同样受抖动约束；多次调用验证确定性区间。
	for i := 0; i < 8; i++ {
		copies, delay = p.plan(false)
		if copies != 1 || delay <= 0 || delay > p.jitter {
			t.Fatalf("第 %d 次 plan(false) = (copies=%d, delay=%v), want (1, (0, %v])",
				i+1, copies, delay, p.jitter)
		}
	}
}

// TestTestproxyEdge_CloneAddr 覆盖 cloneAddr 的 nil 防御与深拷贝语义。
func TestTestproxyEdge_CloneAddr(t *testing.T) {
	if got := cloneAddr(nil); got != nil {
		t.Fatalf("cloneAddr(nil) = %v, want nil", got)
	}

	src := &net.UDPAddr{IP: net.IPv4(10, 1, 2, 3), Port: 4242, Zone: "eth0"}
	clone := cloneAddr(src)
	if clone == src {
		t.Fatal("cloneAddr 应返回新对象")
	}
	if !clone.IP.Equal(src.IP) || clone.Port != src.Port || clone.Zone != src.Zone {
		t.Fatalf("cloneAddr 字段不一致: clone=%+v src=%+v", clone, src)
	}
	// 修改源 IP 不得影响克隆（深拷贝）。
	src.IP[0] = 0xAA
	if clone.IP[0] == 0xAA {
		t.Fatal("cloneAddr 未复制 IP 切片，克隆被源对象修改污染")
	}
}

// TestTestproxyEdge_ServerDatagramWithoutClient 覆盖 run 的「s→c 尚无已知客户端」
// 丢弃分支：未收到任何 c→s 包时，服务端方向的数据报只计 Received+Dropped。
//
// 同步方式：写 back 后轮询 Stats + runtime.Gosched()（不 sleep）；该分支在同一
// 临界区内一次性递增 Received/Dropped，因此看到 Received=1 时 Dropped 已就绪。
func TestTestproxyEdge_ServerDatagramWithoutClient(t *testing.T) {
	p, err := New(Config{TargetAddr: edgeTargetAddr, Seed: 7})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	p.mu.Lock()
	client := p.client
	backLocal, ok := p.back.LocalAddr().(*net.UDPAddr)
	p.mu.Unlock()
	if client != nil {
		t.Fatal("新代理不应已有客户端地址")
	}
	if !ok {
		t.Fatal("back.LocalAddr() 不是 *net.UDPAddr")
	}

	// back 监听在 0.0.0.0:port，向 127.0.0.1:port 发送即可被其读取。
	sender, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("监听 sender: %v", err)
	}
	defer func() { _ = sender.Close() }()
	dst := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: backLocal.Port}
	if _, err := sender.WriteToUDP([]byte("orphan-reply"), dst); err != nil {
		t.Fatalf("写 back 方向: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for p.Stats().Received == 0 {
		if time.Now().After(deadline) {
			t.Fatal("等待 s→c 方向处理数据报超时")
		}
		runtime.Gosched()
	}

	st := p.Stats()
	if st.Received != 1 || st.Dropped != 1 || st.Forwarded != 0 || st.Duplicated != 0 || st.Reordered != 0 {
		t.Fatalf("尚无客户端地址时的 s→c 数据报应只计 Received+Dropped: %+v", st)
	}
}
