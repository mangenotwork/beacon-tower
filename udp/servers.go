package udp

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Servers 是 UDP 服务端实例。
//
// 与 v0.0.3 的关键区别（PLAN.md C1/C3/C4/C6/C8）：
//   - 所有连接/在线状态都在实例内，由 RWMutex 保护，没有包级全局 map；
//   - 收包由固定 worker pool 处理（带队列上限与丢弃计数），不再每包一个 goroutine；
//   - Start/Wait/Stop 生命周期可嵌入宿主程序，不再接管信号、不再 os.Exit；
//   - Notice 按 msgID 逐目标确认，支持部分成功、并发扇出、不会泄漏 goroutine。
type Servers struct {
	addr string
	port int

	cfg options
	log Logger
	ids *idGenerator
	ctr counters

	conn *net.UDPConn

	mu       sync.RWMutex
	sessions map[string]*serverSession            // addr.String() -> session
	names    map[string]map[string]*serverSession // name -> addr.String() -> session

	handleMu   sync.RWMutex
	putHandles map[string]ServersPutFunc
	getHandles map[string]ServersGetFunc

	reqMu   sync.Mutex
	gets    map[int64]*serverGetPending
	notices map[int64]*noticePendingState

	// dedups 按客户端名称维护 msgID 去重集合：断线重连（新 session）后仍能识别重复投递。
	dedupMu sync.Mutex
	dedups  map[string]*dedupSet

	lifeMu   sync.Mutex
	started  bool
	stopOnce sync.Once
	stopErr  error
	stopCh   chan struct{}
	wg       sync.WaitGroup

	jobCh   chan *serverJob
	bufPool sync.Pool
}

type serverJob struct {
	buf  []byte
	n    int
	addr *net.UDPAddr
}

type serverGetResult struct {
	data        []byte
	handlerCode int
	stateCode   uint8
}

type serverGetPending struct {
	ch chan serverGetResult
}

type noticeTargetState struct {
	name  string
	acked bool
}

type noticePendingState struct {
	mu        sync.Mutex
	targets   map[string]*noticeTargetState // addr -> state
	remaining int
	allAcked  chan struct{}
}

type baseSession struct {
	key         wireKey
	recv        *replayWindow
	mu          sync.Mutex
	sendCounter uint32
}

func newBaseSession(key wireKey) *baseSession {
	return &baseSession{key: key, recv: newReplayWindow()}
}

// seal 用会话密钥封包；发送计数器在会话内单调递增（重放防护的另一半）。
func (b *baseSession) seal(cmd commandCode, name string, payload []byte, maxDatagram int) ([]byte, error) {
	b.mu.Lock()
	b.sendCounter++
	counter := b.sendCounter
	key := b.key
	b.mu.Unlock()
	return sealPacket(key, false, cmd, name, counter, payload, maxDatagram)
}

type serverSession struct {
	*baseSession

	addr     string
	udpAddr  *net.UDPAddr
	name     string
	lastSeen int64 // UnixNano，原子读写
}

func newServerSession(addr *net.UDPAddr, name string, key wireKey) *serverSession {
	ss := &serverSession{
		baseSession: newBaseSession(key),
		addr:        addr.String(),
		udpAddr:     cloneUDPAddr(addr),
		name:        name,
	}
	atomic.StoreInt64(&ss.lastSeen, time.Now().UnixNano())
	return ss
}

func (ss *serverSession) touch() { atomic.StoreInt64(&ss.lastSeen, time.Now().UnixNano()) }

func (ss *serverSession) lastSeenTime() time.Time {
	return time.Unix(0, atomic.LoadInt64(&ss.lastSeen))
}

