package udp

// 边界测试（task-16）：补 wire.go 与 netguard.go 的边界/防御分支。
//
// 本文件只新增测试，复用同目录既有测试的辅助函数（testWireSessionKey /
// testWireBootstrapKey / mustSealWire / cloneWireBytes / netguardTestNow /
// mustNewLimiter），不修改任何源码或既有测试。
//
// 约定：所有错误路径都断言精确 sentinel（errors.Is），而不是只判断 err != nil。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"
)

// wireEdgeDatagram 构造「包头 + 负载」的原始数据报，flags 字节由调用方完全控制。
//
// wireHeaderFor 只按 meta.Bootstrap / meta.FragTotal 置位，无法表达保留位、
// 非法组合或 flags 与字段矛盾的场景，因此这里直接覆盖 flags；payloadLen 字段
// 仍按 len(payload) 写入（构造 payloadLen 不匹配用例时再单独改）。
func wireEdgeDatagram(meta wireMeta, payload []byte, flags byte) []byte {
	header := wireHeaderFor(meta, len(payload))
	header[4] = flags
	return append(header, payload...)
}

// wireEdgeRequireErr 断言 err 命中精确 sentinel。
func wireEdgeRequireErr(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error = %v, want errors.Is(..., %v)", err, want)
	}
}

// -----------------------------------------------------------------------------
// wire.go：sealPacket / peekWireHeader / openPacket 边界
// -----------------------------------------------------------------------------

// TestWireEdge_SealSentinelErrors 覆盖 wireMeta.validate 的全部拒绝分支，
// 并区分 ErrInvalidArgument（参数语义非法）与 ErrMalformedPacket（bootstrap 头
// 字段非法）。
func TestWireEdge_SealSentinelErrors(t *testing.T) {
	sessionKey := testWireSessionKey(t)
	bootstrapKey := testWireBootstrapKey()

	cases := []struct {
		name string
		key  wireKey
		meta wireMeta
		want error
	}{
		{
			"name 恰好 8 字节超限",
			sessionKey,
			wireMeta{Command: commandPut, Name: "abcdefgh", Counter: 1, MsgID: 1, FragTotal: 1},
			ErrInvalidArgument,
		},
		{
			"name 多字节超限",
			sessionKey,
			wireMeta{Command: commandPut, Name: "节点名称超限", Counter: 1, MsgID: 1, FragTotal: 1},
			ErrInvalidArgument,
		},
		{
			"fragTotal 为 0",
			sessionKey,
			wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1},
			ErrInvalidArgument,
		},
		{
			"fragIndex 等于 fragTotal",
			sessionKey,
			wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragIndex: 2, FragTotal: 2},
			ErrInvalidArgument,
		},
		{
			"bootstrap counter 非 0",
			bootstrapKey,
			wireMeta{Command: commandConnect, Name: "node1", Counter: 1, FragTotal: 1, Bootstrap: true},
			ErrMalformedPacket,
		},
		{
			"bootstrap msgID 非 0",
			bootstrapKey,
			wireMeta{Command: commandConnect, Name: "node1", MsgID: 5, FragTotal: 1, Bootstrap: true},
			ErrMalformedPacket,
		},
		{
			"bootstrap 不允许分片",
			bootstrapKey,
			wireMeta{Command: commandConnect, Name: "node1", FragIndex: 1, FragTotal: 2, Bootstrap: true},
			ErrMalformedPacket,
		},
		{
			"session counter 为 0",
			sessionKey,
			wireMeta{Command: commandPut, Name: "node1", MsgID: 1, FragTotal: 1},
			ErrMalformedPacket,
		},
		{
			"session msgID 为 0",
			sessionKey,
			wireMeta{Command: commandPut, Name: "node1", Counter: 1, FragTotal: 1},
			ErrMalformedPacket,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			_, err := sealPacket(tc.key, tc.meta, nil, defaultMaxDatagram)
			wireEdgeRequireErr(t, err, tc.want)
		})
	}
}

