package udp

import (
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const clientStateNew int32 = 0
const clientStateConnecting int32 = 1
const clientStateConnected int32 = 2
const clientStateClosed int32 = 3

const maxMissedHeartbeats = 3

// Client 是 UDP 客户端实例。
//
// 与 v0.0.3 的关键区别（PLAN.md C2/C4/C6/C9/C10）：
//   - 状态机显式建模（未连接/连接中/已连接/已关闭），心跳回包丢失会触发重连而不是停摆 5s；
//   - 不再接管信号、不再 os.Exit；Start/Stop 可嵌入宿主程序；
//   - 积压是实例级、可配置目录/批量/限速，只在「已连接」时按批次补发，不会整队灌出；
//   - 服务端按 msgID 去重，ACK 丢失后的重传不会重复执行业务。
type Client struct {
	host string

	cfg options
	log Logger
	ids *idGenerator
	ctr counters

	mu            sync.RWMutex
	state         int32
	conn          *net.UDPConn
	remote        *net.UDPAddr
	session       *clientSession
	missed        int
	nextAttempt   time.Time
	backoff       time.Duration
	lastHeartbeat time.Time
	lastSent      map[int64]time.Time
	pendingLoad   bool // 重连后需要把磁盘上未确认的积压重新载入内存补发

	lastReply int64 // UnixNano，原子

	getHandles    map[string]ClientGetFunc
	noticeHandles map[string]ClientNoticeFunc
	handleMu      sync.RWMutex

	backlog *backlog

	getsMu sync.Mutex
	gets   map[int64]*clientGetPending

	seenMu    sync.Mutex
	seen      map[int64]struct{}
	seenOrder []int64

	lifeMu   sync.Mutex
	started  bool
	stopOnce sync.Once
	stopErr  error
	stopCh   chan struct{}
	wg       sync.WaitGroup

	jobCh   chan *clientJob
	bufPool sync.Pool
}

type clientJob struct {
	buf  []byte
	n    int
	addr *net.UDPAddr
}

type clientSession struct {
	*baseSession
}

type clientGetPending struct {
	ch chan serverGetResult
}

// NewClient 构造客户端；不建立网络连接，Start 时才 Dial 并发起握手（PLAN.md C4）。
func NewClient(host string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(host) == "" {
		return nil, fmt.Errorf("%w: host 不能为空", ErrInvalidArgument)
	}
	remote, err := net.ResolveUDPAddr("udp", host)
	if err != nil {
		return nil, fmt.Errorf("%w: host=%q 非法: %v", ErrInvalidArgument, host, err)
	}
	cfg := defaultOptions()
	if err := applyOptions(opts, &cfg, false); err != nil {
		return nil, err
	}
	ids, err := newIDGenerator(cfg.idNode)
	if err != nil {
		return nil, err
	}
	logger := cfg.logger
	if logger == nil {
		logger = defaultLogger()
	}

	bl, err := newBacklog(backlogConfig{
		Dir:          cfg.backlogDir,
		FileName:     backlogFileName(cfg.name),
		MemMax:       cfg.backlogMemMax,
		BatchSize:    cfg.backlogBatch,
		FileMaxBytes: cfg.backlogFileMax,
	}, logger)
	if err != nil {
		return nil, err
	}

	c := &Client{
		host:          host,
		cfg:           cfg,
		log:           logger,
		ids:           ids,
		remote:        remote,
		backoff:       cfg.reconnectMin,
		lastSent:      make(map[int64]time.Time),
		getHandles:    make(map[string]ClientGetFunc),
		noticeHandles: make(map[string]ClientNoticeFunc),
		backlog:       bl,
		gets:          make(map[int64]*clientGetPending),
		seen:          make(map[int64]struct{}),
		stopCh:        make(chan struct{}),
	}
	c.jobCh = make(chan *clientJob, cfg.queueDepth)
	c.bufPool.New = func() interface{} { return make([]byte, cfg.maxDatagram) }

	if cfg.connectCode == defaultConnectCode && cfg.secret == defaultSecret {
		logger.Warnf("使用默认连接码/密钥（不安全），生产环境请通过 WithConnectCode / WithSecret 配置；日志不会打印凭据")
	}
	logger.Infof("客户端已创建（name=%q, host=%s, workers=%d, heartbeat=%v）",
		cfg.name, host, cfg.workers, cfg.heartbeat)
	return c, nil
}

func backlogFileName(name string) string {
	if name == "" {
		return "client.udb"
	}
	return name + ".udb"
}

// resetStarted 在 Start 失败时回滚启动标记，允许调用方修复配置后重试。
func (c *Client) resetStarted() {
	c.lifeMu.Lock()
	c.started = false
	c.lifeMu.Unlock()
}

// GetName 返回客户端名称。
func (c *Client) GetName() string { return c.cfg.name }

// Connected 返回当前是否已建立会话。
func (c *Client) Connected() bool { return atomic.LoadInt32(&c.state) == clientStateConnected }

// LocalAddr 返回本地 socket 地址（Start 前为 nil）。
func (c *Client) LocalAddr() net.Addr {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.conn == nil {
		return nil
	}
	return c.conn.LocalAddr()
}

// Stats 返回实例统计快照。
func (c *Client) Stats() Stats { return c.ctr.snapshot() }

// Start 建立 socket、加载积压、启动收发与心跳/重连循环。可重复调用。
func (c *Client) Start() error {
	c.lifeMu.Lock()
	if c.started {
		c.lifeMu.Unlock()
		select {
		case <-c.stopCh:
			return ErrClosed
		default:
			return nil
		}
	}
	c.started = true
	c.lifeMu.Unlock()

	conn, err := net.DialUDP("udp", nil, c.remote)
	if err != nil {
		c.resetStarted()
		return fmt.Errorf("beacon-tower: DialUDP %s 失败: %w", c.host, err)
	}

	if n, err := c.backlog.load(); err != nil {
		_ = conn.Close()
		c.resetStarted()
		return fmt.Errorf("beacon-tower: 加载积压失败: %w", err)
	} else if n > 0 {
		c.log.Infof("从磁盘恢复积压 %d 条（将在连接建立后按批次补发）", n)
	}

	c.mu.Lock()
	c.conn = conn
	atomic.StoreInt32(&c.state, clientStateConnecting)
	c.nextAttempt = time.Now()
	c.lastHeartbeat = time.Now()
	c.backoff = c.cfg.reconnectMin
	c.mu.Unlock()

	c.wg.Add(1)
	go c.readLoop()
	for i := 0; i < c.cfg.workers; i++ {
		c.wg.Add(1)
		go c.workerLoop()
	}
	c.wg.Add(1)
	go c.livenessLoop()
	c.wg.Add(1)
	go c.drainLoop()

	// 立即发起首次握手，不等待第一个心跳周期。
	c.sendConnect()
	return nil
}

// Run 是「Start + Wait」的便捷方法，阻塞直到 Stop；不接管信号、不 os.Exit。
func (c *Client) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	c.Wait()
	return nil
}

