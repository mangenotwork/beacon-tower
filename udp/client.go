package udp

import (
	"context"
	"crypto/subtle"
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
// 与 v0.0.3 的关键区别（PLAN.md C2/C4/C6/C9/C10/C12）：
//   - 状态机显式建模，心跳回包丢失会触发重连而不是停摆；
//   - 不再接管信号、不再 os.Exit；Start/Wait/Stop 可嵌入宿主程序；
//   - 积压是实例级、可配置目录/批量/限速，只在已连接时按批次补发；
//   - 服务端按 msgID 去重，ACK 丢失后的重传不会重复执行业务；
//   - 线格式 v2 支持消息分片（REL-05/REL-06），大消息自动拆分、接收端重组。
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

	// 安全（SEC-02/06/09）。
	secretMu           sync.RWMutex
	secret             string
	expectedServerName string
	pendingNonce       []byte
	pendingSecret      string

	lastReply int64 // UnixNano，原子

	getHandles    map[string]ClientGetFunc
	noticeHandles map[string]ClientNoticeFunc
	handleMu      sync.RWMutex

	backlog *backlog
	asm     *assembler
	seen    *dedupSet

	getsMu sync.Mutex
	gets   map[uint64]*clientGetPending

	pingsMu sync.Mutex
	pings   map[uint64]*clientPingPending

	// putResultFn 在收到 Put ACK 后回调（DX-03），可为 nil。
	putResultFn ClientPutResultFunc
	// putAcks 用于保证同一条 Put 的结果回调至多一次（重复 ACK 去重）。
	putAcks *dedupSet

	// 可观测性（OBS-01/02）。
	events eventEmitter
	rtt    rttTracker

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

type clientPingPending struct {
	ch   chan time.Duration
	sent time.Time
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
	if cfg.usingInsecureDefaults() && !cfg.allowInsecureDefaults {
		return nil, ErrInsecureDefaults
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
		DisableSync:  !cfg.backlogFsync,
	}, logger)
	if err != nil {
		return nil, err
	}

	asmCfg := assemblyConfig{
		Timeout:      cfg.reassemblyTimeout,
		MaxStates:    cfg.maxAssemblies,
		MaxBytes:     int64(cfg.maxMessage) * 2,
		MaxFragments: cfg.maxFragments,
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
		asm:           newAssembler(asmCfg),
		seen:          newDedupSet(dedupWindowSize),
		putAcks:       newDedupSet(dedupWindowSize),
		gets:          make(map[uint64]*clientGetPending),
		pings:         make(map[uint64]*clientPingPending),
		stopCh:        make(chan struct{}),

		secret:             cfg.secret,
		expectedServerName: cfg.expectedServerName,
	}
	c.jobCh = make(chan *clientJob, cfg.queueDepth)
	c.bufPool.New = func() interface{} { return make([]byte, cfg.maxDatagram) }

	if cfg.usingInsecureDefaults() {
		logger.Warnf("使用默认连接码/密钥（已显式允许，不安全），生产环境请通过 WithConnectCode / WithSecret 配置；日志不会打印凭据")
	}
	logger.Infof("客户端已创建（name=%q, host=%s, workers=%d, heartbeat=%v, maxMessage=%d）",
		cfg.name, host, cfg.workers, cfg.heartbeat, cfg.maxMessage)
	return c, nil
}