// TestWireEdge_SealSizeBoundaries 覆盖「恰好放下 / 差 1 字节 / 超 1 字节」、
// maxDatagram 极值（0 与负值），以及包头 payloadLen 为 uint16 的 0xFFFF 容量上限。
func TestWireEdge_SealSizeBoundaries(t *testing.T) {
	sessionKey := testWireSessionKey(t)
	bootstrapKey := testWireBootstrapKey()
	session := wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragTotal: 1}
	bootstrap := wireMeta{Command: commandConnect, Name: "node1", FragTotal: 1, Bootstrap: true}

	// 会话空负载数据报恰好 30 + 16 = 46 字节：maxDatagram 差 1 拒发，相等可封可解。
	const sessionEmptyLen = wireHeaderSize + wireTagSize
	if _, err := sealPacket(sessionKey, session, nil, sessionEmptyLen-1); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("maxDatagram=%d: error = %v, want ErrPacketTooLarge", sessionEmptyLen-1, err)
	}
	sealed, err := sealPacket(sessionKey, session, nil, sessionEmptyLen)
	if err != nil {
		t.Fatalf("恰好放下的最小包应可封包: %v", err)
	}
	if len(sealed) != sessionEmptyLen {
		t.Fatalf("最小会话包长度 = %d, want %d", len(sealed), sessionEmptyLen)
	}
	if _, err := openPacket(sessionKey, false, sealed, len(sealed)); err != nil {
		t.Fatalf("最小会话包应可解包: %v", err)
	}

	// maxDatagram 为 0 / 负值：meta 合法也必须返回 ErrPacketTooLarge。
	for _, maxDatagram := range []int{0, -1} {
		if _, err := sealPacket(sessionKey, session, nil, maxDatagram); !errors.Is(err, ErrPacketTooLarge) {
			t.Fatalf("maxDatagram=%d: error = %v, want ErrPacketTooLarge", maxDatagram, err)
		}
	}

	// bootstrap 空负载含 8 字节随机盐：30 + 8 + 16 = 54 字节。
	const bootstrapEmptyLen = wireHeaderSize + wireSaltSize + wireTagSize
	if _, err := sealPacket(bootstrapKey, bootstrap, nil, bootstrapEmptyLen-1); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("maxDatagram=%d: error = %v, want ErrPacketTooLarge", bootstrapEmptyLen-1, err)
	}
	sealedBootstrap, err := sealPacket(bootstrapKey, bootstrap, nil, bootstrapEmptyLen)
	if err != nil {
		t.Fatalf("最小 bootstrap 包应可封包: %v", err)
	}
	if len(sealedBootstrap) != bootstrapEmptyLen {
		t.Fatalf("最小 bootstrap 包长度 = %d, want %d", len(sealedBootstrap), bootstrapEmptyLen)
	}
	if _, err := openPacket(bootstrapKey, true, sealedBootstrap, len(sealedBootstrap)); err != nil {
		t.Fatalf("最小 bootstrap 包应可解包: %v", err)
	}

	// 包头 payloadLen 字段是 uint16：总长 0xFFFF 恰好可封可解，多 1 字节必须拒发
	// （即使 maxDatagram 放大到 70000，也由 0xFFFF 容量检查拒绝）。
	const headerFieldMax = 0xFFFF
	fill := headerFieldMax - wireHeaderSize - wireTagSize
	maxed, err := sealPacket(sessionKey, session, make([]byte, fill), headerFieldMax)
	if err != nil {
		t.Fatalf("总长 0xFFFF 应可封包: %v", err)
	}
	if len(maxed) != headerFieldMax {
		t.Fatalf("0xFFFF 数据报长度 = %d, want %d", len(maxed), headerFieldMax)
	}
	pkt, err := openPacket(sessionKey, false, maxed, len(maxed))
	if err != nil {
		t.Fatalf("0xFFFF 数据报应可解包: %v", err)
	}
	if len(pkt.Data) != fill {
		t.Fatalf("0xFFFF 数据报负载长度 = %d, want %d", len(pkt.Data), fill)
	}
	if _, err := sealPacket(sessionKey, session, make([]byte, fill+1), 70000); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("总长 0x10000 应 ErrPacketTooLarge，实际 %v", err)
	}
}