// NewServers 创建服务端并绑定 UDP 端口。只构造 + listen，不启动收发循环；
// 需要调用 Start（或 Run）后才开始工作（PLAN.md C4）。
func NewServers(addr string, port int, opts ...Option) (*Servers, error) {
	if addr == "" {
		addr = "0.0.0.0"
	}
	cfg := defaultOptions()
	if err := applyOptions(opts, &cfg, true); err != nil {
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

	s := &Servers{
		addr:       addr,
		port:       port,
		cfg:        cfg,
		log:        logger,
		ids:        ids,
		sessions:   make(map[string]*serverSession),
		names:      make(map[string]map[string]*serverSession),
		putHandles: make(map[string]ServersPutFunc),
		getHandles: make(map[string]ServersGetFunc),
		gets:       make(map[int64]*serverGetPending),
		notices:    make(map[int64]*noticePendingState),
		dedups:     make(map[string]*dedupSet),
		stopCh:     make(chan struct{}),
	}
	s.jobCh = make(chan *serverJob, cfg.queueDepth)
	s.bufPool.New = func() interface{} {
		buf := make([]byte, cfg.maxDatagram)
		return buf
	}

	udpAddr := &net.UDPAddr{IP: net.ParseIP(addr), Port: port}
	s.conn, err = net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("beacon-tower: 监听 %s:%d 失败: %w", addr, port, err)
	}

	if cfg.connectCode == defaultConnectCode && cfg.secret == defaultSecret {
		logger.Warnf("使用默认连接码/密钥（不安全），生产环境请通过 WithConnectCode / WithSecret 配置；日志不会打印凭据")
	}
	logger.Infof("服务端已监听 %s（name=%q, workers=%d, maxDatagram=%d）",
		s.conn.LocalAddr().String(), cfg.name, cfg.workers, cfg.maxDatagram)
	return s, nil
}

// LocalAddr 返回实际监听地址。
func (s *Servers) LocalAddr() net.Addr { return s.conn.LocalAddr() }

// GetServersName 返回服务端名称。
func (s *Servers) GetServersName() string { return s.cfg.name }

// Start 启动收包、worker 与时间轮。可安全重复调用；停止后返回 ErrClosed。
func (s *Servers) Start() error {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.started {
		select {
		case <-s.stopCh:
			return ErrClosed
		default:
			return nil
		}
	}
	s.started = true

	s.wg.Add(1)
	go s.readLoop()
	for i := 0; i < s.cfg.workers; i++ {
		s.wg.Add(1)
		go s.workerLoop()
	}
	s.wg.Add(1)
	go s.scanLoop()
	return nil
}

// Run 是「Start + Wait」的便捷方法，阻塞直到 Stop 被调用；不接管信号、不 os.Exit。
func (s *Servers) Run() error {
	if err := s.Start(); err != nil {
		return err
	}
	s.Wait()
	return nil
}

// Wait 阻塞直到收发循环全部退出（通常在 Stop 之后调用）。
func (s *Servers) Wait() { s.wg.Wait() }

// Stop 优雅停止：唤醒阻塞中的 Get/Notice、关闭 socket、停止 worker 与时间轮。
// 幂等，可重复调用。
func (s *Servers) Stop() error {
	s.stopOnce.Do(func() {
		s.lifeMu.Lock()
		s.started = true // 未 Start 的实例也能 Stop
		s.lifeMu.Unlock()
		close(s.stopCh)
		if s.conn != nil {
			if err := s.conn.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
				s.log.Errorf("关闭服务端 socket 失败: %v", err)
				s.stopErr = err
			}
		}
		s.wg.Wait()
	})
	return s.stopErr
}

// Stats 返回实例统计快照。
func (s *Servers) Stats() Stats { return s.ctr.snapshot() }

// PutHandleFunc 注册 Put 处理器；重复注册返回 ErrHandlerExists（不再 panic）。
func (s *Servers) PutHandleFunc(label string, fn ServersPutFunc) error {
	if label == "" {
		return fmt.Errorf("%w: put label 不能为空", ErrInvalidArgument)
	}
	if fn == nil {
		return fmt.Errorf("%w: put handler 不能为 nil", ErrInvalidArgument)
	}
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if _, ok := s.putHandles[label]; ok {
		return fmt.Errorf("%w: put label %q", ErrHandlerExists, label)
	}
	s.putHandles[label] = fn
	return nil
}