func backlogFileName(name string) string {
	if name == "" {
		return "client.udb"
	}
	return name + ".udb"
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

// Stats 返回实例统计快照（OBS-01）：含积压长度、在线状态与 RTT 近似分位。
func (c *Client) Stats() Stats {
	st := c.ctr.snapshot()
	if c.backlog != nil {
		st.BacklogLength = c.backlog.len()
	}
	if c.Connected() {
		st.OnlineClients = 1
	}
	st.RTT = c.rtt.snapshot()
	return st
}

// OnEvent 注册事件 Hook（OBS-02）：覆盖旧 Hook；回调同步执行且会被 recover，不能阻塞。
func (c *Client) OnEvent(fn func(Event)) { c.events.set(fn) }

// ClearEventHook 注销事件 Hook。
func (c *Client) ClearEventHook() { c.events.clear() }

// Start 建立 socket、加载积压、启动收发与心跳/重连循环，并立即发起首次握手。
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

	logWithFields(c.log, LogLevelInfo, "客户端生效配置", map[string]string{
		"config": redactedConfigSummary(c.cfg, false),
	})
	if c.cfg.packetTrace {
		logWithFields(c.log, LogLevelInfo, "数据报轨迹已开启（debug 级别输出，脱敏）", nil)
	}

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

	c.sendConnect()
	return nil
}