// TestWireEdge_PeekHeaderSentinels 覆盖 peekWireHeader 的长度越界、魔数、版本、
// 未定义 flags 位与 payloadLen 字段不匹配分支。
func TestWireEdge_PeekHeaderSentinels(t *testing.T) {
	sessionKey := testWireSessionKey(t)
	good := mustSealWire(t, sessionKey,
		wireMeta{Command: commandNotice, Name: "node2", Counter: 5, MsgID: 77, FragTotal: 1},
		[]byte("chunk"), defaultMaxDatagram)
	bootstrapKey := testWireBootstrapKey()
	goodBootstrap := mustSealWire(t, bootstrapKey,
		wireMeta{Command: commandConnect, Name: "node2", FragTotal: 1, Bootstrap: true},
		[]byte("code"), defaultMaxDatagram)

	// n 越界（n > len(data)）与 n 为负 / 过短：全部 ErrMalformedPacket。
	if _, _, err := peekWireHeader(good, len(good)+1); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("n=len+1: error = %v, want ErrMalformedPacket", err)
	}
	if _, _, err := peekWireHeader(good, -1); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("n=-1: error = %v, want ErrMalformedPacket", err)
	}
	if _, _, err := peekWireHeader(nil, 0); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("空 data: error = %v, want ErrMalformedPacket", err)
	}
	if _, _, err := peekWireHeader(good[:wireHeaderSize-1], wireHeaderSize-1); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("不足包头: error = %v, want ErrMalformedPacket", err)
	}

	// 魔数不是 wireMagic。
	badMagic := cloneWireBytes(good)
	binary.LittleEndian.PutUint16(badMagic[0:2], 0x0000)
	if _, _, err := peekWireHeader(badMagic, len(badMagic)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("bad magic: error = %v, want ErrMalformedPacket", err)
	}

	// 版本号 0 与 wireVersion+1 都是 ErrVersionMismatch。
	for _, ver := range []byte{0, wireVersion + 1} {
		badVersion := cloneWireBytes(good)
		badVersion[2] = ver
		if _, _, err := peekWireHeader(badVersion, len(badVersion)); !errors.Is(err, ErrVersionMismatch) {
			t.Fatalf("version=%d: error = %v, want ErrVersionMismatch", ver, err)
		}
	}

	// 未定义 flags 位（0x80 与 0x04 都超出 wireFlagMask）。
	for _, flags := range []byte{0x80, 0x04} {
		badFlags := cloneWireBytes(good)
		badFlags[4] |= flags
		if _, _, err := peekWireHeader(badFlags, len(badFlags)); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("flags|=%#x: error = %v, want ErrMalformedPacket", flags, err)
		}
	}

	// payloadLen 字段与实际长度不符（少 1 字节）。
	badLen := cloneWireBytes(good)
	binary.LittleEndian.PutUint16(badLen[16:18], uint16(len(good)-wireHeaderSize-1))
	if _, _, err := peekWireHeader(badLen, len(badLen)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("payloadLen 不匹配: error = %v, want ErrMalformedPacket", err)
	}

	// 合法 bootstrap 包：peek 只做明文校验，必须能识别 bootstrap 标志。
	cmd, isBootstrap, err := peekWireHeader(goodBootstrap, len(goodBootstrap))
	if err != nil {
		t.Fatalf("合法 bootstrap 包 peek: %v", err)
	}
	if !isBootstrap || cmd != commandConnect {
		t.Fatalf("bootstrap peek 结果 = (%v, %v), want (connect, true)", cmd, isBootstrap)
	}
}