// GetHandleFunc 注册 Get 处理器；重复注册返回 ErrHandlerExists。
func (s *Servers) GetHandleFunc(label string, fn ServersGetFunc) error {
	if label == "" {
		return fmt.Errorf("%w: get label 不能为空", ErrInvalidArgument)
	}
	if fn == nil {
		return fmt.Errorf("%w: get handler 不能为 nil", ErrInvalidArgument)
	}
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if _, ok := s.getHandles[label]; ok {
		return fmt.Errorf("%w: get label %q", ErrHandlerExists, label)
	}
	s.getHandles[label] = fn
	return nil
}

func (s *Servers) readLoop() {
	defer s.wg.Done()
	defer close(s.jobCh)

	buf := s.bufPool.Get().([]byte)
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			s.bufPool.Put(buf)
			select {
			case <-s.stopCh:
			default:
				if !errors.Is(err, net.ErrClosed) {
					s.ctr.addError()
					s.log.Errorf("服务端读取失败: %v", err)
				}
			}
			return
		}
		s.ctr.addReceived()
		job := &serverJob{buf: buf, n: n, addr: cloneUDPAddr(addr)}
		select {
		case s.jobCh <- job:
			buf = s.bufPool.Get().([]byte)
		default:
			// 队列已满：丢弃并计数（UDP 语义下允许丢包，绝不无界堆积）。
			s.ctr.addDropped()
			s.bufPool.Put(buf)
			buf = s.bufPool.Get().([]byte)
		}
	}
}

func (s *Servers) workerLoop() {
	defer s.wg.Done()
	for job := range s.jobCh {
		s.handleJob(job)
		s.bufPool.Put(job.buf)
	}
}

func (s *Servers) scanLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.scanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.expireSessions()
		}
	}
}

func (s *Servers) expireSessions() {
	cutoff := time.Now().Add(-s.cfg.onlineTimeout)
	s.mu.Lock()
	defer s.mu.Unlock()
	for addr, ss := range s.sessions {
		if ss.lastSeenTime().Before(cutoff) {
			s.removeSessionLocked(addr, ss)
			s.log.Debugf("客户端超时离线: name=%q addr=%s", ss.name, ss.addr)
		}
	}
}

func (s *Servers) removeSessionLocked(addr string, ss *serverSession) {
	delete(s.sessions, addr)
	if byName, ok := s.names[ss.name]; ok {
		delete(byName, addr)
		if len(byName) == 0 {
			delete(s.names, ss.name)
		}
	}
}

func (s *Servers) sessionOf(addr string) *serverSession {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessions[addr]
}

// handleJob 解码并分发一个数据报。所有共享状态访问都在锁/原子操作内。
func (s *Servers) handleJob(job *serverJob) {
	if job.n < wireHeaderSize {
		s.ctr.addError()
		return
	}
	data := job.buf[:job.n]
	cmd := commandCode(data[0])
	bootstrap := data[12]&wireFlagBootstrap != 0

	if bootstrap {
		if cmd != commandConnect {
			s.ctr.addError()
			return
		}
		s.handleConnect(job)
		return
	}

	ss := s.sessionOf(job.addr.String())
	if ss == nil {
		s.ctr.addAuthFail()
		return
	}
	pkt, err := openPacket(ss.key, false, data, job.n)
	if err != nil {
		s.ctr.addAuthFail()
		return
	}
	if pkt.Command != cmd {
		s.ctr.addError()
		return
	}
	if !ss.recv.accept(pkt.Counter) {
		s.ctr.addReplay()
		return
	}
	name := strings.TrimRight(pkt.Name, " ")
	if name != ss.name {
		s.ctr.addAuthFail()
		return
	}
	ss.touch()

	switch pkt.Command {
	case commandHeartbeat:
		s.handleHeartbeat(ss)
	case commandPut:
		s.handlePut(ss, pkt.Data, job.n)
	case commandGet:
		s.handleGetRequest(ss, pkt.Data)
	case commandReply:
		s.handleReply(ss, job.addr, pkt.Data)
	default:
		s.ctr.addError()
	}
}