// Wait 阻塞直到收发/心跳循环全部退出。
func (c *Client) Wait() { c.wg.Wait() }

// Stop 优雅停止：停止收发、把未确认积压落盘、关闭 socket。幂等。
func (c *Client) Stop() error {
	c.stopOnce.Do(func() {
		atomic.StoreInt32(&c.state, clientStateClosed)
		close(c.stopCh)
		c.mu.Lock()
		if c.conn != nil {
			_ = c.conn.Close()
		}
		c.mu.Unlock()
		c.wg.Wait()
		if err := c.backlog.close(); err != nil {
			c.log.Errorf("关闭积压队列失败: %v", err)
			c.stopErr = err
		}
	})
	return c.stopErr
}

func (c *Client) readLoop() {
	defer c.wg.Done()
	defer close(c.jobCh)

	buf := c.bufPool.Get().([]byte)
	for {
		n, addr, err := c.conn.ReadFromUDP(buf)
		if err != nil {
			c.bufPool.Put(buf)
			select {
			case <-c.stopCh:
			default:
				if !errors.Is(err, net.ErrClosed) {
					c.ctr.addError()
					c.log.Debugf("客户端读取失败: %v", err)
					c.markDisconnected("读取错误")
				}
			}
			return
		}
		c.ctr.addReceived()
		job := &clientJob{buf: buf, n: n, addr: cloneUDPAddr(addr)}
		select {
		case c.jobCh <- job:
			buf = c.bufPool.Get().([]byte)
		default:
			c.ctr.addDropped()
			c.bufPool.Put(buf)
			buf = c.bufPool.Get().([]byte)
		}
	}
}

func (c *Client) workerLoop() {
	defer c.wg.Done()
	for job := range c.jobCh {
		c.handleJob(job)
		c.bufPool.Put(job.buf)
	}
}

