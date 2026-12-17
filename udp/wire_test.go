package udp

// 线格式 v2 测试（PLAN.md REL-05）：30 字节包头 + AEAD + msgID/分片字段 + 重放窗口。

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"testing"
)

const wireTestSecret = "wirelab-test-secret"

var wireTestServerSalt = []byte{1, 2, 3, 4, 5, 6, 7, 8}

func testWireSessionKey(t *testing.T) wireKey {
	t.Helper()
	key, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	return key
}

func testWireBootstrapKey() wireKey { return bootstrapKeyFromSecret(wireTestSecret) }

func mustSealWire(t *testing.T, key wireKey, meta wireMeta, payload []byte, maxDatagram int) []byte {
	t.Helper()
	wire, err := sealPacket(key, meta, payload, maxDatagram)
	if err != nil {
		t.Fatalf("sealPacket(%+v): %v", meta, err)
	}
	return wire
}

func cloneWireBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func TestKeyDerivation(t *testing.T) {
	psk := sha256.Sum256([]byte(wireTestSecret))
	bkey := testWireBootstrapKey()
	if again := bootstrapKeyFromSecret(wireTestSecret); again.Key != bkey.Key {
		t.Fatal("bootstrap 密钥派生不确定")
	}
	if other := bootstrapKeyFromSecret("other-secret"); other.Key == bkey.Key {
		t.Fatal("bootstrap 密钥派生忽略了 secret")
	}
	sessKey, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	if sessKey.Key == bkey.Key {
		t.Fatal("session 密钥不应等于 bootstrap 密钥")
	}
	if !bytes.Equal(sessKey.Salt[:], wireTestServerSalt) {
		t.Fatal("session 密钥的 nonce 盐应等于 serverSalt")
	}
	if sessKey.Key == psk {
		t.Fatal("session 密钥不应直接等于 psk")
	}
	other, err := sessionKeyFromSecret(wireTestSecret, []byte{9, 9, 9, 9, 9, 9, 9, 9})
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	if other.Key == sessKey.Key {
		t.Fatal("不同 serverSalt 应得到不同会话密钥")
	}
	if _, err := sessionKeyFromSecret(wireTestSecret, []byte{1, 2, 3}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("错误长度盐应返回 ErrInvalidArgument，实际 %v", err)
	}
}

func TestSessionRoundTrip(t *testing.T) {
	key := testWireSessionKey(t)
	payloads := [][]byte{nil, []byte("hello"), bytes.Repeat([]byte("payload-"), 64)}
	for i, payload := range payloads {
		meta := wireMeta{
			Command:   commandPut,
			Name:      "node1",
			Counter:   uint32(i + 1),
			MsgID:     uint64(i + 100),
			FragIndex: 0,
			FragTotal: 1,
		}
		wire := mustSealWire(t, key, meta, payload, defaultMaxDatagram)
		pkt, err := openPacket(key, false, wire, len(wire))
		if err != nil {
			t.Fatalf("openPacket: %v", err)
		}
		if pkt.Command != meta.Command || pkt.Name != meta.Name || pkt.Counter != meta.Counter ||
			pkt.MsgID != meta.MsgID || pkt.FragIndex != 0 || pkt.FragTotal != 1 || pkt.Bootstrap {
			t.Fatalf("往返字段不一致: %+v", pkt)
		}
		if !bytes.Equal(pkt.Data, payload) {
			t.Fatalf("负载不一致: got %q want %q", pkt.Data, payload)
		}
	}
}

func TestSessionFragmentHeaderRoundTrip(t *testing.T) {
	key := testWireSessionKey(t)
	for _, tc := range []struct{ idx, total uint16 }{{0, 2}, {1, 2}, {2, 3}, {59, 60}} {
		meta := wireMeta{
			Command:   commandNotice,
			Name:      "node1",
			Counter:   7,
			MsgID:     12345,
			FragIndex: tc.idx,
			FragTotal: tc.total,
		}
		wire := mustSealWire(t, key, meta, []byte("chunk"), defaultMaxDatagram)
		pkt, err := openPacket(key, false, wire, len(wire))
		if err != nil {
			t.Fatalf("fragment %d/%d open: %v", tc.idx, tc.total, err)
		}
		if pkt.FragIndex != tc.idx || pkt.FragTotal != tc.total || pkt.MsgID != meta.MsgID {
			t.Fatalf("分片头字段不一致: %+v", pkt)
		}
	}
}