// TestWireEdge_OpenBootstrapBoundaries 覆盖 bootstrap 负载过短、bootstrap 头字段
// 非法、bootstrap 标志不一致与 bootstrap AEAD 失败。
func TestWireEdge_OpenBootstrapBoundaries(t *testing.T) {
	bootstrapKey := testWireBootstrapKey()
	meta := wireMeta{Command: commandConnect, Name: "node1", FragTotal: 1}

	// 负载不足 8B 盐 + 16B tag：8B（只有盐）、23B（盐 + tag-1）、0B 全部过短。
	for _, payloadLen := range []int{0, wireSaltSize, wireSaltSize + wireTagSize - 1} {
		raw := wireEdgeDatagram(meta, make([]byte, payloadLen), wireFlagBootstrap)
		if _, err := openPacket(bootstrapKey, true, raw, len(raw)); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("payloadLen=%d: error = %v, want ErrMalformedPacket", payloadLen, err)
		}
	}

	// bootstrap 头字段必须全 0：counter / msgID 非 0 都是 ErrMalformedPacket。
	for _, tc := range []struct {
		name string
		meta wireMeta
	}{
		{"counter 非 0", wireMeta{Command: commandConnect, Name: "node1", Counter: 3, FragTotal: 1}},
		{"msgID 非 0", wireMeta{Command: commandConnect, Name: "node1", MsgID: 9, FragTotal: 1}},
	} {
		raw := wireEdgeDatagram(tc.meta, make([]byte, wireSaltSize+wireTagSize), wireFlagBootstrap)
		if _, err := openPacket(bootstrapKey, true, raw, len(raw)); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("%s: error = %v, want ErrMalformedPacket", tc.name, err)
		}
	}

	// 调用方声明的 bootstrap 与包头 bootstrap 标志不一致。
	raw := wireEdgeDatagram(meta, make([]byte, wireSaltSize+wireTagSize), wireFlagBootstrap)
	if _, err := openPacket(bootstrapKey, false, raw, len(raw)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("bootstrap 标志不一致: error = %v, want ErrMalformedPacket", err)
	}

	// 合法 bootstrap 包篡改包头后的随机盐：AAD 覆盖盐，AEAD 必须失败。
	good := mustSealWire(t, bootstrapKey,
		wireMeta{Command: commandConnect, Name: "node1", FragTotal: 1, Bootstrap: true},
		[]byte("code"), defaultMaxDatagram)
	tampered := cloneWireBytes(good)
	tampered[wireHeaderSize] ^= 0xff
	if _, err := openPacket(bootstrapKey, true, tampered, len(tampered)); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("篡改 bootstrap 盐: error = %v, want ErrAuthFailed", err)
	}
}

