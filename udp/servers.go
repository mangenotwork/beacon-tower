package udp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Servers 是 UDP 服务端实例。
//
// 与 v0.0.3 的关键区别（PLAN.md C1/C3/C4/C6/C8/C9/C10/C12）：
//   - 所有连接/在线状态都在实例内，由 RWMutex 保护，没有包级全局 map；
//   - 收包由固定 worker pool 处理（带队列上限与丢弃计数），不再每包一个 goroutine；
//   - Start/Wait/Stop 生命周期可嵌入宿主程序，不再接管信号、不再 os.Exit；
//   - 线格式 v2：msgID/分片信息在包头，负载按 maxMessage 自动分片发送，
//     接收端按 msgID 重组（REL-05/REL-06）；
//   - Notice 按 msgID 逐目标确认，支持部分成功、并发扇出，无 goroutine 泄漏。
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
	gets    map[uint64]*serverGetPending
	notices map[uint64]*noticePendingState

	// dedups 按客户端名称维护 msgID 去重集合：断线重连（新 session）后仍能识别重复投递。
	dedupMu sync.Mutex
	dedups  map[string]*dedupSet

	// 可观测性（OBS-01/02）：事件 Hook 与 RTT 近似分位。
	events eventEmitter
	rtt    rttTracker

	// 安全（SEC-02/06/07/08/09）：凭据可轮换；ACL/限速在构造时解析。
	secretMu        sync.RWMutex
	secretCur       string
	secretPrev      string
	secretPrevUntil time.Time
	connectCodeCur  string
	acl             *aclRules
	nameAllow       map[string]struct{}
	nameDeny        map[string]struct{}
	limiter         *rateLimiter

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

// sealMessage 用会话密钥封一个消息分片，返回同时使用的 counter（供轨迹/观测）。
// 发送计数器在会话内单调递增（重放防护的另一半）。
func (b *baseSession) sealMessage(cmd commandCode, name string, msgID uint64,
	fragIndex, fragTotal uint16, payload []byte, maxDatagram int) ([]byte, uint32, error) {
	b.mu.Lock()
	b.sendCounter++
	counter := b.sendCounter
	key := b.key
	b.mu.Unlock()
	wire, err := sealPacket(key, wireMeta{
		Command:   cmd,
		Name:      name,
		Counter:   counter,
		MsgID:     msgID,
		FragIndex: fragIndex,
		FragTotal: fragTotal,
	}, payload, maxDatagram)
	return wire, counter, err
}

// sealBootstrapMessage 封一个握手包（bootstrap 密钥、counter 0、msgID 0、不分片）。
func sealBootstrapMessage(key wireKey, cmd commandCode, name string, payload []byte, maxDatagram int) ([]byte, error) {
	return sealPacket(key, wireMeta{
		Command:   cmd,
		Name:      name,
		MsgID:     0,
		FragIndex: 0,
		FragTotal: 1,
		Bootstrap: true,
	}, payload, maxDatagram)
}

type serverSession struct {
	*baseSession

	addr     string
	udpAddr  *net.UDPAddr
	name     string
	lastSeen int64 // UnixNano，原子读写
	asm      *assembler
}