func (s *Servers) handleConnect(job *serverJob) {
	bootstrap := bootstrapKeyFromSecret(s.cfg.secret)
	pkt, err := openPacket(bootstrap, true, job.buf[:job.n], job.n)
	if err != nil {
		s.ctr.addAuthFail()
		return
	}
	code := string(pkt.Data)
	if subtle.ConstantTimeCompare([]byte(code), []byte(s.cfg.connectCode)) != 1 {
		s.ctr.addAuthFail()
		return
	}
	name := strings.TrimRight(pkt.Name, " ")
	if name == "" {
		s.ctr.addError()
		return
	}

	serverSalt, err := randomBytes(wireSaltSize)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("生成会话盐失败: %v", err)
		return
	}
	key, err := sessionKeyFromSecret(s.cfg.secret, serverSalt)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("派生会话密钥失败: %v", err)
		return
	}

	ss := newServerSession(job.addr, name, key)
	s.mu.Lock()
	if old, ok := s.sessions[ss.addr]; ok {
		s.removeSessionLocked(ss.addr, old)
	}
	s.sessions[ss.addr] = ss
	if byName, ok := s.names[name]; ok {
		byName[ss.addr] = ss
	} else {
		s.names[name] = map[string]*serverSession{ss.addr: ss}
	}
	s.mu.Unlock()

	s.log.Debugf("客户端握手成功: name=%q addr=%s", name, ss.addr)

	payload, err := encodePayload(connectReplyPayload{SessionSalt: serverSalt}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("编码连接应答失败: %v", err)
		return
	}
	wire, err := sealPacket(bootstrap, true, commandReply, s.cfg.name, 0, payload, s.cfg.maxDatagram)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("封连接应答失败: %v", err)
		return
	}
	if _, err := s.conn.WriteToUDP(wire, job.addr); err != nil {
		s.ctr.addError()
		s.log.Errorf("发送连接应答失败: %v", err)
		return
	}
	s.ctr.addSent()
}

func (s *Servers) markSeen(name string, id int64) bool {
	s.dedupMu.Lock()
	d := s.dedups[name]
	if d == nil {
		d = newDedupSet(dedupWindowSize)
		s.dedups[name] = d
	}
	s.dedupMu.Unlock()
	return d.mark(id)
}

func (s *Servers) handleHeartbeat(ss *serverSession) {
	payload, err := encodePayload(replyPayload{Type: uint8(commandHeartbeat), StateCode: stateCodeOK}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		return
	}
	if err := s.writeSession(ss, commandReply, payload); err != nil {
		s.ctr.addError()
	}
}

func (s *Servers) handlePut(ss *serverSession, data []byte, packetSize int) {
	var req putPayload
	if err := decodePayload(data, s.cfg.compression, &req); err != nil {
		s.ctr.addError()
		s.replyCode(ss, commandPut, 0, stateCodeBadReq)
		return
	}
	if req.Label == "" || req.ID == 0 {
		s.ctr.addError()
		s.replyCode(ss, commandPut, req.ID, stateCodeBadReq)
		return
	}

	if s.markSeen(ss.name, req.ID) {
		// 重复投递（ACK 丢失后的重传，含跨 reconnect 的重传）：不再执行业务处理器，只补发 ACK。
		s.replyCode(ss, commandPut, req.ID, stateCodeOK)
		return
	}

	s.handleMu.RLock()
	fn, ok := s.putHandles[req.Label]
	s.handleMu.RUnlock()
	if !ok {
		s.log.Warnf("收到未注册的 put label=%q（客户端会按 badReq 丢弃该消息）", req.Label)
		s.replyCode(ss, commandPut, req.ID, stateCodeBadReq)
		return
	}

	info := &ClientInfo{
		Name:        ss.name,
		Addr:        ss.udpAddr,
		Interactive: time.Now().Unix(),
		PacketSize:  packetSize,
	}
	panicked := s.callPutHandler(fn, info, req.Body)
	if panicked {
		s.replyCode(ss, commandPut, req.ID, stateCodeBadReq)
		return
	}
	s.replyCode(ss, commandPut, req.ID, stateCodeOK)
}