// resetStarted 在 Start 失败时回滚启动标记，允许调用方修复配置后重试。
func (c *Client) resetStarted() {
	c.lifeMu.Lock()
	c.started = false
	c.lifeMu.Unlock()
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

// WaitContext 带取消的 Wait：ctx 取消时返回 ctx.Err()。
func (c *Client) WaitContext(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		c.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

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

// StopContext 带超时/取消的 Stop：ctx 到期返回 ctx.Err()，实例仍会在后台完成停止。
func (c *Client) StopContext(ctx context.Context) error {
	done := make(chan error, 1)
	go func() { done <- c.Stop() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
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
		c.ctr.addBytesReceived(n)
		job := &clientJob{buf: buf, n: n, addr: cloneUDPAddr(addr)}
		if c.cfg.queueFullPolicy == QueueFullBlock {
			select {
			case c.jobCh <- job:
				buf = c.bufPool.Get().([]byte)
			case <-c.stopCh:
				c.bufPool.Put(buf)
				return
			}
			continue
		}
		select {
		case c.jobCh <- job:
			buf = c.bufPool.Get().([]byte)
		default:
			c.ctr.addDropped()
			c.events.emit(Event{Type: EventDrop, Addr: addr.String(), Reason: "queue full"})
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
	cmd, bootstrap, err := peekWireHeader(job.buf, job.n)
	if err != nil {
		c.ctr.addError()
		c.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bad header: " + err.Error()})
		return
	}
	if bootstrap {
		if cmd != commandReply {
			c.ctr.addError()
			c.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bootstrap non-reply"})
			return
		}
		c.secretMu.RLock()
		secret := c.pendingSecret
		c.secretMu.RUnlock()
		if secret == "" {
			secret = c.currentSecret()
		}
		bootKey := bootstrapKeyFromSecret(secret)
		pkt, err := openPacket(bootKey, true, job.buf[:job.n], job.n)
		if err != nil {
			c.ctr.addAuthFail()
			c.events.emit(Event{Type: EventAuthFailure, Name: c.cfg.name, Addr: job.addr.String(), Reason: "bootstrap decrypt"})
			return
		}
		if pkt.Command != cmd {
			c.ctr.addError()
			return
		}
		if c.cfg.packetTrace {
			tracePacketRx(c.log, "client", pkt, job.n)
		}
		c.handleConnectReply(secret, pkt.Data)
		return
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		c.ctr.addAuthFail()
		c.events.emit(Event{Type: EventAuthFailure, Name: c.cfg.name, Addr: job.addr.String(), Reason: "no session"})
		return
	}
	pkt, err := openPacket(sess.key, false, job.buf[:job.n], job.n)
	if err != nil {
		if errors.Is(err, ErrAuthFailed) {
			c.ctr.addAuthFail()
			c.events.emit(Event{Type: EventAuthFailure, Name: c.cfg.name, Addr: job.addr.String(), Reason: "aead verification"})
		} else {
			c.ctr.addError()
		}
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
	if c.cfg.packetTrace {
		tracePacketRx(c.log, "client", pkt, job.n)
	}

	if pkt.FragTotal > 1 {
		// Notice 的重复分片（服务端重试整条消息）：直接补 ACK，不再重组/执行。
		if pkt.Command == commandNotice && c.seen.has(int64(pkt.MsgID)) {
			rep := replyPayload{Type: uint8(commandNotice), StateCode: stateCodeOK}
			c.replyWith(sess, pkt.MsgID, rep)
			return
		}
		complete, assembled, aerr := c.asm.add(pkt.MsgID, pkt.FragIndex, pkt.FragTotal, pkt.Data, time.Now())
		if aerr != nil {
			c.ctr.addError()
			c.log.Debugf("客户端分片重组失败: msgID=%d err=%v", pkt.MsgID, aerr)
			return
		}
		if !complete {
			return
		}
		pkt.Data = assembled
	}

	switch pkt.Command {
	case commandReply:
		c.handleReply(pkt.MsgID, pkt.Data)
	case commandGet:
		c.handleGetRequest(sess, pkt.MsgID, pkt.Data)
	case commandNotice:
		c.handleNotice(sess, pkt.MsgID, pkt.Data)
	default:
		c.ctr.addError()
	}
}

func (c *Client) handleConnectReply(attemptSecret string, data []byte) {
	// 已连接后忽略重复/重放的连接应答，避免旧应答把会话密钥回退。
	if atomic.LoadInt32(&c.state) == clientStateConnected {
		return
	}
	c.secretMu.RLock()
	pendingNonce := append([]byte(nil), c.pendingNonce...)
	expectedServer := c.expectedServerName
	c.secretMu.RUnlock()

	var rep connectReplyPayload
	if err := decodePayload(data, c.cfg.compression, &rep); err != nil {
		c.ctr.addError()
		return
	}
	// SEC-03/06：校验服务端回显的 challenge nonce（防重放/伪造服务端）。
	if len(pendingNonce) == 0 || subtle.ConstantTimeCompare(rep.ClientNonce, pendingNonce) != 1 {
		c.ctr.addAuthFail()
		c.log.Warnf("握手应答 nonce 校验失败（可能的伪造/重放服务端），已拒绝")
		c.events.emit(Event{Type: EventAuthFailure, Name: c.cfg.name, Addr: c.host, Reason: "handshake nonce mismatch"})
		return
	}
	// SEC-06：可选的服务端身份校验。
	if expectedServer != "" && rep.ServerName != expectedServer {
		c.ctr.addAuthFail()
		c.log.Warnf("握手应答的服务端名称不符: got=%q want=%q", rep.ServerName, expectedServer)
		c.events.emit(Event{Type: EventAuthFailure, Name: c.cfg.name, Addr: c.host, Reason: "server name mismatch"})
		return
	}
	key, err := sessionKeyFromSecret(attemptSecret, rep.SessionSalt)
	if err != nil {
		c.ctr.addError()
		c.log.Errorf("派生会话密钥失败: %v", err)
		return
	}

	// 新会话开始：丢弃上一会话遗留的未完成分片。
	c.asm.reset()

	c.mu.Lock()
	already := atomic.LoadInt32(&c.state) == clientStateConnected
	c.session = &clientSession{baseSession: newBaseSession(key)}
	c.missed = 0
	c.backoff = c.cfg.reconnectMin
	c.pendingLoad = true
	atomic.StoreInt32(&c.state, clientStateConnected)
	atomic.StoreInt64(&c.lastReply, time.Now().UnixNano())
	c.mu.Unlock()

	c.secretMu.Lock()
	c.pendingNonce = nil
	c.pendingSecret = ""
	c.secretMu.Unlock()

	if !already {
		c.log.Infof("与服务端握手成功（%s）", c.host)
		logWithFields(c.log, LogLevelInfo, "session established", map[string]string{
			"role": "client", "name": c.cfg.name, "addr": c.host,
		})
		c.events.emit(Event{Type: EventConnect, Name: c.cfg.name, Addr: c.host})
	}
}

func (c *Client) handleReply(msgID uint64, data []byte) {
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
		c.onPutAck(msgID, rep.StateCode)
	case commandGet:
		c.getsMu.Lock()
		pending, ok := c.gets[msgID]
		c.getsMu.Unlock()
		if !ok {
			return
		}
		select {
		case pending.ch <- serverGetResult{data: rep.Data, handlerCode: rep.HandlerCode, stateCode: rep.StateCode}:
		default:
			c.ctr.addDropped()
		}
	case commandPing:
		c.pingsMu.Lock()
		pending := c.pings[msgID]
		c.pingsMu.Unlock()
		if pending == nil {
			return
		}
		select {
		case pending.ch <- time.Since(pending.sent):
		default:
			c.ctr.addDropped()
		}
	default:
		c.ctr.addError()
	}
}

func (c *Client) onPutAck(msgID uint64, state uint8) {
	id := int64(msgID)
	// 重复 ACK（分片重传后的补 ACK）只清理积压，不再回调结果。
	if c.putAcks.mark(id) {
		c.backlog.del(id)
		c.mu.Lock()
		delete(c.lastSent, id)
		c.mu.Unlock()
		return
	}
	item, hasItem := c.backlog.item(id)
	c.mu.Lock()
	delete(c.lastSent, id)
	c.mu.Unlock()

	status := StatusCode(state)
	switch status {
	case StatusOK:
		c.backlog.del(id)
	case StatusAuthFail:
		c.markDisconnected("PUT 应答认证失败")
		return
	case StatusHandlerError:
		c.backlog.del(id)
		c.ctr.addError()
		c.log.Errorf("服务端 handler 处理失败（msgID=%d），已放弃该消息", msgID)
		c.events.emit(Event{Type: EventHandlerError, Name: c.cfg.name, Addr: c.host, Reason: "put handler error"})
	default:
		// 服务端明确拒绝（label 未注册 / handler 返回 error / 请求非法）：放弃该消息，避免无限重试。
		c.backlog.del(id)
		c.ctr.addError()
		c.log.Errorf("服务端拒绝 Put（msgID=%d, status=%s），已放弃该消息", msgID, status)
		c.events.emit(Event{Type: EventDrop, Name: c.cfg.name, Addr: c.host, Reason: "put rejected: " + status.String()})
	}
	// 只有仍在积压条目里的消息才回调：重复 ACK（分片重复补 ACK）不会触发多次回调。
	if !hasItem {
		return
	}
	var resultErr error
	if status != StatusOK {
		resultErr = &RemoteError{Status: status}
	}
	c.invokePutResult(item, status, resultErr)
}

func (c *Client) invokePutResult(item backlogItem, status StatusCode, err error) {
	c.handleMu.RLock()
	fn := c.putResultFn
	c.handleMu.RUnlock()
	if fn == nil {
		return
	}
	result := PutResult{Label: item.Label, MsgID: item.ID, Status: status, Err: err}
	func() {
		defer func() {
			if r := recover(); r != nil {
				c.ctr.addError()
				c.log.Errorf("put result handler panic: %v", r)
			}
		}()
		fn(c, result)
	}()
}

func (c *Client) handleGetRequest(sess *clientSession, msgID uint64, data []byte) {
	var req getPayload
	if err := decodePayload(data, c.cfg.compression, &req); err != nil {
		c.ctr.addError()
		return
	}
	if req.Label == "" {
		c.ctr.addGetRequest()
		c.replyWith(sess, msgID, replyPayload{Type: uint8(commandGet), StateCode: stateCodeBadReq})
		return
	}
	c.ctr.addGetRequest()
	c.handleMu.RLock()
	fn, ok := c.getHandles[req.Label]
	c.handleMu.RUnlock()
	if !ok {
		c.log.Warnf("收到未注册的 get label=%q", req.Label)
		c.ctr.addDropped()
		c.events.emit(Event{Type: EventDrop, Name: c.cfg.name, Addr: c.host, Reason: "unregistered get label"})
		c.replyWith(sess, msgID, replyPayload{Type: uint8(commandGet), StateCode: stateCodeBadReq})
		return
	}

	resp := replyPayload{Type: uint8(commandGet), StateCode: stateCodeOK}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				c.ctr.addError()
				c.log.Errorf("get handler panic: %v", r)
				c.events.emit(Event{Type: EventHandlerError, Name: c.cfg.name, Addr: c.host, Reason: "get handler panic"})
			}
		}()
		resp.HandlerCode, resp.Data = fn(c, req.Param)
	}()
	if panicked {
		resp = replyPayload{Type: uint8(commandGet), StateCode: stateCodeBadReq}
	}
	payload, err := encodePayload(resp, c.cfg.compression)
	if err != nil {
		c.ctr.addError()
		return
	}
	if len(payload) > c.cfg.maxMessage {
		c.log.Warnf("get 应答超过 maxMessage（%d>%d），返回 badReq", len(payload), c.cfg.maxMessage)
		c.replyWith(sess, msgID, replyPayload{Type: uint8(commandGet), StateCode: stateCodeBadReq})
		return
	}
	c.replyWith(sess, msgID, resp)
}

func (c *Client) handleNotice(sess *clientSession, msgID uint64, data []byte) {
	var req noticePayload
	if err := decodePayload(data, c.cfg.compression, &req); err != nil {
		c.ctr.addError()
		return
	}
	if req.Label == "" {
		c.ctr.addError()
		return
	}
	// 先 ACK（丢 ACK 时服务端会重发；重发不再重复执行业务）。
	c.replyWith(sess, msgID, replyPayload{Type: uint8(commandNotice), StateCode: stateCodeOK})

	if c.seen.mark(int64(msgID)) {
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

func (c *Client) replyWith(sess *clientSession, msgID uint64, rep replyPayload) {
	payload, err := encodePayload(rep, c.cfg.compression)
	if err != nil {
		c.ctr.addError()
		return
	}
	if err := c.writeMessage(sess, commandReply, msgID, payload); err != nil {
		c.ctr.addError()
		c.markDisconnected("应答发送失败")
	}
}

// writeMessage 把一个完整消息按 chunkSize 分片、逐片 AEAD 封装并发送（REL-06）。
func (c *Client) writeMessage(sess *clientSession, cmd commandCode, msgID uint64, payload []byte) error {
	if len(payload) > c.cfg.maxMessage {
		return fmt.Errorf("%w: %d > %d", ErrMessageTooLarge, len(payload), c.cfg.maxMessage)
	}
	chunks := splitMessageSlices(payload, c.cfg.chunkSize)
	if len(chunks) > c.cfg.maxFragments {
		return fmt.Errorf("%w: 分片数 %d 超过上限 %d", ErrMessageTooLarge, len(chunks), c.cfg.maxFragments)
	}
	total := uint16(len(chunks))

	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return ErrNotStarted
	}
	for i, chunk := range chunks {
		wire, counter, err := sess.sealMessage(cmd, c.cfg.name, msgID, uint16(i), total, chunk, c.cfg.maxDatagram)
		if err != nil {
			return fmt.Errorf("封会话包失败: %w", err)
		}
		if _, err := conn.Write(wire); err != nil {
			return fmt.Errorf("发送会话包失败: %w", err)
		}
		c.ctr.addSent()
		c.ctr.addBytesSent(len(wire))
		if c.cfg.packetTrace {
			tracePacketTx(c.log, "client", wireMeta{
				Command: cmd, Name: c.cfg.name, MsgID: msgID,
				FragIndex: uint16(i), FragTotal: total, Counter: counter,
			}, len(wire))
		}
	}
	return nil
}

// ---- 状态机 / 心跳 / 重连 ----

func (c *Client) livenessLoop() {
	defer c.wg.Done()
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
	c.asm.prune(now)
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
	secret := c.currentSecret()
	nonce, err := randomBytes(16)
	if err != nil {
		c.ctr.addError()
		c.log.Errorf("生成握手 nonce 失败: %v", err)
		return
	}
	req := connectRequestPayload{Code: c.cfg.connectCode, ClientNonce: nonce}
	payload, err := encodePayload(req, c.cfg.compression)
	if err != nil {
		c.ctr.addError()
		c.log.Errorf("编码连接包失败: %v", err)
		return
	}

	// 记录本次握手使用的 secret/nonce：应答解密与校验都以本次尝试为准（支持并发轮换）。
	c.secretMu.Lock()
	c.pendingNonce = nonce
	c.pendingSecret = secret
	c.secretMu.Unlock()

	wire, err := sealBootstrapMessage(bootstrapKeyFromSecret(secret), commandConnect,
		c.cfg.name, payload, c.cfg.maxDatagram)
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

// currentSecret 返回当前使用的 PSK（SEC-02/09）。
func (c *Client) currentSecret() string {
	c.secretMu.RLock()
	defer c.secretMu.RUnlock()
	return c.secret
}

// RotateSecret 轮换客户端 PSK（SEC-09）：立即用新密钥重新握手；服务端需在宽限期内仍接受旧密钥。
// 已发送但未确认的数据保留在积压中，重连后按新会话补发。
func (c *Client) RotateSecret(secret string) error {
	if len(secret) < minSecretLen {
		return fmt.Errorf("%w: secret 至少 %d 字节", ErrInvalidSecret, minSecretLen)
	}
	c.secretMu.Lock()
	c.secret = secret
	c.pendingNonce = nil
	c.pendingSecret = ""
	c.secretMu.Unlock()
	c.log.Infof("客户端密钥已轮换，将重新握手（不会打印密钥内容）")
	c.markDisconnected("密钥轮换")
	return nil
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
	msgID := uint64(c.ids.nextID())
	if err := c.writeMessage(sess, commandHeartbeat, msgID, nil); err != nil {
		c.ctr.addError()
		c.markDisconnected("心跳发送失败")
	}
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
		c.events.emit(Event{Type: EventDisconnect, Name: c.cfg.name, Addr: c.host, Reason: reason})
	}
}

// ---- 积压补发 ----

func (c *Client) drainLoop() {
	defer c.wg.Done()
	interval := c.cfg.drainInterval
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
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
		if sent {
			c.ctr.addRetransmission()
		}
		if !c.sendPut(item) {
			return
		}
	}
}

// sendPut 发送一条积压项（按需分片）；返回 false 表示连接已不可用、应停止本轮补发。
func (c *Client) sendPut(item backlogItem) bool {
	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		return false
	}
	if err := c.writeMessage(sess, commandPut, uint64(item.ID), item.Body); err != nil {
		c.ctr.addError()
		if errors.Is(err, ErrMessageTooLarge) || errors.Is(err, ErrPacketTooLarge) {
			// 超长消息不可能发出：丢弃并记录，避免毒化整个积压队列。
			c.backlog.del(item.ID)
			c.mu.Lock()
			delete(c.lastSent, item.ID)
			c.mu.Unlock()
			c.log.Errorf("积压项 %d（label=%q）无法编码发送（%v），已丢弃", item.ID, item.Label, err)
			return true
		}
		c.markDisconnected("补发写入失败")
		return false
	}
	c.mu.Lock()
	c.lastSent[item.ID] = time.Now()
	c.mu.Unlock()
	return true
}

