package udp

// OBS-01/02/03 的可观测性基础：RTT 近似分位、事件 Hook、脱敏配置摘要。

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// RTTStats 是往返时延的近似统计（OBS-01）。分位值由指数桶近似得到，适合排障而非精确 SLA。
type RTTStats struct {
	Count uint64
	P50   time.Duration
	P95   time.Duration
	P99   time.Duration
	Avg   time.Duration
	Max   time.Duration
}

// rttBuckets 是 RTT 直方图边界（毫秒级指数桶，最后一个是无穷）。
var rttBuckets = []time.Duration{
	1 * time.Millisecond,
	2 * time.Millisecond,
	5 * time.Millisecond,
	10 * time.Millisecond,
	20 * time.Millisecond,
	50 * time.Millisecond,
	100 * time.Millisecond,
	200 * time.Millisecond,
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	5 * time.Second,
}

const rttBucketCount = 13 // len(rttBuckets)+1（溢出桶）

type rttTracker struct {
	mu     sync.Mutex
	counts [rttBucketCount]uint64
	count  uint64
	sumNs  int64
	maxNs  int64
}

func bucketIndex(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	for i, bound := range rttBuckets {
		if d <= bound {
			return i
		}
	}
	return rttBucketCount - 1
}

// observe 记录一次 RTT（并发安全）。
func (r *rttTracker) observe(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := bucketIndex(d)
	r.counts[idx]++
	r.count++
	r.sumNs += int64(d)
	if int64(d) > r.maxNs {
		r.maxNs = int64(d)
	}
}

func (r *rttTracker) snapshot() RTTStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := RTTStats{Count: r.count}
	if r.count == 0 {
		return st
	}
	st.Avg = time.Duration(r.sumNs / int64(r.count))
	st.Max = time.Duration(r.maxNs)
	st.P50 = r.percentile(0.50)
	st.P95 = r.percentile(0.95)
	st.P99 = r.percentile(0.99)
	return st
}

// percentile 返回「累计占比达到 p 的最小桶上界」，是保守近似值。
func (r *rttTracker) percentile(p float64) time.Duration {
	target := uint64(float64(r.count) * p)
	if target < 1 {
		target = 1
	}
	var cum uint64
	for i := 0; i < rttBucketCount; i++ {
		cum += r.counts[i]
		if cum >= target {
			if i < len(rttBuckets) {
				return rttBuckets[i]
			}
			return time.Duration(r.maxNs)
		}
	}
	return time.Duration(r.maxNs)
}

// EventType 是实例事件类型（OBS-02）。
type EventType uint8

const (
	EventConnect         EventType = iota // 会话建立成功
	EventDisconnect                       // 会话断开（超时/主动/错误）
	EventAuthFailure                      // 认证/准入失败
	EventDrop                             // 数据报被丢弃（队列满、限速、未知指令等）
	EventBacklogOverflow                  // 客户端积压/落盘失败
	EventHandlerError                     // 业务处理器 panic 或返回 error
)

func (t EventType) String() string {
	switch t {
	case EventConnect:
		return "connect"
	case EventDisconnect:
		return "disconnect"
	case EventAuthFailure:
		return "auth_failure"
	case EventDrop:
		return "drop"
	case EventBacklogOverflow:
		return "backlog_overflow"
	case EventHandlerError:
		return "handler_error"
	default:
		return "unknown"
	}
}

// Event 是事件 Hook 的载荷（OBS-02）：Name/Addr 标识节点，Reason 说明原因。
type Event struct {
	Type   EventType
	Name   string
	Addr   string
	Reason string
	At     time.Time
}

func (e Event) String() string {
	return fmt.Sprintf("%s name=%q addr=%q reason=%q", e.Type, e.Name, e.Addr, e.Reason)
}

// eventEmitter 是单观察者的事件分发器：Hook 同步执行且会被 recover（不可阻塞）。
type eventEmitter struct {
	mu sync.RWMutex
	fn func(Event)
}