func (s *Servers) callPutHandler(fn ServersPutFunc, info *ClientInfo, body []byte) (panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			s.ctr.addError()
			s.log.Errorf("put handler panic: %v", r)
		}
	}()
	fn(s, info, body)
	return false
}

func (s *Servers) handleGetRequest(ss *serverSession, data []byte) {
	var req getPayload
	if err := decodePayload(data, s.cfg.compression, &req); err != nil {
		s.ctr.addError()
		s.replyCode(ss, commandGet, 0, stateCodeBadReq)
		return
	}
	if req.Label == "" || req.ID == 0 {
		s.ctr.addError()
		s.replyCode(ss, commandGet, req.ID, stateCodeBadReq)
		return
	}

	s.handleMu.RLock()
	fn, ok := s.getHandles[req.Label]
	s.handleMu.RUnlock()
	if !ok {
		s.log.Warnf("收到未注册的 get label=%q", req.Label)
		s.replyCode(ss, commandGet, req.ID, stateCodeBadReq)
		return
	}

	resp := replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeOK}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				s.ctr.addError()
				s.log.Errorf("get handler panic: %v", r)
			}
		}()
		resp.HandlerCode, resp.Data = fn(s, req.Param)
	}()
	if panicked {
		resp = replyPayload{Type: uint8(commandGet), ID: req.ID, StateCode: stateCodeBadReq}
	}
	payload, err := encodePayload(resp, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("编码 get 应答失败: %v", err)
		return
	}
	if err := s.writeSession(ss, commandReply, payload); err != nil {
		s.ctr.addError()
	}
}

func (s *Servers) handleReply(ss *serverSession, addr *net.UDPAddr, data []byte) {
	var rep replyPayload
	if err := decodePayload(data, s.cfg.compression, &rep); err != nil {
		s.ctr.addError()
		return
	}
	switch commandCode(rep.Type) {
	case commandGet:
		s.reqMu.Lock()
		pending, ok := s.gets[rep.ID]
		s.reqMu.Unlock()
		if !ok {
			return
		}
		result := serverGetResult{data: rep.Data, handlerCode: rep.HandlerCode, stateCode: rep.StateCode}
		select {
		case pending.ch <- result:
		default:
			s.ctr.addDropped()
		}
	case commandNotice:
		s.reqMu.Lock()
		notice, ok := s.notices[rep.ID]
		s.reqMu.Unlock()
		if !ok {
			return
		}
		notice.ack(addr.String())
	default:
		s.ctr.addError()
	}
}

func (s *Servers) replyCode(ss *serverSession, cmd commandCode, id int64, state uint8) {
	payload, err := encodePayload(replyPayload{Type: uint8(cmd), ID: id, StateCode: state}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		return
	}
	if err := s.writeSession(ss, commandReply, payload); err != nil {
		s.ctr.addError()
	}
}

func (s *Servers) writeSession(ss *serverSession, cmd commandCode, payload []byte) error {
	wire, err := ss.seal(cmd, s.cfg.name, payload, s.cfg.maxDatagram)
	if err != nil {
		return fmt.Errorf("封会话包失败: %w", err)
	}
	if _, err := s.conn.WriteToUDP(wire, ss.udpAddr); err != nil {
		return fmt.Errorf("发送会话包失败: %w", err)
	}
	s.ctr.addSent()
	return nil
}

// ---- Get（服务端主动向客户端请求）----

// Get 向指定 name 的客户端发起请求；同名多节点时随机选一个。
func (s *Servers) Get(label, name string, param []byte) ([]byte, error) {
	return s.GetAtNameTimeOut(s.cfg.getTimeout, label, name, param)
}