func newServerSession(addr *net.UDPAddr, name string, key wireKey, asmCfg assemblyConfig) *serverSession {
	ss := &serverSession{
		baseSession: newBaseSession(key),
		addr:        addr.String(),
		udpAddr:     cloneUDPAddr(addr),
		name:        name,
		asm:         newAssembler(asmCfg),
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
	if cfg.usingInsecureDefaults() && !cfg.allowInsecureDefaults {
		return nil, ErrInsecureDefaults
	}
	ids, err := newIDGenerator(cfg.idNode)
	if err != nil {
		return nil, err
	}
	logger := cfg.logger
	if logger == nil {
		logger = defaultLogger()
	}
	acl, err := newACLRules(cfg.ipAllowList, cfg.ipDenyList)
	if err != nil {
		return nil, err
	}
	var limiter *rateLimiter
	if cfg.rateLimitPerSecond > 0 {
		limiter, err = newRateLimiter(rateLimiterConfig{
			PerSecond: cfg.rateLimitPerSecond,
			Burst:     cfg.rateLimitBurst,
			IdleTTL:   cfg.rateLimitIdleTTL,
		})
		if err != nil {
			return nil, err
		}
	}
	nameAllow := make(map[string]struct{}, len(cfg.nameAllowList))
	for _, n := range cfg.nameAllowList {
		nameAllow[n] = struct{}{}
	}
	nameDeny := make(map[string]struct{}, len(cfg.nameDenyList))
	for _, n := range cfg.nameDenyList {
		nameDeny[n] = struct{}{}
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
		gets:       make(map[uint64]*serverGetPending),
		notices:    make(map[uint64]*noticePendingState),
		dedups:     make(map[string]*dedupSet),
		stopCh:     make(chan struct{}),

		secretCur:      cfg.secret,
		connectCodeCur: cfg.connectCode,
		acl:            acl,
		nameAllow:      nameAllow,
		nameDeny:       nameDeny,
		limiter:        limiter,
	}
	s.jobCh = make(chan *serverJob, cfg.queueDepth)
	s.bufPool.New = func() interface{} { return make([]byte, cfg.maxDatagram) }

	udpAddr := &net.UDPAddr{IP: net.ParseIP(addr), Port: port}
	s.conn, err = net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, fmt.Errorf("beacon-tower: 监听 %s:%d 失败: %w", addr, port, err)
	}

	if cfg.usingInsecureDefaults() {
		logger.Warnf("使用默认连接码/密钥（已显式允许，不安全），生产环境请通过 WithConnectCode / WithSecret 配置；日志不会打印凭据")
	}
	logger.Infof("服务端已监听 %s（name=%q, workers=%d, maxDatagram=%d, maxMessage=%d, chunk=%d, acl=%v, rateLimit=%.1f/s）",
		s.conn.LocalAddr().String(), cfg.name, cfg.workers, cfg.maxDatagram, cfg.maxMessage, cfg.chunkSize,
		cfg.ipAllowList != nil || cfg.ipDenyList != nil, cfg.rateLimitPerSecond)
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

	logWithFields(s.log, LogLevelInfo, "服务端生效配置", map[string]string{
		"config": redactedConfigSummary(s.cfg, true),
	})
	if s.cfg.packetTrace {
		logWithFields(s.log, LogLevelInfo, "数据报轨迹已开启（debug 级别输出，脱敏）", nil)
	}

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

// WaitContext 带取消的 Wait：ctx 取消时返回 ctx.Err()，实例仍在后台继续停止流程。
func (s *Servers) WaitContext(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		s.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop 优雅停止：唤醒阻塞中的 Get/Notice、关闭 socket、停止 worker 与时间轮。幂等。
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

// StopContext 带超时/取消的 Stop：ctx 到期返回 ctx.Err()，实例仍会在后台完成停止。
func (s *Servers) StopContext(ctx context.Context) error {
	done := make(chan error, 1)
	go func() { done <- s.Stop() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats 返回实例统计快照（OBS-01）。
func (s *Servers) Stats() Stats {
	st := s.ctr.snapshot()
	s.mu.RLock()
	st.OnlineClients = len(s.sessions)
	s.mu.RUnlock()
	st.RTT = s.rtt.snapshot()
	return st
}

// OnEvent 注册事件 Hook（OBS-02）：覆盖旧 Hook；回调同步执行且会被 recover，不能阻塞。
func (s *Servers) OnEvent(fn func(Event)) { s.events.set(fn) }

// ClearEventHook 注销事件 Hook。
func (s *Servers) ClearEventHook() { s.events.clear() }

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

// RemovePutHandleFunc 注销 Put 处理器（DX-03：注册可注销）；不存在返回 ErrNotFound。
func (s *Servers) RemovePutHandleFunc(label string) error {
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if _, ok := s.putHandles[label]; !ok {
		return fmt.Errorf("%w: put label %q", ErrNotFound, label)
	}
	delete(s.putHandles, label)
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

// RemoveGetHandleFunc 注销 Get 处理器；不存在返回 ErrNotFound。
func (s *Servers) RemoveGetHandleFunc(label string) error {
	s.handleMu.Lock()
	defer s.handleMu.Unlock()
	if _, ok := s.getHandles[label]; !ok {
		return fmt.Errorf("%w: get label %q", ErrNotFound, label)
	}
	delete(s.getHandles, label)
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
		s.ctr.addBytesReceived(n)
		job := &serverJob{buf: buf, n: n, addr: cloneUDPAddr(addr)}
		// PERF-01：队列满时按配置丢弃（默认）或阻塞（强背压）。
		if s.cfg.queueFullPolicy == QueueFullBlock {
			select {
			case s.jobCh <- job:
				buf = s.bufPool.Get().([]byte)
			case <-s.stopCh:
				s.bufPool.Put(buf)
				return
			}
			continue
		}
		select {
		case s.jobCh <- job:
			buf = s.bufPool.Get().([]byte)
		default:
			s.ctr.addDropped()
			s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "queue full"})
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
		case now := <-ticker.C:
			s.expireSessions(now)
		}
	}
}

func (s *Servers) expireSessions(now time.Time) {
	if s.limiter != nil {
		s.limiter.prune(now)
	}
	cutoff := now.Add(-s.cfg.onlineTimeout)
	type expired struct{ name, addr string }
	var expiredList []expired
	s.mu.Lock()
	for addr, ss := range s.sessions {
		ss.asm.prune(now)
		if ss.lastSeenTime().Before(cutoff) {
			s.removeSessionLocked(addr, ss)
			expiredList = append(expiredList, expired{name: ss.name, addr: addr})
		}
	}
	s.mu.Unlock()
	for _, e := range expiredList {
		s.log.Debugf("客户端超时离线: name=%q addr=%s", e.name, e.addr)
		s.events.emit(Event{Type: EventDisconnect, Name: e.name, Addr: e.addr, Reason: "online timeout"})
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

func (s *Servers) assemblyConfig() assemblyConfig {
	return assemblyConfig{
		Timeout:      s.cfg.reassemblyTimeout,
		MaxStates:    s.cfg.maxAssemblies,
		MaxBytes:     int64(s.cfg.maxMessage) * 2,
		MaxFragments: s.cfg.maxFragments,
	}
}

// handleJob 解码并分发一个数据报。所有共享状态访问都在锁/原子操作内。
func (s *Servers) handleJob(job *serverJob) {
	// SEC-07：每 IP 限速（默认关闭）+ SEC-08：IP 黑白名单（在解密前即可拒绝）。
	if s.limiter != nil && !s.limiter.allow(job.addr.IP.String(), time.Now()) {
		s.ctr.addRateLimited()
		s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "rate limited"})
		return
	}
	if s.acl != nil && !s.acl.allowIP(job.addr.IP) {
		s.ctr.addAuthFail()
		s.events.emit(Event{Type: EventAuthFailure, Addr: job.addr.String(), Reason: "ip acl denied"})
		return
	}

	cmd, bootstrap, err := peekWireHeader(job.buf, job.n)
	if err != nil {
		s.ctr.addError()
		s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bad header: " + err.Error()})
		return
	}
	if bootstrap {
		if cmd != commandConnect {
			s.ctr.addError()
			s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bootstrap non-connect"})
			return
		}
		s.handleConnect(job, cmd)
		return
	}

	ss := s.sessionOf(job.addr.String())
	if ss == nil {
		s.ctr.addAuthFail()
		s.events.emit(Event{Type: EventAuthFailure, Addr: job.addr.String(), Reason: "no session"})
		return
	}
	pkt, err := openPacket(ss.key, false, job.buf[:job.n], job.n)
	if err != nil {
		if errors.Is(err, ErrAuthFailed) {
			s.ctr.addAuthFail()
			s.events.emit(Event{Type: EventAuthFailure, Name: ss.name, Addr: ss.addr, Reason: "aead verification"})
		} else {
			s.ctr.addError()
		}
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
	if pkt.Name != ss.name {
		s.ctr.addAuthFail()
		s.events.emit(Event{Type: EventAuthFailure, Name: pkt.Name, Addr: ss.addr, Reason: "name mismatch"})
		return
	}
	ss.touch()
	if s.cfg.packetTrace {
		tracePacketRx(s.log, "server", pkt, job.n)
	}

	if pkt.FragTotal > 1 {
		// 已处理过该消息的重复分片（ACK 丢失后的整条重传）：直接补 ACK，不再重组。
		if pkt.Command == commandPut && s.dedupHas(ss.name, int64(pkt.MsgID)) {
			s.replyCode(ss, commandPut, pkt.MsgID, stateCodeOK)
			return
		}
		complete, assembled, aerr := ss.asm.add(pkt.MsgID, pkt.FragIndex, pkt.FragTotal, pkt.Data, time.Now())
		if aerr != nil {
			s.ctr.addError()
			s.log.Debugf("分片重组失败: name=%q msgID=%d err=%v", ss.name, pkt.MsgID, aerr)
			return
		}
		if !complete {
			return
		}
		pkt.Data = assembled
	}

	switch pkt.Command {
	case commandHeartbeat:
		s.handleHeartbeat(ss, pkt.MsgID)
	case commandPing:
		s.handlePing(ss, pkt.MsgID)
	case commandPut:
		s.handlePut(ss, pkt.MsgID, pkt.Data, job.n)
	case commandGet:
		s.handleGetRequest(ss, pkt.MsgID, pkt.Data)
	case commandReply:
		s.handleReply(ss, job.addr, pkt.MsgID, pkt.Data)
	default:
		s.ctr.addUnknownCommand()
		s.events.emit(Event{Type: EventDrop, Name: ss.name, Addr: ss.addr,
			Reason: "unknown command: " + pkt.Command.String()})
	}
}

func (s *Servers) handleConnect(job *serverJob, cmd commandCode) {
	now := time.Now()

	// SEC-02/09：先尝试当前密钥，再尝试宽限期内的旧密钥；用能成功解密的 PSK 派生会话密钥。
	var (
		pkt     wirePacket
		bootKey wireKey
		secret  string
		matched bool
	)
	for _, candidate := range s.secretCandidates(now) {
		k := bootstrapKeyFromSecret(candidate)
		p, err := openPacket(k, true, job.buf[:job.n], job.n)
		if err != nil {
			continue
		}
		pkt, bootKey, secret, matched = p, k, candidate, true
		break
	}
	if !matched || pkt.Command != cmd {
		s.ctr.addAuthFail()
		s.events.emit(Event{Type: EventAuthFailure, Addr: job.addr.String(), Reason: "bootstrap decrypt"})
		return
	}
	if s.cfg.packetTrace {
		tracePacketRx(s.log, "server", pkt, job.n)
	}

	// SEC-03/06：连接码与客户端 nonce 都在 AEAD 内；服务端回显 nonce 供客户端校验。
	var req connectRequestPayload
	if err := decodePayload(pkt.Data, s.cfg.compression, &req); err != nil {
		s.ctr.addError()
		s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bad connect payload"})
		return
	}
	name := pkt.Name
	if name == "" || len(req.ClientNonce) < 8 || len(req.ClientNonce) > 64 {
		s.ctr.addError()
		s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "bad name/nonce"})
		return
	}
	code := s.currentConnectCode()
	if subtle.ConstantTimeCompare([]byte(req.Code), []byte(code)) != 1 {
		s.ctr.addAuthFail()
		s.events.emit(Event{Type: EventAuthFailure, Name: name, Addr: job.addr.String(), Reason: "connect code mismatch"})
		return
	}
	if !s.nameAllowed(name) {
		s.ctr.addAuthFail()
		s.log.Debugf("客户端名称被准入名单拒绝: name=%q addr=%s", name, job.addr)
		s.events.emit(Event{Type: EventAuthFailure, Name: name, Addr: job.addr.String(), Reason: "name acl denied"})
		return
	}

	serverSalt, err := randomBytes(wireSaltSize)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("生成会话盐失败: %v", err)
		return
	}
	key, err := sessionKeyFromSecret(secret, serverSalt)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("派生会话密钥失败: %v", err)
		return
	}

	ss := newServerSession(job.addr, name, key, s.assemblyConfig())
	var replaced *serverSession
	s.mu.Lock()
	if old, ok := s.sessions[ss.addr]; ok {
		s.removeSessionLocked(ss.addr, old)
		replaced = old
	}
	s.sessions[ss.addr] = ss
	if byName, ok := s.names[name]; ok {
		byName[ss.addr] = ss
	} else {
		s.names[name] = map[string]*serverSession{ss.addr: ss}
	}
	s.mu.Unlock()

	if replaced != nil {
		// 同一地址重连：旧会话被替换，等价于一次断开（OBS-02）。
		s.events.emit(Event{Type: EventDisconnect, Name: replaced.name, Addr: replaced.addr, Reason: "replaced by new session"})
	}

	s.log.Debugf("客户端握手成功: name=%q addr=%s", name, ss.addr)
	logWithFields(s.log, LogLevelInfo, "session established", map[string]string{
		"role": "server", "name": name, "addr": ss.addr,
	})
	s.events.emit(Event{Type: EventConnect, Name: name, Addr: ss.addr})

	payload, err := encodePayload(connectReplyPayload{
		ClientNonce: req.ClientNonce,
		SessionSalt: serverSalt,
		ServerName:  s.cfg.name,
	}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("编码连接应答失败: %v", err)
		return
	}
	wire, err := sealBootstrapMessage(bootKey, commandReply, s.cfg.name, payload, s.cfg.maxDatagram)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("封连接应答失败: %v", err)
		return
	}
	// SEC-07 防放大：握手应答不应显著大于握手请求（正常比例约 1~2 倍）。
	if len(wire) > 4*job.n {
		s.ctr.addError()
		s.log.Debugf("丢弃异常放大的握手应答: reply=%d request=%d", len(wire), job.n)
		s.events.emit(Event{Type: EventDrop, Addr: job.addr.String(), Reason: "amplification guard"})
		return
	}
	if _, err := s.conn.WriteToUDP(wire, job.addr); err != nil {
		s.ctr.addError()
		s.log.Errorf("发送连接应答失败: %v", err)
		return
	}
	s.ctr.addSent()
}