// TestWireEdge_OpenSessionBoundaries 覆盖 session 负载过短、fragTotal=0、
// fragIndex>=fragTotal、fragmented 标志矛盾、counter=0、msgID=0、版本不匹配、
// 未定义 flags 位与 payloadLen 字段不匹配。
func TestWireEdge_OpenSessionBoundaries(t *testing.T) {
	sessionKey := testWireSessionKey(t)
	valid := wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragTotal: 1}

	// 负载短于 16B tag（含 0 字节）。
	for _, payloadLen := range []int{0, 1, wireTagSize - 1} {
		raw := wireEdgeDatagram(valid, make([]byte, payloadLen), 0)
		if _, err := openPacket(sessionKey, false, raw, len(raw)); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("payloadLen=%d: error = %v, want ErrMalformedPacket", payloadLen, err)
		}
	}

	// fragTotal 为 0。
	zeroTotal := wireEdgeDatagram(
		wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1},
		make([]byte, wireTagSize), 0)
	if _, err := openPacket(sessionKey, false, zeroTotal, len(zeroTotal)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("fragTotal=0: error = %v, want ErrMalformedPacket", err)
	}

	// fragIndex >= fragTotal（1/1）。
	badIndex := wireEdgeDatagram(
		wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragIndex: 1, FragTotal: 1},
		make([]byte, wireTagSize), 0)
	if _, err := openPacket(sessionKey, false, badIndex, len(badIndex)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("fragIndex>=fragTotal: error = %v, want ErrMalformedPacket", err)
	}

	// fragTotal=2 但 flags 未置 fragmented 位：标志与字段矛盾。
	fragMismatch := wireEdgeDatagram(
		wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragTotal: 2},
		make([]byte, wireTagSize), 0)
	if _, err := openPacket(sessionKey, false, fragMismatch, len(fragMismatch)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("fragmented 标志矛盾: error = %v, want ErrMalformedPacket", err)
	}

	// counter=0 / msgID=0。
	zeroCounter := wireEdgeDatagram(
		wireMeta{Command: commandPut, Name: "node1", MsgID: 1, FragTotal: 1},
		make([]byte, wireTagSize), 0)
	if _, err := openPacket(sessionKey, false, zeroCounter, len(zeroCounter)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("counter=0: error = %v, want ErrMalformedPacket", err)
	}
	zeroMsgID := wireEdgeDatagram(
		wireMeta{Command: commandPut, Name: "node1", Counter: 1, FragTotal: 1},
		make([]byte, wireTagSize), 0)
	if _, err := openPacket(sessionKey, false, zeroMsgID, len(zeroMsgID)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("msgID=0: error = %v, want ErrMalformedPacket", err)
	}

	// 版本不匹配：ErrVersionMismatch（不是 ErrMalformedPacket）。
	raw := wireEdgeDatagram(valid, make([]byte, wireTagSize), 0)
	badVersion := cloneWireBytes(raw)
	badVersion[2] = wireVersion + 1
	if _, err := openPacket(sessionKey, false, badVersion, len(badVersion)); !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("版本不匹配: error = %v, want ErrVersionMismatch", err)
	}

	// 未定义 flags 位。
	badFlags := cloneWireBytes(raw)
	badFlags[4] = 0x80
	if _, err := openPacket(sessionKey, false, badFlags, len(badFlags)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("未定义 flags 位: error = %v, want ErrMalformedPacket", err)
	}

	// payloadLen 字段与实际长度不符。
	badLen := cloneWireBytes(raw)
	binary.LittleEndian.PutUint16(badLen[16:18], uint16(wireTagSize+1))
	if _, err := openPacket(sessionKey, false, badLen, len(badLen)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("payloadLen 不匹配: error = %v, want ErrMalformedPacket", err)
	}
}

// TestWireEdge_OpenLengthAndTrailingBytes 覆盖 openPacket 的 n 越界、n 过短，
// 以及「第 n 字节之后被忽略」的截断语义。
func TestWireEdge_OpenLengthAndTrailingBytes(t *testing.T) {
	sessionKey := testWireSessionKey(t)
	sealed := mustSealWire(t, sessionKey,
		wireMeta{Command: commandPut, Name: "node1", Counter: 4, MsgID: 44, FragTotal: 1},
		[]byte("tail"), defaultMaxDatagram)

	// n 为负 / 超过 data 长度：ErrInvalidArgument。
	if _, err := openPacket(sessionKey, false, sealed, -1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("n=-1: error = %v, want ErrInvalidArgument", err)
	}
	if _, err := openPacket(sessionKey, false, sealed, len(sealed)+1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("n=len+1: error = %v, want ErrInvalidArgument", err)
	}
	if _, err := openPacket(sessionKey, false, nil, 1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("nil data n=1: error = %v, want ErrInvalidArgument", err)
	}

	// n 小于包头长度：ErrMalformedPacket（含 n=0）。
	for _, n := range []int{0, 1, wireHeaderSize - 1} {
		if _, err := openPacket(sessionKey, false, sealed, n); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("n=%d: error = %v, want ErrMalformedPacket", n, err)
		}
	}

	// data 在第 n 字节之后的内容必须被忽略：尾部追加垃圾后仍按原长度解析成功。
	withTrailing := append(cloneWireBytes(sealed), 1, 2, 3, 4, 5)
	pkt, err := openPacket(sessionKey, false, withTrailing, len(sealed))
	if err != nil {
		t.Fatalf("尾部垃圾不应影响按原长度解包: %v", err)
	}
	if !bytes.Equal(pkt.Data, []byte("tail")) {
		t.Fatalf("负载 = %q, want %q", pkt.Data, "tail")
	}
	if pkt.Counter != 4 || pkt.MsgID != 44 {
		t.Fatalf("解包字段异常: counter=%d msgID=%d", pkt.Counter, pkt.MsgID)
	}
	// 若把 n 扩到包含垃圾，payloadLen 字段不匹配，必须拒绝。
	if _, err := openPacket(sessionKey, false, withTrailing, len(withTrailing)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("n 包含尾部垃圾: error = %v, want ErrMalformedPacket", err)
	}
}