func TestBootstrapRoundTrip(t *testing.T) {
	bkey := testWireBootstrapKey()
	wire := mustSealWire(t, bkey, wireMeta{
		Command:   commandConnect,
		Name:      "node1",
		FragTotal: 1,
		Bootstrap: true,
	}, []byte("connect-code"), defaultMaxDatagram)
	pkt, err := openPacket(bkey, true, wire, len(wire))
	if err != nil {
		t.Fatalf("openPacket bootstrap: %v", err)
	}
	if !pkt.Bootstrap || pkt.Counter != 0 || pkt.MsgID != 0 || pkt.FragTotal != 1 {
		t.Fatalf("bootstrap 字段异常: %+v", pkt)
	}
	if string(pkt.Data) != "connect-code" {
		t.Fatalf("bootstrap 负载 = %q", pkt.Data)
	}
}

func TestNamePaddingAndLimit(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandPut, Name: "", Counter: 1, MsgID: 1, FragTotal: 1}
	wire := mustSealWire(t, key, meta, nil, defaultMaxDatagram)
	pkt, err := openPacket(key, false, wire, len(wire))
	if err != nil {
		t.Fatalf("空 name 往返失败: %v", err)
	}
	if pkt.Name != "" {
		t.Fatalf("空 name 应解码为空字符串，实际 %q", pkt.Name)
	}

	meta.Name = "abcdefg"
	wire = mustSealWire(t, key, meta, nil, defaultMaxDatagram)
	pkt, err = openPacket(key, false, wire, len(wire))
	if err != nil || pkt.Name != "abcdefg" {
		t.Fatalf("7 字节 name 往返异常: name=%q err=%v", pkt.Name, err)
	}

	meta.Name = "abcdefgh"
	if _, err := sealPacket(key, meta, nil, defaultMaxDatagram); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("超长 name 应返回 ErrInvalidArgument，实际 %v", err)
	}
}

func TestPacketTooLarge(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandPut, Name: "n", Counter: 1, MsgID: 1, FragTotal: 1}
	maxPayload := defaultMaxDatagram - wireHeaderSize - wireTagSize
	if _, err := sealPacket(key, meta, make([]byte, maxPayload), defaultMaxDatagram); err != nil {
		t.Fatalf("边界负载应可封包: %v", err)
	}
	if _, err := sealPacket(key, meta, make([]byte, maxPayload+1), defaultMaxDatagram); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("边界+1 应返回 ErrPacketTooLarge，实际 %v", err)
	}
	if _, err := sealPacket(key, meta, make([]byte, defaultMaxDatagram), defaultMaxDatagram); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("超长负载应返回 ErrPacketTooLarge，实际 %v", err)
	}
}

func TestMetaValidation(t *testing.T) {
	key := testWireSessionKey(t)
	bkey := testWireBootstrapKey()
	cases := []struct {
		name string
		key  wireKey
		meta wireMeta
	}{
		{"bootstrap counter", bkey, wireMeta{Command: commandConnect, FragTotal: 1, Counter: 1, Bootstrap: true}},
		{"bootstrap msgID", bkey, wireMeta{Command: commandConnect, MsgID: 5, FragTotal: 1, Bootstrap: true}},
		{"bootstrap frag", bkey, wireMeta{Command: commandConnect, FragIndex: 1, FragTotal: 2, Bootstrap: true}},
		{"session counter 0", key, wireMeta{Command: commandPut, MsgID: 1, FragTotal: 1}},
		{"session msgID 0", key, wireMeta{Command: commandPut, Counter: 1, FragTotal: 1}},
		{"fragTotal 0", key, wireMeta{Command: commandPut, Counter: 1, MsgID: 1}},
		{"fragIndex>=total", key, wireMeta{Command: commandPut, Counter: 1, MsgID: 1, FragIndex: 1, FragTotal: 1}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := sealPacket(tc.key, tc.meta, nil, defaultMaxDatagram); err == nil {
				t.Fatal("非法 meta 应返回错误")
			}
		})
	}
}