// secretCandidates 返回可接受的 PSK 候选（当前密钥，以及宽限期内的旧密钥）。
func (s *Servers) secretCandidates(now time.Time) []string {
	s.secretMu.RLock()
	defer s.secretMu.RUnlock()
	out := []string{s.secretCur}
	if s.secretPrev != "" && !now.After(s.secretPrevUntil) {
		out = append(out, s.secretPrev)
	}
	return out
}

func (s *Servers) currentConnectCode() string {
	s.secretMu.RLock()
	defer s.secretMu.RUnlock()
	return s.connectCodeCur
}

func (s *Servers) nameAllowed(name string) bool {
	if _, denied := s.nameDeny[name]; denied {
		return false
	}
	if len(s.nameAllow) > 0 {
		if _, ok := s.nameAllow[name]; !ok {
			return false
		}
	}
	return true
}

// RotateSecret 轮换服务端预共享密钥（SEC-09）：新握手使用新密钥；旧密钥在 grace 内仍可握手
// （用于客户端分批升级），grace<=0 表示立即停用旧密钥。已建立的会话不受影响，按 onlineTimeout 自然过期。
func (s *Servers) RotateSecret(secret string, grace time.Duration) error {
	if len(secret) < minSecretLen {
		return fmt.Errorf("%w: secret 至少 %d 字节", ErrInvalidSecret, minSecretLen)
	}
	if grace < 0 {
		grace = 0
	}
	s.secretMu.Lock()
	old := s.secretCur
	s.secretPrev = old
	if grace > 0 {
		s.secretPrevUntil = time.Now().Add(grace)
	} else {
		s.secretPrevUntil = time.Time{}
	}
	s.secretCur = secret
	s.secretMu.Unlock()
	s.log.Infof("服务端密钥已轮换（旧密钥保留 %v；不会打印密钥内容）", grace)
	return nil
}

