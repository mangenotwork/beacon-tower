// Package testproxy 提供仅用于测试的弱网 UDP 代理。
//
// 它监听一个本地 UDP 端口（front）面向被测客户端，把数据报按配置注入丢包、
// 延迟、抖动、复制、乱序后转发给后端服务器（TargetAddr），再把服务端回包
// 按同样规则转回客户端。
//
// 设计约束：
//   - 这不是库 API，只服务于 udp 包的集成测试，不属于对外稳定承诺面。
//   - 单客户端假设：只记录最近一次在 front 收到数据的客户端地址用于回程，
//     多客户端会把回程地址串台；仅用于单客户端集成测试。
//   - 后端目标地址固定（启动时解析），不支持多后端。
//   - 确定性：同一 Seed 与同一输入序列得到同样的损伤判定；两个方向各用一条
//     独立随机序列，因此方向之间的调度顺序不影响各自结果。
//   - Close 幂等，并等待所有转发及延迟 goroutine 退出。
//
// 统计语义（Config 契约未细化的部分在此定义）：
//   - Received 为从两个方向读入的数据报总数；
//   - Forwarded 为成功写出的数据报数（含复制的副本，所以 Forwarded 可能
//     大于 Received）；
//   - Dropped 为主动丢弃数（DropFirst、LossRate、以及 s→c 尚无已知客户端）；
//   - Duplicated 为额外复制出的副本数（不含原件）；
//   - Reordered 为走乱序延迟路径的数据报数。
package testproxy

import (
	"fmt"
	"math"
	"math/rand"
	"net"
	"sync"
	"time"
)

// defaultReorderDelay 是 ReorderDelay 未设置（<=0）时的默认乱序额外延迟。
const defaultReorderDelay = 20 * time.Millisecond

// readBufSize 是转发循环的读缓冲大小；测试用小包，4 KiB 足够覆盖 MTU 上限。
const readBufSize = 4096

// Config 是代理的损伤配置。
//
// LossRate 作用于双向；LossRateToServer / LossRateToClient 大于 0 时分别覆盖
// client→server / server→client 方向的丢包率。DuplicateRate 与 ReorderRate
// 作用于双向。Seed 为 0 时用时间戳生成随机种子，非 0 时同 Seed + 同输入序列
// 得到同样的结果。
type Config struct {
	TargetAddr        string
	LossRate          float64
	LossRateToServer  float64
	LossRateToClient  float64
	Delay             time.Duration
	Jitter            time.Duration
	DuplicateRate     float64
	ReorderRate       float64
	ReorderDelay      time.Duration
	DropFirstToServer int
	DropFirstToClient int
	Seed              int64
}

// Stats 是代理的统计快照。
type Stats struct {
	Received   uint64
	Forwarded  uint64
	Dropped    uint64
	Duplicated uint64
	Reordered  uint64
}

// Proxy 是一个运行中的弱网代理实例。
//
// 字段分为三组：不可变的路由信息（target/front/back/addr）、生命周期状态
// （done/closeOnce/wg）、以及由 mutex 保护的运行时可变状态（client/stats/
// 随机序列/损伤参数）。
type Proxy struct {
	target *net.UDPAddr
	addr   string
	front  *net.UDPConn // 面向客户端的一侧
	back   *net.UDPConn // 面向后端服务器的一侧

	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu           sync.Mutex
	client       *net.UDPAddr // 最近一次从 front 收到数据的客户端地址
	stats        Stats
	rndToServer  *rand.Rand // c→s 方向独立随机序列
	rndToClient  *rand.Rand // s→c 方向独立随机序列
	baseDelay    time.Duration
	jitter       time.Duration
	lossToServer float64
	lossToClient float64
	dupRate      float64
	reorderRate  float64
	reorderDelay time.Duration

	dropFirstToServer int
	dropFirstToClient int
}