func TestOpenHeaderValidation(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 42, FragTotal: 1}
	good := mustSealWire(t, key, meta, []byte("abc"), defaultMaxDatagram)

	if _, err := openPacket(key, false, good[:wireHeaderSize-1], wireHeaderSize-1); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("过短包应 ErrMalformedPacket，实际 %v", err)
	}

	badMagic := cloneWireBytes(good)
	binary.LittleEndian.PutUint16(badMagic[0:2], 0x0000)
	if _, err := openPacket(key, false, badMagic, len(badMagic)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("魔数错误应 ErrMalformedPacket，实际 %v", err)
	}

	badVer := cloneWireBytes(good)
	badVer[2] = wireVersion + 1
	if _, err := openPacket(key, false, badVer, len(badVer)); !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("版本错误应 ErrVersionMismatch，实际 %v", err)
	}

	badFlags := cloneWireBytes(good)
	badFlags[4] |= 0x80
	if _, err := openPacket(key, false, badFlags, len(badFlags)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("未知 flags 应 ErrMalformedPacket，实际 %v", err)
	}

	badLen := cloneWireBytes(good)
	binary.LittleEndian.PutUint16(badLen[16:18], uint16(len(good)-wireHeaderSize+1))
	if _, err := openPacket(key, false, badLen, len(badLen)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("payloadLen 不匹配应 ErrMalformedPacket，实际 %v", err)
	}

	fragMismatch := cloneWireBytes(good)
	fragMismatch[4] |= wireFlagFragmented
	if _, err := openPacket(key, false, fragMismatch, len(fragMismatch)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("fragmented 标志与 total 不一致应 ErrMalformedPacket，实际 %v", err)
	}

	badFragIndex := cloneWireBytes(good)
	binary.LittleEndian.PutUint16(badFragIndex[18:20], 1)
	binary.LittleEndian.PutUint16(badFragIndex[20:22], 1)
	if _, err := openPacket(key, false, badFragIndex, len(badFragIndex)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("非法分片字段应 ErrMalformedPacket，实际 %v", err)
	}

	if _, err := openPacket(key, true, good, len(good)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("bootstrap 标志不一致应 ErrMalformedPacket，实际 %v", err)
	}

	truncated := good[:len(good)-5]
	if _, err := openPacket(key, false, truncated, len(truncated)); err == nil {
		t.Fatal("截断数据报应返回错误")
	}
}

func TestSessionOpenAuthFailures(t *testing.T) {
	key := testWireSessionKey(t)
	otherKey, err := sessionKeyFromSecret(wireTestSecret, []byte{8, 7, 6, 5, 4, 3, 2, 1})
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	meta := wireMeta{Command: commandPut, Name: "node1", Counter: 3, MsgID: 11, FragTotal: 1}
	good := mustSealWire(t, key, meta, []byte("payload"), defaultMaxDatagram)

	if _, err := openPacket(otherKey, false, good, len(good)); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("错误密钥应 ErrAuthFailed，实际 %v", err)
	}

	taints := map[string]func([]byte){
		"counter": func(b []byte) { binary.LittleEndian.PutUint32(b[12:16], 4) },
		"name":    func(b []byte) { b[5] = 'X' },
		"cmd":     func(b []byte) { b[3] = byte(commandNotice) },
		"msgID":   func(b []byte) { binary.LittleEndian.PutUint64(b[22:30], 12) },
	}
	for name, taint := range taints {
		b := cloneWireBytes(good)
		taint(b)
		if _, err := openPacket(key, false, b, len(b)); !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("篡改 %s 应 ErrAuthFailed，实际 %v", name, err)
		}
	}

	b := cloneWireBytes(good)
	b[len(b)-1] ^= 0xff
	if _, err := openPacket(key, false, b, len(b)); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("篡改密文应 ErrAuthFailed，实际 %v", err)
	}
}

func TestBootstrapSaltRandomness(t *testing.T) {
	bkey := testWireBootstrapKey()
	meta := wireMeta{Command: commandConnect, Name: "n", FragTotal: 1, Bootstrap: true}
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		wire, err := sealPacket(bkey, meta, []byte("code"), defaultMaxDatagram)
		if err != nil {
			t.Fatalf("sealPacket: %v", err)
		}
		salt := wire[wireHeaderSize : wireHeaderSize+wireSaltSize]
		key := hex.EncodeToString(salt)
		if _, ok := seen[key]; ok {
			t.Fatalf("bootstrap 盐重复: %s", key)
		}
		seen[key] = struct{}{}
		if bytes.Equal(salt, bkey.Salt[:]) {
			t.Fatal("bootstrap 盐不应等于 wireKey.Salt")
		}
	}
}