// RotateConnectCode 轮换连接码（SEC-09）：新握手使用新连接码，已建立会话不受影响。
func (s *Servers) RotateConnectCode(code string) error {
	if code == "" {
		return ErrInvalidConnectCode
	}
	s.secretMu.Lock()
	s.connectCodeCur = code
	s.secretMu.Unlock()
	s.log.Infof("服务端连接码已轮换（不会打印连接码内容）")
	return nil
}

func (s *Servers) dedupHas(name string, id int64) bool {
	s.dedupMu.Lock()
	d := s.dedups[name]
	if d == nil {
		d = newDedupSet(dedupWindowSize)
		s.dedups[name] = d
	}
	s.dedupMu.Unlock()
	return d.has(id)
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

func (s *Servers) handleHeartbeat(ss *serverSession, msgID uint64) {
	payload, err := encodePayload(replyPayload{Type: uint8(commandHeartbeat), StateCode: stateCodeOK}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		return
	}
	if err := s.writeMessage(ss, commandReply, msgID, payload); err != nil {
		s.ctr.addError()
		return
	}
	s.ctr.addGetSuccess()
}

// handlePing 立即回一个空应答，供客户端测量 RTT（DX-07）。
func (s *Servers) handlePing(ss *serverSession, msgID uint64) {
	payload, err := encodePayload(replyPayload{Type: uint8(commandPing), StateCode: stateCodeOK}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		return
	}
	if err := s.writeMessage(ss, commandReply, msgID, payload); err != nil {
		s.ctr.addError()
		return
	}
	s.ctr.addGetSuccess()
}

func (s *Servers) handlePut(ss *serverSession, msgID uint64, data []byte, packetSize int) {
	var req putPayload
	if err := decodePayload(data, s.cfg.compression, &req); err != nil {
		s.ctr.addError()
		s.replyCode(ss, commandPut, msgID, stateCodeBadReq)
		return
	}
	if req.Label == "" {
		s.ctr.addError()
		s.replyCode(ss, commandPut, msgID, stateCodeBadReq)
		return
	}

	if s.markSeen(ss.name, int64(msgID)) {
		// 重复投递（ACK 丢失后的重传）：不再执行业务处理器，只补发 ACK。
		s.replyCode(ss, commandPut, msgID, stateCodeOK)
		return
	}

	s.handleMu.RLock()
	fn, ok := s.putHandles[req.Label]
	s.handleMu.RUnlock()
	if !ok {
		s.log.Warnf("收到未注册的 put label=%q（客户端会按 badReq 丢弃该消息）", req.Label)
		s.ctr.addDropped()
		s.events.emit(Event{Type: EventDrop, Name: ss.name, Addr: ss.addr, Reason: "unregistered put label"})
		s.replyCode(ss, commandPut, msgID, stateCodeBadReq)
		return
	}

	info := &ClientInfo{
		Name:        ss.name,
		Addr:        ss.udpAddr,
		Interactive: time.Now().Unix(),
		PacketSize:  packetSize,
	}
	status := s.callPutHandler(fn, info, req.Body)
	s.replyCode(ss, commandPut, msgID, uint8(status))
}

// callPutHandler 执行业务处理器；返回 error 或 panic 都映射为 StatusHandlerError（DX-03）。
func (s *Servers) callPutHandler(fn ServersPutFunc, info *ClientInfo, body []byte) (status StatusCode) {
	defer func() {
		if r := recover(); r != nil {
			status = StatusHandlerError
			s.ctr.addError()
			s.log.Errorf("put handler panic: %v", r)
			s.events.emit(Event{Type: EventHandlerError, Name: info.Name, Addr: info.Addr.String(), Reason: "put handler panic"})
		}
	}()
	if err := fn(s, info, body); err != nil {
		s.ctr.addError()
		s.log.Warnf("put handler 返回错误（label/客户端见上下文）: %v", err)
		s.events.emit(Event{Type: EventHandlerError, Name: info.Name, Addr: info.Addr.String(), Reason: "put handler error"})
		return StatusHandlerError
	}
	return StatusOK
}

func (s *Servers) handleGetRequest(ss *serverSession, msgID uint64, data []byte) {
	s.ctr.addGetRequest()
	var req getPayload
	if err := decodePayload(data, s.cfg.compression, &req); err != nil {
		s.ctr.addError()
		s.replyCode(ss, commandGet, msgID, stateCodeBadReq)
		return
	}
	if req.Label == "" {
		s.ctr.addError()
		s.replyCode(ss, commandGet, msgID, stateCodeBadReq)
		return
	}

	s.handleMu.RLock()
	fn, ok := s.getHandles[req.Label]
	s.handleMu.RUnlock()
	if !ok {
		s.log.Warnf("收到未注册的 get label=%q", req.Label)
		s.ctr.addDropped()
		s.events.emit(Event{Type: EventDrop, Name: ss.name, Addr: ss.addr, Reason: "unregistered get label"})
		s.replyCode(ss, commandGet, msgID, stateCodeBadReq)
		return
	}

	resp := replyPayload{Type: uint8(commandGet), StateCode: stateCodeOK}
	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
				s.ctr.addError()
				s.log.Errorf("get handler panic: %v", r)
				s.events.emit(Event{Type: EventHandlerError, Name: ss.name, Addr: ss.addr, Reason: "get handler panic"})
			}
		}()
		resp.HandlerCode, resp.Data = fn(s, req.Param)
	}()
	if panicked {
		s.replyCode(ss, commandGet, msgID, stateCodeBadReq)
		return
	}
	payload, err := encodePayload(resp, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		s.log.Errorf("编码 get 应答失败: %v", err)
		return
	}
	if len(payload) > s.cfg.maxMessage {
		s.log.Warnf("get 应答超过 maxMessage（%d>%d），返回 badReq", len(payload), s.cfg.maxMessage)
		s.replyCode(ss, commandGet, msgID, stateCodeBadReq)
		return
	}
	if err := s.writeMessage(ss, commandReply, msgID, payload); err != nil {
		s.ctr.addError()
		return
	}
	s.ctr.addGetSuccess()
}