// TestWireEdge_WireAEADConstruction 只断言 wireAEAD 的成功路径参数。
//
// wireAEAD 的两个错误分支（aes.NewCipher / cipher.NewGCM 失败）在本实现中不可达：
// wireKey.Key 固定为 [32]byte（AES-256 唯一合法长度），cipher.NewGCM 对任意
// 块密码也只做参数校验。因此不为这两条分支硬造输入（详见任务报告）。
func TestWireEdge_WireAEADConstruction(t *testing.T) {
	var zero wireKey // 32 字节全零密钥对 AES-256 同样合法
	aead, err := wireAEAD(zero)
	if err != nil {
		t.Fatalf("wireAEAD(零密钥): %v", err)
	}
	if got := aead.NonceSize(); got != wireNonceSize {
		t.Fatalf("NonceSize() = %d, want %d", got, wireNonceSize)
	}
	if got := aead.Overhead(); got != wireTagSize {
		t.Fatalf("Overhead() = %d, want %d", got, wireTagSize)
	}
	if _, err := wireAEAD(testWireBootstrapKey()); err != nil {
		t.Fatalf("wireAEAD(bootstrap 密钥): %v", err)
	}
}

// -----------------------------------------------------------------------------
// netguard.go：nil receiver 防御 / prune 边界 / 淘汰最久未访问 / 网段归一化
// -----------------------------------------------------------------------------

// TestNetguardEdge_NilReceiverGuards 断言源码已有的 nil receiver 防御：
// rateLimiter.allow/prune/size 与 aclRules.allowIP 都不得 panic，而是返回零值。
func TestNetguardEdge_NilReceiverGuards(t *testing.T) {
	var limiter *rateLimiter
	if limiter.allow("10.0.0.1", netguardTestNow) {
		t.Fatal("nil rateLimiter.allow = true, want false")
	}
	if got := limiter.prune(netguardTestNow); got != 0 {
		t.Fatalf("nil rateLimiter.prune = %d, want 0", got)
	}
	if got := limiter.size(); got != 0 {
		t.Fatalf("nil rateLimiter.size = %d, want 0", got)
	}

	var rules *aclRules
	if rules.allowIP(net.IPv4(10, 0, 0, 1)) {
		t.Fatal("nil aclRules.allowIP = true, want false")
	}
	if rules.allowIP(nil) {
		t.Fatal("nil aclRules.allowIP(nil) = true, want false")
	}
}