// ---- 业务 API ----

// Put 上报数据：先完成编码与大小校验，再入实例积压；已连接时立即发送。
// 单条消息超过 maxMessage 返回 ErrMessageTooLarge（不再静默发送，PLAN.md C12）。
func (c *Client) Put(label string, data []byte) error {
	if label == "" {
		return fmt.Errorf("%w: put label 不能为空", ErrInvalidArgument)
	}
	if atomic.LoadInt32(&c.state) == clientStateClosed {
		return ErrClosed
	}
	msgID := uint64(c.ids.nextID())
	payload, err := encodePayload(putPayload{Label: label, Body: data}, c.cfg.compression)
	if err != nil {
		return err
	}
	if err := c.checkMessageSize(payload); err != nil {
		return err
	}
	if err := c.backlog.add(backlogItem{ID: int64(msgID), Label: label, Body: payload}); err != nil {
		c.events.emit(Event{Type: EventBacklogOverflow, Name: c.cfg.name, Addr: c.host, Reason: err.Error()})
		return err
	}
	if c.Connected() {
		c.sendPut(backlogItem{ID: int64(msgID), Label: label, Body: payload})
	}
	return nil
}

// PutContext 是带 context 的 Put（DX-02）：ctx 已取消时立即返回 ctx.Err()，不做任何入队。
// 入队是本地动作、不阻塞；因此 ctx 只决定「是否接受这次提交」。
func (c *Client) PutContext(ctx context.Context, label string, data []byte) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return c.Put(label, data)
}