func (s *Servers) handleReply(ss *serverSession, addr *net.UDPAddr, msgID uint64, data []byte) {
	var rep replyPayload
	if err := decodePayload(data, s.cfg.compression, &rep); err != nil {
		s.ctr.addError()
		return
	}
	switch commandCode(rep.Type) {
	case commandGet:
		s.reqMu.Lock()
		pending, ok := s.gets[msgID]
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
		notice, ok := s.notices[msgID]
		s.reqMu.Unlock()
		if !ok {
			return
		}
		notice.ack(addr.String())
		s.ctr.addNoticeAcked()
	default:
		s.ctr.addError()
	}
}

func (s *Servers) replyCode(ss *serverSession, cmd commandCode, msgID uint64, state uint8) {
	payload, err := encodePayload(replyPayload{Type: uint8(cmd), StateCode: state}, s.cfg.compression)
	if err != nil {
		s.ctr.addError()
		return
	}
	if err := s.writeMessage(ss, commandReply, msgID, payload); err != nil {
		s.ctr.addError()
		return
	}
	s.ctr.addGetSuccess()
}

// writeMessage 把一个完整消息按 chunkSize 分片、逐片 AEAD 封装并发送。
// 单条消息超过 maxMessage 或分片数超过 maxFragments 时返回 ErrMessageTooLarge。
func (s *Servers) writeMessage(ss *serverSession, cmd commandCode, msgID uint64, payload []byte) error {
	if len(payload) > s.cfg.maxMessage {
		return fmt.Errorf("%w: %d > %d", ErrMessageTooLarge, len(payload), s.cfg.maxMessage)
	}
	chunks := splitMessageSlices(payload, s.cfg.chunkSize)
	if len(chunks) > s.cfg.maxFragments {
		return fmt.Errorf("%w: 分片数 %d 超过上限 %d", ErrMessageTooLarge, len(chunks), s.cfg.maxFragments)
	}
	total := uint16(len(chunks))
	for i, chunk := range chunks {
		wire, counter, err := ss.sealMessage(cmd, s.cfg.name, msgID, uint16(i), total, chunk, s.cfg.maxDatagram)
		if err != nil {
			return fmt.Errorf("封会话包失败: %w", err)
		}
		if _, err := s.conn.WriteToUDP(wire, ss.udpAddr); err != nil {
			return fmt.Errorf("发送会话包失败: %w", err)
		}
		s.ctr.addSent()
		s.ctr.addBytesSent(len(wire))
		if s.cfg.packetTrace {
			tracePacketTx(s.log, "server", wireMeta{
				Command: cmd, Name: s.cfg.name, MsgID: msgID,
				FragIndex: uint16(i), FragTotal: total, Counter: counter,
			}, len(wire))
		}
	}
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
	return s.getWithContext(context.Background(), timeout, label, name, ip, param)
}