func (e *eventEmitter) set(fn func(Event)) {
	e.mu.Lock()
	e.fn = fn
	e.mu.Unlock()
}

func (e *eventEmitter) clear() {
	e.set(nil)
}

func (e *eventEmitter) emit(ev Event) {
	e.mu.RLock()
	fn := e.fn
	e.mu.RUnlock()
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	ev.At = time.Now()
	fn(ev)
}

// redactedConfigSummary 生成启动日志用的配置摘要（OBS-03）：不包含 connectCode/secret。
func redactedConfigSummary(cfg options, isServer bool) string {
	var b strings.Builder
	if isServer {
		b.WriteString("role=server ")
	} else {
		b.WriteString("role=client ")
	}
	fmt.Fprintf(&b, "name=%q workers=%d queue=%d queueFull=%s ", cfg.name, cfg.workers, cfg.queueDepth, cfg.queueFullPolicy)
	fmt.Fprintf(&b, "maxDatagram=%d maxMessage=%d chunk=%d compression=%v ", cfg.maxDatagram, cfg.maxMessage, cfg.chunkSize, cfg.compression)
	fmt.Fprintf(&b, "heartbeat=%v getTimeout=%v reassemblyTimeout=%v maxAssemblies=%d ", cfg.heartbeat, cfg.getTimeout, cfg.reassemblyTimeout, cfg.maxAssemblies)
	if isServer {
		fmt.Fprintf(&b, "onlineTimeout=%v scanInterval=%v rateLimit=%.1f/s rateBurst=%d acl=%v nameACL=%v ",
			cfg.onlineTimeout, cfg.scanInterval, cfg.rateLimitPerSecond, cfg.rateLimitBurst,
			len(cfg.ipAllowList) > 0 || len(cfg.ipDenyList) > 0,
			len(cfg.nameAllowList) > 0 || len(cfg.nameDenyList) > 0)
	} else {
		fmt.Fprintf(&b, "drainInterval=%v backlogDir=%v backlogMemMax=%d backlogBatch=%d backlogFsync=%v reconnect=%v-%v ",
			cfg.drainInterval, cfg.backlogDir != "", cfg.backlogMemMax, cfg.backlogBatch, cfg.backlogFsync,
			cfg.reconnectMin, cfg.reconnectMax)
	}
	fmt.Fprintf(&b, "logLevel=%s packetTrace=%v", cfg.logLevel, cfg.packetTrace)
	return b.String()
}

func (o options) logLevelName() string { return o.logLevel.String() }

// tracePacketRx 输出接收数据报的脱敏轨迹（OBS-03，仅 debug + packetTrace）。
func tracePacketRx(logger Logger, side string, pkt wirePacket, size int) {
	if logger == nil {
		return
	}
	logWithFields(logger, LogLevelDebug, "packet rx", map[string]string{
		"side":      side,
		"cmd":       pkt.Command.String(),
		"name":      pkt.Name,
		"msg_id":    fmt.Sprintf("%d", pkt.MsgID),
		"frag":      fmt.Sprintf("%d/%d", pkt.FragIndex, pkt.FragTotal),
		"counter":   fmt.Sprintf("%d", pkt.Counter),
		"bytes":     fmt.Sprintf("%d", size),
		"bootstrap": fmt.Sprintf("%v", pkt.Bootstrap),
	})
}

// tracePacketTx 输出发送分片的脱敏轨迹（OBS-03）。
func tracePacketTx(logger Logger, side string, meta wireMeta, size int) {
	if logger == nil {
		return
	}
	logWithFields(logger, LogLevelDebug, "packet tx", map[string]string{
		"side":    side,
		"cmd":     meta.Command.String(),
		"name":    meta.Name,
		"msg_id":  fmt.Sprintf("%d", meta.MsgID),
		"frag":    fmt.Sprintf("%d/%d", meta.FragIndex, meta.FragTotal),
		"counter": fmt.Sprintf("%d", meta.Counter),
		"bytes":   fmt.Sprintf("%d", size),
	})
}