func (c *Client) checkMessageSize(payload []byte) error {
	if len(payload) > c.cfg.maxMessage {
		return fmt.Errorf("%w: 编码后 %d 字节超过 maxMessage=%d（可分片，但消息本身有上限）",
			ErrMessageTooLarge, len(payload), c.cfg.maxMessage)
	}
	chunks := splitMessageSlices(payload, c.cfg.chunkSize)
	if len(chunks) > c.cfg.maxFragments {
		return fmt.Errorf("%w: 分片数 %d 超过上限 %d（可调大 WithMaxMessage 或 WithMaxDatagram）",
			ErrMessageTooLarge, len(chunks), c.cfg.maxFragments)
	}
	return nil
}

// Get 向服务端发起请求-响应；未连接时快速失败。
func (c *Client) Get(label string, param []byte) ([]byte, error) {
	return c.GetTimeout(label, param, c.cfg.getTimeout)
}

// GetTimeout 指定超时地向服务端发起请求；大参数/大应答会自动分片与重组。
func (c *Client) GetTimeout(label string, param []byte, timeout time.Duration) ([]byte, error) {
	return c.getWithContext(context.Background(), label, param, timeout)
}

// GetContext 带 context 地向服务端发起请求（DX-02）：ctx 取消/超时返回 ctx.Err()。
func (c *Client) GetContext(ctx context.Context, label string, param []byte) ([]byte, error) {
	return c.getWithContext(ctx, label, param, c.cfg.getTimeout)
}