func (c *Client) handleJob(job *clientJob) {
	if job.n < wireHeaderSize {
		c.ctr.addError()
		return
	}
	data := job.buf[:job.n]
	cmd := commandCode(data[0])
	bootstrap := data[12]&wireFlagBootstrap != 0

	if bootstrap {
		if cmd != commandReply {
			c.ctr.addError()
			return
		}
		key := bootstrapKeyFromSecret(c.cfg.secret)
		pkt, err := openPacket(key, true, data, job.n)
		if err != nil {
			c.ctr.addAuthFail()
			return
		}
		c.handleConnectReply(pkt.Data)
		return
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		c.ctr.addAuthFail()
		return
	}
	pkt, err := openPacket(sess.key, false, data, job.n)
	if err != nil {
		c.ctr.addAuthFail()
		return
	}
	if pkt.Command != cmd {
		c.ctr.addError()
		return
	}
	if !sess.recv.accept(pkt.Counter) {
		c.ctr.addReplay()
		return
	}

	switch pkt.Command {
	case commandReply:
		c.handleReply(pkt.Data)
	case commandGet:
		c.handleGetRequest(sess, pkt.Data)
	case commandNotice:
		c.handleNotice(sess, pkt.Data)
	default:
		c.ctr.addError()
	}
}

func (c *Client) handleConnectReply(data []byte) {
	// 已连接后忽略重复/重放的连接应答，避免攻击者用旧应答把会话密钥回退。
	if atomic.LoadInt32(&c.state) == clientStateConnected {
		return
	}
	var rep connectReplyPayload
	if err := decodePayload(data, c.cfg.compression, &rep); err != nil {
		c.ctr.addError()
		return
	}
	key, err := sessionKeyFromSecret(c.cfg.secret, rep.SessionSalt)
	if err != nil {
		c.ctr.addError()
		c.log.Errorf("派生会话密钥失败: %v", err)
		return
	}

	c.mu.Lock()
	already := atomic.LoadInt32(&c.state) == clientStateConnected
	c.session = &clientSession{baseSession: newBaseSession(key)}
	c.missed = 0
	c.backoff = c.cfg.reconnectMin
	c.pendingLoad = true
	atomic.StoreInt32(&c.state, clientStateConnected)
	atomic.StoreInt64(&c.lastReply, time.Now().UnixNano())
	c.mu.Unlock()

	if !already {
		c.log.Infof("与服务端握手成功（%s）", c.host)
	}
}

func (c *Client) handleReply(data []byte) {
	var rep replyPayload
	if err := decodePayload(data, c.cfg.compression, &rep); err != nil {
		c.ctr.addError()
		return
	}
	switch commandCode(rep.Type) {
	case commandHeartbeat:
		c.mu.Lock()
		c.missed = 0
		c.mu.Unlock()
		atomic.StoreInt64(&c.lastReply, time.Now().UnixNano())
	case commandPut:
		c.onPutAck(rep.ID, rep.StateCode)
	case commandGet:
		c.getsMu.Lock()
		pending, ok := c.gets[rep.ID]
		c.getsMu.Unlock()
		if !ok {
			return
		}
		select {
		case pending.ch <- serverGetResult{data: rep.Data, handlerCode: rep.HandlerCode, stateCode: rep.StateCode}:
		default:
			c.ctr.addDropped()
		}
	default:
		c.ctr.addError()
	}
}

func (c *Client) onPutAck(id int64, state uint8) {
	c.mu.Lock()
	delete(c.lastSent, id)
	c.mu.Unlock()

	switch state {
	case stateCodeOK:
		c.backlog.del(id)
	case stateCodeBadReq:
		// 服务端明确拒绝（如 label 未注册）：放弃该消息，避免积压无限重试。
		c.backlog.del(id)
		c.ctr.addError()
		c.log.Errorf("服务端拒绝 Put（id=%d, state=%d），已放弃该消息", id, state)
	default:
		c.markDisconnected("PUT 应答认证失败")
	}
}