// New 解析目标地址、启动两个本地监听并开始转发。
// 返回的 Proxy 必须调用 Close 释放资源。
func New(cfg Config) (*Proxy, error) {
	if cfg.TargetAddr == "" {
		return nil, fmt.Errorf("testproxy: TargetAddr 不能为空")
	}
	if err := checkRate("LossRate", cfg.LossRate); err != nil {
		return nil, err
	}
	if err := checkRate("LossRateToServer", cfg.LossRateToServer); err != nil {
		return nil, err
	}
	if err := checkRate("LossRateToClient", cfg.LossRateToClient); err != nil {
		return nil, err
	}
	if err := checkRate("DuplicateRate", cfg.DuplicateRate); err != nil {
		return nil, err
	}
	if err := checkRate("ReorderRate", cfg.ReorderRate); err != nil {
		return nil, err
	}
	if cfg.Delay < 0 || cfg.Jitter < 0 || cfg.ReorderDelay < 0 {
		return nil, fmt.Errorf("testproxy: Delay/Jitter/ReorderDelay 不能为负")
	}

	target, err := net.ResolveUDPAddr("udp", cfg.TargetAddr)
	if err != nil {
		return nil, fmt.Errorf("testproxy: 解析 TargetAddr %q: %w", cfg.TargetAddr, err)
	}

	front, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, fmt.Errorf("testproxy: 监听 front: %w", err)
	}
	back, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		_ = front.Close()
		return nil, fmt.Errorf("testproxy: 监听 back: %w", err)
	}

	seed := cfg.Seed
	if seed == 0 {
		seed = time.Now().UnixNano()
	}

	p := &Proxy{
		target:       target,
		addr:         front.LocalAddr().String(),
		front:        front,
		back:         back,
		done:         make(chan struct{}),
		rndToServer:  rand.New(rand.NewSource(seed)),
		rndToClient:  rand.New(rand.NewSource(seed ^ 0x2545f4914f6cdd1d)),
		baseDelay:    cfg.Delay,
		jitter:       cfg.Jitter,
		dupRate:      cfg.DuplicateRate,
		reorderRate:  cfg.ReorderRate,
		reorderDelay: defaultReorderDelay,
		lossToServer: cfg.LossRate,
		lossToClient: cfg.LossRate,
	}
	if cfg.ReorderDelay > 0 {
		p.reorderDelay = cfg.ReorderDelay
	}
	if cfg.LossRateToServer > 0 {
		p.lossToServer = cfg.LossRateToServer
	}
	if cfg.LossRateToClient > 0 {
		p.lossToClient = cfg.LossRateToClient
	}
	if cfg.DropFirstToServer > 0 {
		p.dropFirstToServer = cfg.DropFirstToServer
	}
	if cfg.DropFirstToClient > 0 {
		p.dropFirstToClient = cfg.DropFirstToClient
	}

	p.wg.Add(2)
	go p.run(front, back, true)  // client → server
	go p.run(back, front, false) // server → client
	return p, nil
}

func checkRate(name string, v float64) error {
	// NaN 与任何数比较都为假，若不显式拦截会绕过 [0,1] 校验并在 plan 中静默关闭损伤。
	if math.IsNaN(v) || v < 0 || v > 1 {
		return fmt.Errorf("testproxy: %s=%v 超出 [0,1]", name, v)
	}
	return nil
}

// Addr 返回客户端应连接的代理地址（127.0.0.1:port）。Close 之后仍可读取。
func (p *Proxy) Addr() string {
	return p.addr
}

// Close 关闭两个监听并等待所有 goroutine 退出；可重复调用，多次调用均返回 nil。
func (p *Proxy) Close() error {
	p.closeOnce.Do(func() {
		close(p.done)
		if p.front != nil {
			_ = p.front.Close()
		}
		if p.back != nil {
			_ = p.back.Close()
		}
	})
	p.wg.Wait()
	return nil
}

// Stats 返回当前统计快照。
func (p *Proxy) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stats
}

// ResetStats 清零统计。
func (p *Proxy) ResetStats() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stats = Stats{}
}

// SetDropFirstToServer 重新装填 c→s 方向的确定性丢弃计数（覆盖旧值，负值按 0）。
func (p *Proxy) SetDropFirstToServer(n int) {
	if n < 0 {
		n = 0
	}
	p.mu.Lock()
	p.dropFirstToServer = n
	p.mu.Unlock()
}

// SetDropFirstToClient 重新装填 s→c 方向的确定性丢弃计数（覆盖旧值，负值按 0）。
func (p *Proxy) SetDropFirstToClient(n int) {
	if n < 0 {
		n = 0
	}
	p.mu.Lock()
	p.dropFirstToClient = n
	p.mu.Unlock()
}

// SetLossRate 直接设置两个方向的丢包率（超出 [0,1] 的取值会被夹取）。
// 这是对方向的直接覆盖，不受 Config.LossRateToServer/LossRateToClient 语义影响。
func (p *Proxy) SetLossRate(toServer, toClient float64) {
	p.mu.Lock()
	p.lossToServer = clampRate(toServer)
	p.lossToClient = clampRate(toClient)
	p.mu.Unlock()
}