// TestNetguardEdge_PruneBoundary 覆盖空表 prune、IdleTTL 恰好边界（>= 语义）、
// now 回退不回收，以及刚访问过的活跃 key 不被回收。
func TestNetguardEdge_PruneBoundary(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Minute,
	})
	base := netguardTestNow

	// 空场景：size 与 prune 都返回 0。
	if got := limiter.size(); got != 0 {
		t.Fatalf("新限速器 size = %d, want 0", got)
	}
	if got := limiter.prune(base); got != 0 {
		t.Fatalf("空限速器 prune = %d, want 0", got)
	}

	if !limiter.allow("active", base) {
		t.Fatal("allow(active) = false, want true")
	}
	// 差 1ns 未到 IdleTTL：活跃 key 保留。
	if got := limiter.prune(base.Add(time.Minute - time.Nanosecond)); got != 0 {
		t.Fatalf("未到 IdleTTL 时 prune = %d, want 0", got)
	}
	if got := limiter.size(); got != 1 {
		t.Fatalf("未到 IdleTTL 时 size = %d, want 1", got)
	}
	// 恰好等于 IdleTTL：实现用 >=，必须回收。
	if got := limiter.prune(base.Add(time.Minute)); got != 1 {
		t.Fatalf("恰好 IdleTTL 时 prune = %d, want 1", got)
	}
	if got := limiter.size(); got != 0 {
		t.Fatalf("回收后 size = %d, want 0", got)
	}

	// now 回退（早于 last）时 now.Sub(last) 为负，不触发回收。
	limiter = mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Minute,
	})
	later := base.Add(2 * time.Minute)
	if !limiter.allow("k", later) {
		t.Fatal("allow(k) = false, want true")
	}
	if got := limiter.prune(base); got != 0 {
		t.Fatalf("now 回退时 prune = %d, want 0", got)
	}
	if got := limiter.size(); got != 1 {
		t.Fatalf("now 回退后 size = %d, want 1", got)
	}
	// 刚访问过的 key（now == last）同样不被回收。
	if got := limiter.prune(later); got != 0 {
		t.Fatalf("刚访问过的 key prune = %d, want 0", got)
	}
	if got := limiter.size(); got != 1 {
		t.Fatalf("活跃 key 被误回收: size = %d, want 1", got)
	}
}

// TestNetguardEdge_EvictOldestBoundaries 覆盖 evictOldestLocked 的
// 「key 数不超过 keep」提前返回、按 last 升序淘汰（含 last 不同的排序比较）、
// keep=0 清空以及 except key 不被淘汰。
//
// 测试单 goroutine 持锁语义由调用方保证，这里直接串行调用（无并发）。
func TestNetguardEdge_EvictOldestBoundaries(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     4,
		IdleTTL:   time.Hour,
	})

	// key 数 <= keep：直接返回 0。
	if got := limiter.evictOldestLocked(1, ""); got != 0 {
		t.Fatalf("空表 evictOldestLocked = %d, want 0", got)
	}

	base := netguardTestNow
	// 三个 key 的 last 各不相同，强制排序走 last.Before 分支。
	for i, key := range []string{"old", "mid", "new"} {
		if !limiter.allow(key, base.Add(time.Duration(i)*time.Second)) {
			t.Fatalf("allow(%q) = false, want true", key)
		}
	}
	if got := limiter.size(); got != 3 {
		t.Fatalf("size = %d, want 3", got)
	}

	// keep=2 且 except="new"：淘汰最久未访问的 old，保留 mid 与 new。
	if got := limiter.evictOldestLocked(2, "new"); got != 1 {
		t.Fatalf("evictOldestLocked(2, new) = %d, want 1", got)
	}
	if got := limiter.size(); got != 2 {
		t.Fatalf("淘汰后 size = %d, want 2", got)
	}
	if _, ok := limiter.buckets["old"]; ok {
		t.Fatal("最久未访问的 key old 应被淘汰")
	}
	if _, ok := limiter.buckets["new"]; !ok {
		t.Fatal("except 指定的 key new 不得被淘汰")
	}

	// keep=0：除 except 外全部淘汰。
	if got := limiter.evictOldestLocked(0, "new"); got != 1 {
		t.Fatalf("evictOldestLocked(0, new) = %d, want 1", got)
	}
	if got := limiter.size(); got != 1 {
		t.Fatalf("清空后 size = %d, want 1", got)
	}
	if _, ok := limiter.buckets["new"]; !ok {
		t.Fatal("except 指定的 key new 不得被淘汰")
	}
}