func (c *Client) handleGetRequest(sess *clientSession, data []byte) {
	var req getPayload
	if err := decodePayload(data, c.cfg.compression, &req); err != nil {
		c.ctr.addError()
		return
	}
	if req.Label == "" || req.ID == 0 {
		c.replyWith(sess, replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeBadReq})
		return
	}
	c.handleMu.RLock()
	fn, ok := c.getHandles[req.Label]
	c.handleMu.RUnlock()
	if !ok {
		c.log.Warnf("收到未注册的 get label=%q", req.Label)
		c.replyWith(sess, replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeBadReq})
		return
	}

	resp := replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeOK}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				c.ctr.addError()
				c.log.Errorf("get handler panic: %v", r)
			}
		}()
		resp.HandlerCode, resp.Data = fn(c, req.Param)
	}()
	if panicked {
		resp = replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeBadReq}
	}
	c.replyWith(sess, resp)
}

func (c *Client) handleNotice(sess *clientSession, data []byte) {
	var req noticePayload
	if err := decodePayload(data, c.cfg.compression, &req); err != nil {
		c.ctr.addError()
		return
	}
	if req.ID == 0 || req.Label == "" {
		c.ctr.addError()
		return
	}
	// 先 ACK（丢 ACK 时服务端会重发；重发不再重复执行业务）。
	c.replyWith(sess, replyPayload{Type: uint8(commandNotice), ID: req.ID, StateCode: stateCodeOK})

	if c.markNoticeSeen(req.ID) {
		return
	}
	c.handleMu.RLock()
	fn, ok := c.noticeHandles[req.Label]
	c.handleMu.RUnlock()
	if !ok {
		c.log.Warnf("收到未注册的 notice label=%q", req.Label)
		return
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				c.ctr.addError()
				c.log.Errorf("notice handler panic: %v", r)
			}
		}()
		fn(c, req.Data)
	}()
}

func (c *Client) replyWith(sess *clientSession, rep replyPayload) {
	payload, err := encodePayload(rep, c.cfg.compression)
	if err != nil {
		c.ctr.addError()
		return
	}
	wire, err := sess.seal(commandReply, c.cfg.name, payload, c.cfg.maxDatagram)
	if err != nil {
		c.ctr.addError()
		return
	}
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return
	}
	if _, err := conn.Write(wire); err != nil {
		c.ctr.addError()
		c.markDisconnected("应答发送失败")
		return
	}
	c.ctr.addSent()
}

func (c *Client) markNoticeSeen(id int64) bool {
	c.seenMu.Lock()
	defer c.seenMu.Unlock()
	if _, ok := c.seen[id]; ok {
		return true
	}
	c.seen[id] = struct{}{}
	c.seenOrder = append(c.seenOrder, id)
	if len(c.seenOrder) > dedupWindowSize {
		oldest := c.seenOrder[0]
		c.seenOrder = c.seenOrder[1:]
		delete(c.seen, oldest)
	}
	return false
}

// ---- 状态机 / 心跳 / 重连 ----

func (c *Client) livenessLoop() {
	defer c.wg.Done()
	// tick 取「心跳周期」与「重连最小退避」中较小者：既保证心跳按时发送，
	// 也让断线后的重连尝试不受 5s 心跳周期拖累。
	tick := c.cfg.heartbeat
	if c.cfg.reconnectMin < tick {
		tick = c.cfg.reconnectMin
	}
	if tick < 20*time.Millisecond {
		tick = 20 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			c.livenessTick(now)
		}
	}
}

func (c *Client) livenessTick(now time.Time) {
	switch atomic.LoadInt32(&c.state) {
	case clientStateConnecting:
		c.mu.RLock()
		due := !now.Before(c.nextAttempt)
		c.mu.RUnlock()
		if due {
			c.sendConnect()
		}
	case clientStateConnected:
		c.mu.RLock()
		missed := c.missed
		lastHeartbeat := c.lastHeartbeat
		c.mu.RUnlock()
		if missed >= maxMissedHeartbeats {
			c.markDisconnected("心跳回包超时")
			return
		}
		if now.Sub(lastHeartbeat) < c.cfg.heartbeat {
			return
		}
		c.mu.Lock()
		c.missed++
		c.lastHeartbeat = now
		c.mu.Unlock()
		c.sendHeartbeat()
	}
}

func (c *Client) sendConnect() {
	payload := []byte(c.cfg.connectCode)
	wire, err := sealPacket(bootstrapKeyFromSecret(c.cfg.secret), true, commandConnect, c.cfg.name, 0, payload, c.cfg.maxDatagram)
	if err != nil {
		c.ctr.addError()
		c.log.Errorf("封连接包失败: %v", err)
		return
	}

	c.mu.Lock()
	conn := c.conn
	backoff := c.backoff
	next := c.backoff * 2
	if next > c.cfg.reconnectMax {
		next = c.cfg.reconnectMax
	}
	c.backoff = next
	c.nextAttempt = time.Now().Add(backoff)
	c.mu.Unlock()

	if conn == nil {
		return
	}
	if _, err := conn.Write(wire); err != nil {
		c.ctr.addError()
		c.log.Debugf("发送连接包失败: %v", err)
		return
	}
	c.ctr.addSent()
}