// GetAtNameTimeOut 指定超时地向指定 name 客户端请求。
func (s *Servers) GetAtNameTimeOut(timeout time.Duration, label, name string, param []byte) ([]byte, error) {
	return s.get(timeout, label, name, "", param)
}

// GetAtIP 向指定 name + ip 的客户端请求。
func (s *Servers) GetAtIP(label, name, ip string, param []byte) ([]byte, error) {
	return s.GetAtIPTimeOut(s.cfg.getTimeout, label, name, ip, param)
}

// GetAtIPTimeOut 指定超时地向指定 name + ip 客户端请求。
func (s *Servers) GetAtIPTimeOut(timeout time.Duration, label, name, ip string, param []byte) ([]byte, error) {
	return s.get(timeout, label, name, ip, param)
}

func (s *Servers) get(timeout time.Duration, label, name, ip string, param []byte) ([]byte, error) {
	if timeout <= 0 {
		timeout = s.cfg.getTimeout
	}
	if label == "" {
		return nil, fmt.Errorf("%w: get label 不能为空", ErrInvalidArgument)
	}
	select {
	case <-s.stopCh:
		return nil, ErrClosed
	default:
	}

	targets := s.lookupSessions(name, ip)
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: name=%q ip=%q", ErrNotFound, name, ip)
	}
	ss := targets[0]

	id := s.ids.nextID()
	payload, err := encodePayload(getPayload{Label: label, ID: id, Param: param}, s.cfg.compression)
	if err != nil {
		return nil, err
	}

	pending := &serverGetPending{ch: make(chan serverGetResult, 1)}
	s.reqMu.Lock()
	s.gets[id] = pending
	s.reqMu.Unlock()
	defer func() {
		s.reqMu.Lock()
		delete(s.gets, id)
		s.reqMu.Unlock()
	}()

	if err := s.writeSession(ss, commandGet, payload); err != nil {
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-pending.ch:
		if r.stateCode != stateCodeOK {
			return nil, fmt.Errorf("%w: state=%d handlerCode=%d", ErrRemoteError, r.stateCode, r.handlerCode)
		}
		return r.data, nil
	case <-timer.C:
		return nil, fmt.Errorf("%w: Get label=%q name=%q", ErrTimeout, label, name)
	case <-s.stopCh:
		return nil, ErrClosed
	}
}