func (c *Client) getWithContext(ctx context.Context, label string, param []byte, timeout time.Duration) ([]byte, error) {
	if label == "" {
		return nil, fmt.Errorf("%w: get label 不能为空", ErrInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !c.Connected() {
		return nil, fmt.Errorf("%w: 尚未与服务端建立会话", ErrNotConnected)
	}
	if timeout <= 0 {
		timeout = c.cfg.getTimeout
	}

	msgID := uint64(c.ids.nextID())
	payload, err := encodePayload(getPayload{Label: label, Param: param}, c.cfg.compression)
	if err != nil {
		return nil, err
	}
	if err := c.checkMessageSize(payload); err != nil {
		return nil, err
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		return nil, fmt.Errorf("%w: 会话不可用", ErrNotConnected)
	}

	pending := &clientGetPending{ch: make(chan serverGetResult, 1)}
	c.getsMu.Lock()
	c.gets[msgID] = pending
	c.getsMu.Unlock()
	defer func() {
		c.getsMu.Lock()
		delete(c.gets, msgID)
		c.getsMu.Unlock()
	}()

	if err := c.writeMessage(sess, commandGet, msgID, payload); err != nil {
		c.ctr.addError()
		c.markDisconnected("GET 发送失败")
		return nil, fmt.Errorf("beacon-tower: 发送 Get 失败: %w", err)
	}
	start := time.Now()
	c.ctr.addGetRequest()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-pending.ch:
		if r.stateCode != stateCodeOK {
			return nil, &RemoteError{Status: StatusCode(r.stateCode), HandlerCode: r.handlerCode}
		}
		if r.handlerCode != HandlerOK {
			return r.data, &RemoteError{Status: StatusOK, HandlerCode: r.handlerCode}
		}
		c.ctr.addGetSuccess()
		c.rtt.observe(time.Since(start))
		return r.data, nil
	case <-timer.C:
		c.ctr.addGetTimeout()
		return nil, fmt.Errorf("%w: Get label=%q", ErrTimeout, label)
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.stopCh:
		return nil, ErrClosed
	}
}

// Ping 测量到服务端的 RTT（DX-07）：发送一个空 Ping 包并等待服务端立即回包。
func (c *Client) Ping() (time.Duration, error) {
	return c.PingTimeout(c.cfg.getTimeout)
}

// PingTimeout 指定超时地测量 RTT。
func (c *Client) PingTimeout(timeout time.Duration) (time.Duration, error) {
	return c.pingWithContext(context.Background(), timeout)
}

// PingContext 带 context 地测量 RTT（ctx 取消/超时返回 ctx.Err()）。
func (c *Client) PingContext(ctx context.Context) (time.Duration, error) {
	return c.pingWithContext(ctx, c.cfg.getTimeout)
}

func (c *Client) pingWithContext(ctx context.Context, timeout time.Duration) (time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !c.Connected() {
		return 0, fmt.Errorf("%w: 尚未与服务端建立会话", ErrNotConnected)
	}
	if timeout <= 0 {
		timeout = c.cfg.getTimeout
	}

	c.mu.RLock()
	sess := c.session
	c.mu.RUnlock()
	if sess == nil {
		return 0, fmt.Errorf("%w: 会话不可用", ErrNotConnected)
	}

	msgID := uint64(c.ids.nextID())
	pending := &clientPingPending{ch: make(chan time.Duration, 1), sent: time.Now()}
	c.pingsMu.Lock()
	c.pings[msgID] = pending
	c.pingsMu.Unlock()
	defer func() {
		c.pingsMu.Lock()
		delete(c.pings, msgID)
		c.pingsMu.Unlock()
	}()

	if err := c.writeMessage(sess, commandPing, msgID, nil); err != nil {
		c.ctr.addError()
		c.markDisconnected("PING 发送失败")
		return 0, fmt.Errorf("beacon-tower: 发送 Ping 失败: %w", err)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case rtt := <-pending.ch:
		c.rtt.observe(rtt)
		return rtt, nil
	case <-timer.C:
		return 0, fmt.Errorf("%w: Ping", ErrTimeout)
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-c.stopCh:
		return 0, ErrClosed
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

// RemoveGetHandleFunc 注销 Get 处理器（DX-03）；不存在返回 ErrNotFound。
func (c *Client) RemoveGetHandleFunc(label string) error {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if _, ok := c.getHandles[label]; !ok {
		return fmt.Errorf("%w: get label %q", ErrNotFound, label)
	}
	delete(c.getHandles, label)
	return nil
}

// RemoveNoticeHandleFunc 注销 Notice 处理器；不存在返回 ErrNotFound。
func (c *Client) RemoveNoticeHandleFunc(label string) error {
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if _, ok := c.noticeHandles[label]; !ok {
		return fmt.Errorf("%w: notice label %q", ErrNotFound, label)
	}
	delete(c.noticeHandles, label)
	return nil
}

// PutResultHandleFunc 注册 Put 结果回调（DX-03）：每条 Put 收到 ACK 后回调一次，
// 可区分成功 / 服务端拒绝 / handler 返回 error。重复注册返回 ErrHandlerExists。
func (c *Client) PutResultHandleFunc(fn ClientPutResultFunc) error {
	if fn == nil {
		return fmt.Errorf("%w: put result handler 不能为 nil", ErrInvalidArgument)
	}
	c.handleMu.Lock()
	defer c.handleMu.Unlock()
	if c.putResultFn != nil {
		return fmt.Errorf("%w: put result handler", ErrHandlerExists)
	}
	c.putResultFn = fn
	return nil
}

// ClearPutResultHandleFunc 注销 Put 结果回调。
func (c *Client) ClearPutResultHandleFunc() {
	c.handleMu.Lock()
	c.putResultFn = nil
	c.handleMu.Unlock()
}