func (c *Client) sendHeartbeat() {
	c.mu.RLock()
	sess := c.session
	conn := c.conn
	c.mu.RUnlock()
	if sess == nil || conn == nil {
		c.markDisconnected("心跳时无会话")
		return
	}
	wire, err := sess.seal(commandHeartbeat, c.cfg.name, nil, c.cfg.maxDatagram)
	if err != nil {
		c.ctr.addError()
		return
	}
	if _, err := conn.Write(wire); err != nil {
		c.ctr.addError()
		c.markDisconnected("心跳发送失败")
		return
	}
	c.ctr.addSent()
}

func (c *Client) markDisconnected(reason string) {
	c.mu.Lock()
	if atomic.LoadInt32(&c.state) == clientStateClosed {
		c.mu.Unlock()
		return
	}
	wasConnected := atomic.LoadInt32(&c.state) == clientStateConnected
	c.session = nil
	c.missed = 0
	atomic.StoreInt32(&c.state, clientStateConnecting)
	c.nextAttempt = time.Now()
	c.mu.Unlock()
	if wasConnected {
		c.log.Warnf("连接断开（%s），开始重连", reason)
	}
}

// ---- 积压补发 ----

func (c *Client) drainLoop() {
	defer c.wg.Done()
	interval := c.cfg.heartbeat / 2
	if interval < 50*time.Millisecond {
		interval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case now := <-ticker.C:
			c.drainOnce(now)
		}
	}
}

func (c *Client) drainOnce(now time.Time) {
	if !c.Connected() {
		return
	}
	// 连接（或重连）建立后重新载入磁盘上未确认的积压，覆盖「运行期 flush 到磁盘、
	// 之后断线」的数据；load 会跳过已确认 ID，不会重放旧消息。
	c.mu.Lock()
	needLoad := c.pendingLoad
	if needLoad {
		c.pendingLoad = false
	}
	c.mu.Unlock()
	if needLoad {
		if n, err := c.backlog.load(); err != nil {
			c.ctr.addError()
			c.log.Errorf("重连后加载磁盘积压失败: %v", err)
		} else if n > 0 {
			c.log.Infof("重连后从磁盘恢复积压 %d 条", n)
		}
	}
	resendAfter := c.cfg.heartbeat / 2
	if resendAfter < 50*time.Millisecond {
		resendAfter = 50 * time.Millisecond
	}
	for _, item := range c.backlog.pending(c.cfg.backlogBatch) {
		c.mu.RLock()
		last, sent := c.lastSent[item.ID]
		c.mu.RUnlock()
		if sent && now.Sub(last) < resendAfter {
			continue
		}
		if !c.sendPut(item) {
			return
		}
	}
}

// sendPut 发送一条积压项；返回 false 表示连接已不可用、应停止本轮补发。
func (c *Client) sendPut(item backlogItem) bool {
	c.mu.RLock()
	sess := c.session
	conn := c.conn
	c.mu.RUnlock()
	if sess == nil || conn == nil {
		return false
	}
	wire, err := sess.seal(commandPut, c.cfg.name, item.Body, c.cfg.maxDatagram)
	if err != nil {
		c.ctr.addError()
		if errors.Is(err, ErrPacketTooLarge) {
			// 超长消息不可能发出：丢弃并记录，避免毒化整个积压队列。
			c.backlog.del(item.ID)
			c.mu.Lock()
			delete(c.lastSent, item.ID)
			c.mu.Unlock()
			c.log.Errorf("积压项 %d（label=%q）超过 maxDatagram，已丢弃", item.ID, item.Label)
		}
		return true
	}
	if _, err := conn.Write(wire); err != nil {
		c.ctr.addError()
		c.markDisconnected("补发写入失败")
		return false
	}
	c.ctr.addSent()
	c.mu.Lock()
	c.lastSent[item.ID] = time.Now()
	c.mu.Unlock()
	return true
}

// ---- 业务 API ----

