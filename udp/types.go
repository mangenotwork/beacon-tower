package udp

import (
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// ClientInfo 是 Put 回调里可拿到的对端信息。
type ClientInfo struct {
	Name        string
	Addr        *net.UDPAddr
	Interactive int64
	PacketSize  int
}

// ClientConnInfo 是在线表条目（对外只读快照）。
type ClientConnInfo struct {
	Name        string
	Online      bool
	IP          string
	Addr        string
	LastTime    int64
	DiscardTime int64
}

// NoticeRetry 描述一次 Notice 的重试策略；nil 表示使用实例默认配置。
type NoticeRetry struct {
	MaxRetry      int
	RetryInterval time.Duration
}

// NoticeResult 描述一次 Notice / NoticeAll 的逐目标结果（PLAN.md C8：
// 广播不再是「全成功或一句超时」，而是能定位哪些节点没收到）。
type NoticeResult struct {
	Total  int
	Acked  []string
	Failed []string
}

// Stats 是实例运行统计快照（OBS-01：只读，用于排障、监控与 Prometheus 导出）。
type Stats struct {
	PacketsReceived uint64
	PacketsSent     uint64
	PacketsDropped  uint64
	BytesReceived   uint64
	BytesSent       uint64
	PacketErrors    uint64
	AuthFailures    uint64
	Replays         uint64
	RateLimited     uint64 // 被服务端每 IP 限速丢弃的数据报数（SEC-07）
	UnknownCommands uint64 // 未知指令丢弃数
	Retransmissions uint64 // 在线重传次数（未 ACK 消息的整条重发）
	GetRequests     uint64 // 发起与接收的 Get 请求总数
	GetSuccesses    uint64 // Get 成功应答数
	GetTimeouts     uint64 // Get 超时数
	NoticeSent      uint64 // Notice 实际写出的目标次数（含重试）
	NoticeAcked     uint64 // Notice 收到 ACK 的目标次数
	NoticeFailed    uint64 // Notice 最终失败的目标数
	BacklogLength   int    // 客户端当前内存积压条数（服务端为 0）
	OnlineClients   int    // 服务端在线客户端数（客户端为 0/1）
	RTT             RTTStats
}

// counters 是实例级原子计数器。
type counters struct {
	received    uint64
	sent        uint64
	dropped     uint64
	bytesRecv   uint64
	bytesSent   uint64
	errors      uint64
	authFail    uint64
	replays     uint64
	rateLimited uint64
	unknown     uint64
	retrans     uint64
	getRequests uint64
	getSuccess  uint64
	getTimeout  uint64
	noticeSent  uint64
	noticeAck   uint64
	noticeFail  uint64
}

func (c *counters) addReceived()           { atomic.AddUint64(&c.received, 1) }
func (c *counters) addSent()               { atomic.AddUint64(&c.sent, 1) }
func (c *counters) addDropped()            { atomic.AddUint64(&c.dropped, 1) }
func (c *counters) addBytesReceived(n int) { atomic.AddUint64(&c.bytesRecv, uint64(n)) }
func (c *counters) addBytesSent(n int)     { atomic.AddUint64(&c.bytesSent, uint64(n)) }
func (c *counters) addError()              { atomic.AddUint64(&c.errors, 1) }
func (c *counters) addAuthFail()           { atomic.AddUint64(&c.authFail, 1) }
func (c *counters) addReplay()             { atomic.AddUint64(&c.replays, 1) }
func (c *counters) addRateLimited()        { atomic.AddUint64(&c.rateLimited, 1) }
func (c *counters) addUnknownCommand()     { atomic.AddUint64(&c.unknown, 1) }
func (c *counters) addRetransmission()     { atomic.AddUint64(&c.retrans, 1) }
func (c *counters) addGetRequest()         { atomic.AddUint64(&c.getRequests, 1) }
func (c *counters) addGetSuccess()         { atomic.AddUint64(&c.getSuccess, 1) }
func (c *counters) addGetTimeout()         { atomic.AddUint64(&c.getTimeout, 1) }
func (c *counters) addNoticeSent()         { atomic.AddUint64(&c.noticeSent, 1) }
func (c *counters) addNoticeAcked()        { atomic.AddUint64(&c.noticeAck, 1) }
func (c *counters) addNoticeFailed(n int)  { atomic.AddUint64(&c.noticeFail, uint64(n)) }

func (c *counters) snapshot() Stats {
	return Stats{
		PacketsReceived: atomic.LoadUint64(&c.received),
		PacketsSent:     atomic.LoadUint64(&c.sent),
		PacketsDropped:  atomic.LoadUint64(&c.dropped),
		BytesReceived:   atomic.LoadUint64(&c.bytesRecv),
		BytesSent:       atomic.LoadUint64(&c.bytesSent),
		PacketErrors:    atomic.LoadUint64(&c.errors),
		AuthFailures:    atomic.LoadUint64(&c.authFail),
		Replays:         atomic.LoadUint64(&c.replays),
		RateLimited:     atomic.LoadUint64(&c.rateLimited),
		UnknownCommands: atomic.LoadUint64(&c.unknown),
		Retransmissions: atomic.LoadUint64(&c.retrans),
		GetRequests:     atomic.LoadUint64(&c.getRequests),
		GetSuccesses:    atomic.LoadUint64(&c.getSuccess),
		GetTimeouts:     atomic.LoadUint64(&c.getTimeout),
		NoticeSent:      atomic.LoadUint64(&c.noticeSent),
		NoticeAcked:     atomic.LoadUint64(&c.noticeAck),
		NoticeFailed:    atomic.LoadUint64(&c.noticeFail),
	}
}

// 处理器类型（注册重复时返回 ErrHandlerExists，不再 panic：PLAN.md C12）。
//
// Put handler 返回 error 时，服务端会把应答状态码设为 StatusHandlerError（DX-03）；
// 客户端可通过 PutResultHandleFunc 观察被拒绝的消息。
type ServersPutFunc func(s *Servers, c *ClientInfo, body []byte) error
type ServersGetFunc func(s *Servers, param []byte) (int, []byte)
type ClientGetFunc func(c *Client, param []byte) (int, []byte)
type ClientNoticeFunc func(c *Client, data []byte)

// RemoteError 是对端返回的非成功状态（DX-03），支持 errors.As 取业务码：
//
//	var re *udp.RemoteError
//	if errors.As(err, &re) { ... re.Status, re.HandlerCode ... }
type RemoteError struct {
	Status      StatusCode
	HandlerCode int // Get 处理器的业务码（0 表示未设置）
}

func (e *RemoteError) Error() string {
	return fmt.Sprintf("beacon-tower: remote status=%s handlerCode=%d", e.Status, e.HandlerCode)
}

// Unwrap 让 errors.Is(err, ErrRemoteError) 仍然成立（兼容旧调用方）。
func (e *RemoteError) Unwrap() error { return ErrRemoteError }

// PutResult 描述一次 Put 的最终结果（DX-03）：客户端在收到服务端 ACK 后回调。
type PutResult struct {
	Label  string
	MsgID  int64
	Status StatusCode
	Err    error // StatusHandlerError/StatusBadRequest 时给出 *RemoteError
}

// ClientPutResultFunc 是 Put 结果回调；在收包 worker 中调用，不能阻塞。
type ClientPutResultFunc func(c *Client, result PutResult)

// QueueFullPolicy 是收包任务队列满时的背压策略（PERF-01）。
type QueueFullPolicy int

const (
	// QueueFullDrop 丢弃新数据报并计数（默认；UDP 语义下最稳，不会阻塞读循环）。
	QueueFullDrop QueueFullPolicy = iota
	// QueueFullBlock 阻塞读循环等待队列空位（强背压；可能增加读延迟，但不会丢包）。
	QueueFullBlock
)

func (p QueueFullPolicy) String() string {
	switch p {
	case QueueFullDrop:
		return "drop"
	case QueueFullBlock:
		return "block"
	default:
		return "unknown"
	}
}

// dedupSet 是固定容量的 msgID 去重集合（并发安全）。
// 服务端按客户端名称维护，因此断线重连后仍能识别重复投递（PLAN.md C10）。
type dedupSet struct {
	mu    sync.Mutex
	seen  map[int64]struct{}
	order []int64
	max   int
}

func newDedupSet(max int) *dedupSet {
	if max <= 0 {
		max = dedupWindowSize
	}
	return &dedupSet{seen: make(map[int64]struct{}), max: max}
}

// mark 返回 true 表示该 ID 已出现过。
func (d *dedupSet) mark(id int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.seen[id]; ok {
		return true
	}
	d.seen[id] = struct{}{}
	d.order = append(d.order, id)
	if len(d.order) > d.max {
		oldest := d.order[0]
		d.order = d.order[1:]
		delete(d.seen, oldest)
	}
	return false
}

// has 只查询是否出现过，不写入集合（用于分片重复预判）。
func (d *dedupSet) has(id int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.seen[id]
	return ok
}

const dedupWindowSize = 4096