func (s *Servers) lookupSessions(name, ip string) []*serverSession {
	if name == "" {
		name = "client"
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	byName := s.names[name]
	out := make([]*serverSession, 0, len(byName))
	for _, ss := range byName {
		if ip != "" && ss.udpAddr.IP.String() != ip {
			continue
		}
		out = append(out, ss)
	}
	return out
}

// ---- Notice（服务端下发，逐目标 ACK）----

// Notice 向 name 指定（name 为空表示默认 client 名称）的客户端下发通知。
func (s *Servers) Notice(name, label string, data []byte, retry *NoticeRetry) (NoticeResult, error) {
	select {
	case <-s.stopCh:
		return NoticeResult{}, ErrClosed
	default:
	}
	if label == "" {
		return NoticeResult{}, fmt.Errorf("%w: notice label 不能为空", ErrInvalidArgument)
	}
	targets := s.lookupSessions(name, "")
	return s.noticeTargets(targets, label, data, retry)
}

// NoticeAll 向所有在线客户端广播通知。
func (s *Servers) NoticeAll(label string, data []byte, retry *NoticeRetry) (NoticeResult, error) {
	select {
	case <-s.stopCh:
		return NoticeResult{}, ErrClosed
	default:
	}
	if label == "" {
		return NoticeResult{}, fmt.Errorf("%w: notice label 不能为空", ErrInvalidArgument)
	}
	s.mu.RLock()
	targets := make([]*serverSession, 0, len(s.sessions))
	for _, ss := range s.sessions {
		targets = append(targets, ss)
	}
	s.mu.RUnlock()
	return s.noticeTargets(targets, label, data, retry)
}

func (s *Servers) noticeTargets(targets []*serverSession, label string, data []byte, retry *NoticeRetry) (NoticeResult, error) {
	if len(targets) == 0 {
		return NoticeResult{}, ErrNotFound
	}
	maxRetry, interval := s.cfg.noticeMax, s.cfg.noticeRetry
	if retry != nil {
		if retry.MaxRetry > 0 {
			maxRetry = retry.MaxRetry
		}
		if retry.RetryInterval > 0 {
			interval = retry.RetryInterval
		}
	}

	id := s.ids.nextID()
	payload, err := encodePayload(noticePayload{Label: label, ID: id, Data: data}, s.cfg.compression)
	if err != nil {
		return NoticeResult{}, err
	}

	pending := newNoticePendingState(targets)
	s.reqMu.Lock()
	s.notices[id] = pending
	s.reqMu.Unlock()
	defer func() {
		s.reqMu.Lock()
		delete(s.notices, id)
		s.reqMu.Unlock()
	}()

	send := func() {
		for _, ss := range targets {
			if pending.isAcked(ss.addr) {
				continue
			}
			if err := s.writeSession(ss, commandNotice, payload); err != nil {
				s.ctr.addError()
				s.log.Debugf("notice 下发失败: name=%q addr=%s err=%v", ss.name, ss.addr, err)
			}
		}
	}
	send()

	timer := time.NewTimer(interval)
	defer timer.Stop()
	for attempt := 0; ; attempt++ {
		select {
		case <-pending.allAcked:
			return pending.result(), nil
		case <-s.stopCh:
			return pending.result(), ErrClosed
		case <-timer.C:
			if attempt >= maxRetry {
				res := pending.result()
				if len(res.Failed) > 0 {
					return res, ErrNoticePartial
				}
				return res, nil
			}
			send()
			timer.Reset(interval)
		}
	}
}

func newNoticePendingState(targets []*serverSession) *noticePendingState {
	p := &noticePendingState{
		targets:   make(map[string]*noticeTargetState, len(targets)),
		remaining: len(targets),
		allAcked:  make(chan struct{}, 1),
	}
	for _, ss := range targets {
		p.targets[ss.addr] = &noticeTargetState{name: ss.name}
	}
	return p
}

func (p *noticePendingState) isAcked(addr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.targets[addr]
	return ok && t.acked
}

func (p *noticePendingState) ack(addr string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.targets[addr]
	if !ok || t.acked {
		return
	}
	t.acked = true
	p.remaining--
	if p.remaining == 0 {
		select {
		case p.allAcked <- struct{}{}:
		default:
		}
	}
}

func (p *noticePendingState) result() NoticeResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := NoticeResult{Total: len(p.targets)}
	for addr, t := range p.targets {
		key := fmt.Sprintf("%s@%s", t.name, addr)
		if t.acked {
			res.Acked = append(res.Acked, key)
		} else {
			res.Failed = append(res.Failed, key)
		}
	}
	return res
}

// OnLineTable 返回在线客户端快照（键为 name@addr，PLAN.md C 在线表修正）。
func (s *Servers) OnLineTable() map[string]*ClientConnInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]*ClientConnInfo, len(s.sessions))
	for _, ss := range s.sessions {
		out[fmt.Sprintf("%s@%s", ss.name, ss.addr)] = &ClientConnInfo{
			Name:     ss.name,
			Online:   true,
			IP:       ss.udpAddr.IP.String(),
			Addr:     ss.addr,
			LastTime: ss.lastSeenTime().Unix(),
		}
	}
	return out
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("beacon-tower: 读取随机源失败: %w", err)
	}
	return b, nil
}

func cloneUDPAddr(a *net.UDPAddr) *net.UDPAddr {
	if a == nil {
		return nil
	}
	return &net.UDPAddr{IP: append(net.IP(nil), a.IP...), Port: a.Port, Zone: a.Zone}
}