func clampRate(v float64) float64 {
	if math.IsNaN(v) || v < 0 {
		// NaN 无法参与比较：夹到 0（等价于关闭该方向损伤），避免静默透传给 plan。
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

// run 是单方向转发循环。from 读取数据报，to 写出；toServer 标识是否为
// client→server 方向（该方向需要记录客户端地址与固定目标）。
func (p *Proxy) run(from, to *net.UDPConn, toServer bool) {
	defer p.wg.Done()
	buf := make([]byte, readBufSize)
	for {
		n, src, err := from.ReadFromUDP(buf)
		if err != nil {
			// 包括 Close 导致的 "use of closed network connection"：直接退出。
			return
		}

		var dst *net.UDPAddr
		if toServer {
			p.mu.Lock()
			p.client = cloneAddr(src)
			p.mu.Unlock()
			dst = p.target
		} else {
			p.mu.Lock()
			dst = p.client
			p.mu.Unlock()
			if dst == nil {
				// 还没有任何客户端包进来，无从回程，计入丢弃。
				p.mu.Lock()
				p.stats.Received++
				p.stats.Dropped++
				p.mu.Unlock()
				continue
			}
		}

		copies, delay := p.plan(toServer)
		if copies == 0 {
			continue
		}
		// 复制快照：延迟转发会以 goroutine 异步写，不能引用被下一轮复用的 buf。
		payload := append([]byte(nil), buf[:n]...)
		for i := 0; i < copies; i++ {
			p.deliver(to, dst, payload, delay)
		}
	}
}

// plan 在锁内完成一次损伤判定并更新统计。
// 返回 copies=0 表示丢弃；copies=1 表示正常转发；copies=2 表示复制一份。
// delay 为该数据报生效的总延迟（基础延迟 + 抖动 + 可能的乱序延迟）。
func (p *Proxy) plan(toServer bool) (copies int, delay time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.stats.Received++

	var (
		dropFirst int
		loss      float64
		rnd       *rand.Rand
	)
	if toServer {
		dropFirst = p.dropFirstToServer
		loss = p.lossToServer
		rnd = p.rndToServer
	} else {
		dropFirst = p.dropFirstToClient
		loss = p.lossToClient
		rnd = p.rndToClient
	}

	if dropFirst > 0 {
		// DropFirst 必须严格按方向消费，先于随机判定。
		if toServer {
			p.dropFirstToServer--
		} else {
			p.dropFirstToClient--
		}
		p.stats.Dropped++
		return 0, 0
	}
	if loss > 0 && rnd.Float64() < loss {
		p.stats.Dropped++
		return 0, 0
	}

	delay = p.baseDelay
	if p.jitter > 0 {
		delay += time.Duration(rnd.Int63n(int64(p.jitter)) + 1)
	}
	if p.reorderRate > 0 && rnd.Float64() < p.reorderRate {
		// 该包走额外延迟路径，后续包可以超车；判定顺序固定以保证确定性。
		p.stats.Reordered++
		delay += p.reorderDelay
	}

	copies = 1
	if p.dupRate > 0 && rnd.Float64() < p.dupRate {
		copies = 2
		p.stats.Duplicated++
	}
	return copies, delay
}

// deliver 写出一个数据报；delay>0 时用可取消的 timer 异步发送。
// 异步 goroutine 计入 wg，Close 时通过 done 立即唤醒退出。
func (p *Proxy) deliver(to *net.UDPConn, dst *net.UDPAddr, payload []byte, delay time.Duration) {
	if delay <= 0 {
		p.write(to, dst, payload)
		return
	}
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-p.done:
			return
		case <-timer.C:
			p.write(to, dst, payload)
		}
	}()
}

// write 写出数据报；只有写成功才计入 Forwarded。
func (p *Proxy) write(to *net.UDPConn, dst *net.UDPAddr, payload []byte) {
	if _, err := to.WriteToUDP(payload, dst); err != nil {
		return
	}
	p.mu.Lock()
	p.stats.Forwarded++
	p.mu.Unlock()
}

// cloneAddr 复制一个 UDP 地址，避免持有调用方可能复用的地址对象。
func cloneAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	return &net.UDPAddr{IP: append(net.IP(nil), a.IP...), Port: a.Port, Zone: a.Zone}
}