// Put 上报数据：先入实例积压，再在已连接时立即发送；确认由服务端 ACK 驱动。
// 超过 maxDatagram 的消息直接返回 ErrPacketTooLarge（PLAN.md C12：不静默发送）。
func (c *Client) Put(label string, data []byte) error {
	if label == "" {
		return fmt.Errorf("%w: put label 不能为空", ErrInvalidArgument)
	}
	if atomic.LoadInt32(&c.state) == clientStateClosed {
		return ErrClosed
	}
	id := c.ids.nextID()
	payload, err := encodePayload(putPayload{Label: label, ID: id, Body: data}, c.cfg.compression)
	if err != nil {
		return err
	}
	if len(payload)+wireHeaderSize+wireTagSize > c.cfg.maxDatagram {
		return fmt.Errorf("%w: 负载 %d 字节超过上限 %d", ErrPacketTooLarge, len(payload), c.cfg.maxDatagram-wireHeaderSize-wireTagSize)
	}
	if err := c.backlog.add(backlogItem{ID: id, Label: label, Body: payload}); err != nil {
		return err
	}
	if c.Connected() {
		c.sendPut(backlogItem{ID: id, Label: label, Body: payload})
	}
	return nil
}

// Get 向服务端发起请求-响应；未连接时快速失败（不再阻塞直到超时）。
func (c *Client) Get(label string, param []byte) ([]byte, error) {
	return c.GetTimeout(label, param, c.cfg.getTimeout)
}

// GetTimeout 指定超时地向服务端发起请求。
func (c *Client) GetTimeout(label string, param []byte, timeout time.Duration) ([]byte, error) {
	if label == "" {
		return nil, fmt.Errorf("%w: get label 不能为空", ErrInvalidArgument)
	}
	if !c.Connected() {
		return nil, fmt.Errorf("%w: 尚未与服务端建立会话", ErrNotConnected)
	}
	if timeout <= 0 {
		timeout = c.cfg.getTimeout
	}

	id := c.ids.nextID()
	payload, err := encodePayload(getPayload{Label: label, ID: id, Param: param}, c.cfg.compression)
	if err != nil {
		return nil, err
	}

	c.mu.RLock()
	sess := c.session
	conn := c.conn
	c.mu.RUnlock()
	if sess == nil || conn == nil {
		return nil, fmt.Errorf("%w: 会话不可用", ErrNotConnected)
	}

	pending := &clientGetPending{ch: make(chan serverGetResult, 1)}
	c.getsMu.Lock()
	c.gets[id] = pending
	c.getsMu.Unlock()
	defer func() {
		c.getsMu.Lock()
		delete(c.gets, id)
		c.getsMu.Unlock()
	}()

	wire, err := sess.seal(commandGet, c.cfg.name, payload, c.cfg.maxDatagram)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Write(wire); err != nil {
		c.ctr.addError()
		c.markDisconnected("GET 发送失败")
		return nil, fmt.Errorf("beacon-tower: 发送 Get 失败: %w", err)
	}
	c.ctr.addSent()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-pending.ch:
		if r.stateCode != stateCodeOK {
			return nil, fmt.Errorf("%w: state=%d handlerCode=%d", ErrRemoteError, r.stateCode, r.handlerCode)
		}
		return r.data, nil
	case <-timer.C:
		return nil, fmt.Errorf("%w: Get label=%q", ErrTimeout, label)
	case <-c.stopCh:
		return nil, ErrClosed
	}
}

// GetHandleFunc 注册处理「服务端向客户端 Get」的处理器；重复注册返回 ErrHandlerExists。
func (c *Client) GetHandleFunc(label string, fn ClientGetFunc) error {
	if label == "" || fn == nil {
		return fmt.Errorf("%w: get 参数非法", ErrInvalidArgument)
	}
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if _, ok := c.getHandles[label]; ok {
		return fmt.Errorf("%w: get label %q", ErrHandlerExists, label)
	}
	c.getHandles[label] = fn
	return nil
}

// NoticeHandleFunc 注册处理服务端下发的 Notice；重复注册返回 ErrHandlerExists。
func (c *Client) NoticeHandleFunc(label string, fn ClientNoticeFunc) error {
	if label == "" || fn == nil {
		return fmt.Errorf("%w: notice 参数非法", ErrInvalidArgument)
	}
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if _, ok := c.noticeHandles[label]; ok {
		return fmt.Errorf("%w: notice label %q", ErrHandlerExists, label)
	}
	c.noticeHandles[label] = fn
	return nil
}