// GetContext 带 context 地向指定 name 客户端请求（DX-02）：ctx 取消/超时返回 ctx.Err()。
func (s *Servers) GetContext(ctx context.Context, label, name string, param []byte) ([]byte, error) {
	return s.getWithContext(ctx, s.cfg.getTimeout, label, name, "", param)
}

// GetAtIPContext 带 context 地向指定 name + ip 客户端请求。
func (s *Servers) GetAtIPContext(ctx context.Context, label, name, ip string, param []byte) ([]byte, error) {
	return s.getWithContext(ctx, s.cfg.getTimeout, label, name, ip, param)
}

func (s *Servers) getWithContext(ctx context.Context, timeout time.Duration, label, name, ip string, param []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targets := s.lookupSessions(name, ip)
	if len(targets) == 0 {
		return nil, fmt.Errorf("%w: name=%q ip=%q", ErrNotFound, name, ip)
	}
	return s.getFromSession(ctx, timeout, targets[0], label, param)
}

// GetFromClient 直接针对 Put 回调拿到的 ClientInfo 发起 Get（DX-07）。
func (s *Servers) GetFromClient(c *ClientInfo, label string, param []byte) ([]byte, error) {
	return s.GetFromClientTimeout(c, s.cfg.getTimeout, label, param)
}