func TestPeekWireHeader(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandNotice, Name: "node2", Counter: 5, MsgID: 77, FragIndex: 1, FragTotal: 2}
	wire := mustSealWire(t, key, meta, []byte("chunk"), defaultMaxDatagram)
	cmd, bootstrap, err := peekWireHeader(wire, len(wire))
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	if cmd != commandNotice || bootstrap {
		t.Fatalf("peek 结果异常: cmd=%v bootstrap=%v", cmd, bootstrap)
	}
	if _, _, err := peekWireHeader([]byte{1, 2, 3}, 3); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("过短数据报 peek 应报错，实际 %v", err)
	}
}

func TestOpenLengthValidation(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandPut, Name: "n", Counter: 1, MsgID: 1, FragTotal: 1}
	wire := mustSealWire(t, key, meta, nil, defaultMaxDatagram)
	if _, err := openPacket(key, false, wire, -1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("n=-1 应 ErrInvalidArgument，实际 %v", err)
	}
	if _, err := openPacket(key, false, wire, len(wire)+10); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("n 越界应 ErrInvalidArgument，实际 %v", err)
	}
	if _, err := openPacket(key, false, wire, wireHeaderSize); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("n=header 应 ErrMalformedPacket，实际 %v", err)
	}
}

func TestReplayWindowSequential(t *testing.T) {
	w := newReplayWindow()
	if w.accept(0) {
		t.Fatal("counter=0 应被拒绝")
	}
	if !w.accept(1) || !w.accept(100) {
		t.Fatal("首次接受失败")
	}
	if !w.accept(50) {
		t.Fatal("窗口内未出现过的 counter 50 应接受")
	}
	if w.accept(50) {
		t.Fatal("重复 counter 50 应拒绝")
	}
	if !w.accept(37) {
		t.Fatal("落后窗口 63 的未出现 counter 应接受")
	}
	if w.accept(36) {
		t.Fatal("落后窗口 64 的 counter 应拒绝")
	}
	if w.accept(100) {
		t.Fatal("重复 counter 100 应拒绝")
	}
	for i := uint32(101); i <= 200; i++ {
		if !w.accept(i) {
			t.Fatalf("超前顺序 counter %d 应接受", i)
		}
	}
	if w.accept(150) {
		t.Fatal("已接受的 counter 应拒绝")
	}
	if !w.accept(700) {
		t.Fatal("大幅超前 counter 应接受")
	}
	if w.accept(600) {
		t.Fatal("旧窗口内 counter 应拒绝")
	}
	if !w.accept(699) {
		t.Fatal("新窗口内未出现 counter 应接受")
	}
}

func TestReplayWindowIndependentInstances(t *testing.T) {
	a, b := newReplayWindow(), newReplayWindow()
	if !a.accept(5) || !b.accept(5) {
		t.Fatal("不同实例互不影响")
	}
}

func TestReplayWindowConcurrent(t *testing.T) {
	w := newReplayWindow()
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	seen := make(map[uint32]int, 100000)
	for g := 0; g < 100; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				c := uint32(g*1000 + i + 1)
				if w.accept(c) {
					mu.Lock()
					accepted++
					seen[c]++
					mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
	for c, n := range seen {
		if n > 1 {
			t.Fatalf("counter %d 被并发接受了 %d 次", c, n)
		}
	}
	if accepted == 0 {
		t.Fatal("并发 accept 至少应接受部分窗口内的 counter")
	}
}

func TestErrorsDoNotLeakCredentials(t *testing.T) {
	key := testWireSessionKey(t)
	meta := wireMeta{Command: commandPut, Name: "n", Counter: 1, MsgID: 1, FragTotal: 1}
	wire := mustSealWire(t, key, meta, []byte("x"), defaultMaxDatagram)

	msgs := []string{
		ErrAuthFailed.Error(),
		ErrMalformedPacket.Error(),
		ErrVersionMismatch.Error(),
		ErrPacketTooLarge.Error(),
	}
	badVer := cloneWireBytes(wire)
	badVer[2] = 0xff
	if _, err := openPacket(key, false, badVer, len(badVer)); err != nil {
		msgs = append(msgs, err.Error())
	}
	if _, err := openPacket(key, false, wire[:len(wire)-1], len(wire)-1); err != nil {
		msgs = append(msgs, err.Error())
	}
	for _, msg := range msgs {
		if strings.Contains(msg, wireTestSecret) {
			t.Fatalf("错误信息泄漏 secret: %q", msg)
		}
	}
}