// TestNetguardEdge_NormalizeIPNetDefensive 覆盖 normalizeIPNet 的防御与归一化分支：
// nil 网段、非 4/16 字节 IP、v4-mapped 128 位掩码前缀不足 96、IPv4 配 64 位掩码
// 且前缀超过 32，以及 16 字节 IP 配非 128 位掩码。
//
// 说明：后三种输入无法由 net.ParseCIDR 产生（ParseCIDR 只产出 32/128 位掩码，
// 且会先把 IP 与掩码相与），这里直接构造 net.IPNet 以覆盖源码的防御性夹取分支；
// 它们属于「调用方可传入任意 net.IPNet」的健壮性保证，不是不可达分支。
func TestNetguardEdge_NormalizeIPNetDefensive(t *testing.T) {
	if got := normalizeIPNet(nil); got != nil {
		t.Fatalf("normalizeIPNet(nil) = %v, want nil", got)
	}

	// IP 既不能 To4 也不能 To16：防御性返回 nil。
	if got := normalizeIPNet(&net.IPNet{
		IP:   net.IP{1, 2, 3},
		Mask: net.CIDRMask(8, 32),
	}); got != nil {
		t.Fatalf("normalizeIPNet(3 字节 IP) = %v, want nil", got)
	}

	// v4-mapped 且掩码 128 位、前缀 64：ones-96 为负被夹到 0（等价 IPv4 /0）。
	mapped := &net.IPNet{IP: net.IPv4(10, 0, 0, 0), Mask: net.CIDRMask(64, 128)}
	got := normalizeIPNet(mapped)
	if got == nil {
		t.Fatal("normalizeIPNet(v4-mapped 短前缀) = nil, want /0")
	}
	if ones, bits := got.Mask.Size(); ones != 0 || bits != 32 {
		t.Fatalf("v4-mapped 短前缀归一化 = /%d (%d 位), want /0 (32 位)", ones, bits)
	}

	// IPv4 配 64 位掩码（8 字节、40 个 1）：前缀超过 IPv4 上限被夹到 32。
	// net.CIDRMask 只接受 32/128 位，因此这里手工构造 8 字节规范掩码。
	wide := &net.IPNet{
		IP:   net.IPv4(10, 1, 2, 3),
		Mask: net.IPMask{0xff, 0xff, 0xff, 0xff, 0xff, 0x00, 0x00, 0x00},
	}
	got = normalizeIPNet(wide)
	if got == nil {
		t.Fatal("normalizeIPNet(IPv4 宽前缀) = nil, want /32")
	}
	if ones, bits := got.Mask.Size(); ones != 32 || bits != 32 {
		t.Fatalf("IPv4 宽前缀归一化 = /%d (%d 位), want /32 (32 位)", ones, bits)
	}

	// 16 字节 IP 配非 128 位掩码（4 字节 /24）：归一化到 128 位掩码。
	ip := net.ParseIP("2001:db8::1")
	v6 := &net.IPNet{
		IP:   ip,
		Mask: net.IPMask{0xff, 0xff, 0xff, 0x00},
	}
	got = normalizeIPNet(v6)
	if got == nil {
		t.Fatal("normalizeIPNet(IPv6 + 4 字节掩码) = nil, want 128 位掩码")
	}
	if ones, bits := got.Mask.Size(); ones != 24 || bits != 128 {
		t.Fatalf("IPv6 归一化 = /%d (%d 位), want /24 (128 位)", ones, bits)
	}
	if !got.Contains(ip) {
		t.Fatalf("归一化网段 %v 应包含 %v", got, ip)
	}
}