// GetFromClientTimeout 是 GetFromClient 的显式超时版本。
func (s *Servers) GetFromClientTimeout(c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error) {
	return s.GetFromClientContext(context.Background(), c, timeout, label, param)
}

// GetFromClientContext 带 context 地直接针对 ClientInfo 发起 Get。
func (s *Servers) GetFromClientContext(ctx context.Context, c *ClientInfo, timeout time.Duration, label string, param []byte) ([]byte, error) {
	ss, err := s.sessionForClient(c)
	if err != nil {
		return nil, err
	}
	return s.getFromSession(ctx, timeout, ss, label, param)
}

// Set 直接向 Put 回调里的 ClientInfo 下发通知（DX-07：S 端收到 Put 可直接 Set）。
func (s *Servers) Set(c *ClientInfo, label string, data []byte, retry *NoticeRetry) (NoticeResult, error) {
	if label == "" {
		return NoticeResult{}, fmt.Errorf("%w: set label 不能为空", ErrInvalidArgument)
	}
	ss, err := s.sessionForClient(c)
	if err != nil {
		return NoticeResult{}, err
	}
	return s.noticeTargets([]*serverSession{ss}, label, data, retry)
}

func (s *Servers) sessionForClient(c *ClientInfo) (*serverSession, error) {
	if c == nil || c.Addr == nil {
		return nil, fmt.Errorf("%w: ClientInfo 为空", ErrInvalidArgument)
	}
	ss := s.sessionOf(c.Addr.String())
	if ss == nil || ss.name != c.Name {
		return nil, fmt.Errorf("%w: name=%q addr=%s", ErrNotFound, c.Name, c.Addr)
	}
	return ss, nil
}

func (s *Servers) getFromSession(ctx context.Context, timeout time.Duration, ss *serverSession, label string, param []byte) ([]byte, error) {
	if timeout <= 0 {
		timeout = s.cfg.getTimeout
	}
	if label == "" {
		return nil, fmt.Errorf("%w: get label 不能为空", ErrInvalidArgument)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-s.stopCh:
		return nil, ErrClosed
	default:
	}

	id := uint64(s.ids.nextID())
	payload, err := encodePayload(getPayload{Label: label, Param: param}, s.cfg.compression)
	if err != nil {
		return nil, err
	}
	if len(payload) > s.cfg.maxMessage {
		return nil, fmt.Errorf("%w: get 请求 %d > %d", ErrMessageTooLarge, len(payload), s.cfg.maxMessage)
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

	if err := s.writeMessage(ss, commandGet, id, payload); err != nil {
		return nil, err
	}
	start := time.Now()
	s.ctr.addGetRequest()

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
		s.ctr.addGetSuccess()
		s.rtt.observe(time.Since(start))
		return r.data, nil
	case <-timer.C:
		s.ctr.addGetTimeout()
		return nil, fmt.Errorf("%w: Get label=%q name=%q", ErrTimeout, label, ss.name)
	case <-ctx.Done():
		return nil, ctx.Err()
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

	id := uint64(s.ids.nextID())
	payload, err := encodePayload(noticePayload{Label: label, Data: data}, s.cfg.compression)
	if err != nil {
		return NoticeResult{}, err
	}
	if len(payload) > s.cfg.maxMessage {
		return NoticeResult{}, fmt.Errorf("%w: notice 内容 %d > %d", ErrMessageTooLarge, len(payload), s.cfg.maxMessage)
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

	// PERF-03：广播扇出用有限 worker 池并发写，避免逐个串行拖慢多节点下发；
	// 重试轮次同样走该路径，不产生 per-message 常驻 goroutine。
	const noticeFanout = 8
	send := func() {
		jobs := make(chan *serverSession)
		var wg sync.WaitGroup
		workers := noticeFanout
		if len(targets) < workers {
			workers = len(targets)
		}
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ss := range jobs {
					if pending.isAcked(ss.addr) {
						continue
					}
					if err := s.writeMessage(ss, commandNotice, id, payload); err != nil {
						s.ctr.addError()
						s.log.Debugf("notice 下发失败: name=%q addr=%s err=%v", ss.name, ss.addr, err)
					} else {
						s.ctr.addNoticeSent()
					}
				}
			}()
		}
		for _, ss := range targets {
			jobs <- ss
		}
		close(jobs)
		wg.Wait()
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
					s.ctr.addNoticeFailed(len(res.Failed))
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
