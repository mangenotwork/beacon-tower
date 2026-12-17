package udp

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

var (
	wireTestSecret     = "wirelab-test-secret"
	wireTestServerSalt = []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18}
)

func testSessionKey(t *testing.T) wireKey {
	t.Helper()
	key, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	return key
}

func testBootstrapKey(t *testing.T) wireKey {
	t.Helper()
	return bootstrapKeyFromSecret(wireTestSecret)
}

func cloneBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}

func tamperByte(b []byte, index int, xor byte) []byte {
	out := cloneBytes(b)
	out[index] ^= xor
	return out
}

func tamperCounter(b []byte, counter uint32) []byte {
	out := cloneBytes(b)
	binary.LittleEndian.PutUint32(out[8:12], counter)
	return out
}

// noPanic 执行 fn，把 panic 变成测试失败，并返回 fn 的错误。
func noPanic(t *testing.T, name string, fn func() error) error {
	t.Helper()
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s: unexpected panic: %v", name, r)
			}
		}()
		err = fn()
	}()
	return err
}

func TestKeyDerivation(t *testing.T) {
	psk := sha256.Sum256([]byte(wireTestSecret))

	// bootstrapKey = HMAC-SHA256(psk, "beacon-tower/bootstrap-v1")，Salt 为零。
	mac := hmac.New(sha256.New, psk[:])
	_, _ = mac.Write([]byte("beacon-tower/bootstrap-v1"))
	wantBootstrap := mac.Sum(nil)
	bkey := bootstrapKeyFromSecret(wireTestSecret)
	if !bytes.Equal(bkey.Key[:], wantBootstrap) {
		t.Fatalf("bootstrap key = %x, want HMAC-SHA256(psk, label) = %x", bkey.Key, wantBootstrap)
	}
	if bkey.Salt != ([wireSaltSize]byte{}) {
		t.Fatalf("bootstrap key Salt = %x, want all zero", bkey.Salt)
	}
	if again := bootstrapKeyFromSecret(wireTestSecret); again.Key != bkey.Key {
		t.Fatalf("bootstrap derivation is not deterministic")
	}
	if other := bootstrapKeyFromSecret("other-secret"); other.Key == bkey.Key {
		t.Fatalf("bootstrap derivation ignores secret")
	}

	// sessionKey = HMAC-SHA256(psk, "beacon-tower/session-v1" || serverSalt)，Salt = serverSalt。
	mac = hmac.New(sha256.New, psk[:])
	_, _ = mac.Write([]byte("beacon-tower/session-v1"))
	_, _ = mac.Write(wireTestServerSalt)
	wantSession := mac.Sum(nil)
	skey, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	if !bytes.Equal(skey.Key[:], wantSession) {
		t.Fatalf("session key = %x, want HMAC-SHA256(psk, label||serverSalt) = %x", skey.Key, wantSession)
	}
	if !bytes.Equal(skey.Salt[:], wireTestServerSalt) {
		t.Fatalf("session key Salt = %x, want serverSalt %x", skey.Salt, wireTestServerSalt)
	}
	again, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (repeat): %v", err)
	}
	if again.Key != skey.Key || again.Salt != skey.Salt {
		t.Fatalf("session derivation is not deterministic")
	}
	if skey.Key == bkey.Key {
		t.Fatalf("session and bootstrap derivations produced identical keys")
	}

	otherSecretKey, err := sessionKeyFromSecret("other-secret", wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (other secret): %v", err)
	}
	if otherSecretKey.Key == skey.Key {
		t.Fatalf("session derivation ignores secret")
	}
	otherSaltKey, err := sessionKeyFromSecret(wireTestSecret, []byte{0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7})
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (other salt): %v", err)
	}
	if otherSaltKey.Key == skey.Key {
		t.Fatalf("session derivation ignores server salt")
	}
}

func TestSessionKeySaltValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		salt []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"7 bytes", make([]byte, wireSaltSize-1)},
		{"9 bytes", make([]byte, wireSaltSize+1)},
	} {
		if _, err := sessionKeyFromSecret(wireTestSecret, tc.salt); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("%s: err = %v, want ErrInvalidArgument", tc.name, err)
		}
	}
	if _, err := sessionKeyFromSecret(wireTestSecret, wireTestServerSalt); err != nil {
		t.Fatalf("valid 8-byte salt rejected: %v", err)
	}
}

func TestSessionRoundTrip(t *testing.T) {
	key := testSessionKey(t)
	const maxDatagram = 1200
	maxPayload := maxDatagram - wireHeaderSize - wireTagSize
	payloads := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"one byte", []byte{0x42}},
		{"500B", bytes.Repeat([]byte{0xAB}, 500)},
		{"boundary", bytes.Repeat([]byte{0xCD}, maxPayload)},
	}
	counters := []uint32{1, 2, 1000, ^uint32(0)}
	for _, tc := range payloads {
		for _, counter := range counters {
			pkt, err := sealPacket(key, false, commandPut, "dev", counter, tc.data, maxDatagram)
			if err != nil {
				t.Fatalf("payload %q counter %d: seal: %v", tc.name, counter, err)
			}
			if len(pkt) != wireHeaderSize+wireTagSize+len(tc.data) {
				t.Fatalf("payload %q counter %d: len(pkt) = %d, want %d",
					tc.name, counter, len(pkt), wireHeaderSize+wireTagSize+len(tc.data))
			}
			got, err := openPacket(key, false, pkt, len(pkt))
			if err != nil {
				t.Fatalf("payload %q counter %d: open: %v", tc.name, counter, err)
			}
			if got.Command != commandPut {
				t.Fatalf("payload %q counter %d: Command = %v", tc.name, counter, got.Command)
			}
			if got.Name != "dev" {
				t.Fatalf("payload %q counter %d: Name = %q", tc.name, counter, got.Name)
			}
			if got.Counter != counter {
				t.Fatalf("payload %q: Counter = %d, want %d", tc.name, got.Counter, counter)
			}
			if got.Bootstrap {
				t.Fatalf("payload %q counter %d: Bootstrap = true, want false", tc.name, counter)
			}
			if !bytes.Equal(got.Data, tc.data) {
				t.Fatalf("payload %q counter %d: plaintext round trip mismatch", tc.name, counter)
			}
		}
	}
}

func TestBootstrapRoundTrip(t *testing.T) {
	key := testBootstrapKey(t)
	const maxDatagram = 1200
	maxPayload := maxDatagram - wireHeaderSize - wireSaltSize - wireTagSize
	payloads := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"500B", bytes.Repeat([]byte{0xAB}, 500)},
		{"boundary", bytes.Repeat([]byte{0xCD}, maxPayload)},
	}
	for _, tc := range payloads {
		pkt, err := sealPacket(key, true, commandConnect, "boot", 0, tc.data, maxDatagram)
		if err != nil {
			t.Fatalf("payload %q: seal: %v", tc.name, err)
		}
		if len(pkt) != wireHeaderSize+wireSaltSize+wireTagSize+len(tc.data) {
			t.Fatalf("payload %q: len(pkt) = %d, want %d",
				tc.name, len(pkt), wireHeaderSize+wireSaltSize+wireTagSize+len(tc.data))
		}
		if pkt[12] != wireFlagBootstrap {
			t.Fatalf("payload %q: flags = 0x%02x, want 0x%02x", tc.name, pkt[12], wireFlagBootstrap)
		}
		if pkt[13] != 0 || pkt[14] != 0 {
			t.Fatalf("payload %q: reserved bytes = 0x%02x 0x%02x, want 0", tc.name, pkt[13], pkt[14])
		}
		got, err := openPacket(key, true, pkt, len(pkt))
		if err != nil {
			t.Fatalf("payload %q: open: %v", tc.name, err)
		}
		if got.Command != commandConnect || got.Name != "boot" || got.Counter != 0 || !got.Bootstrap {
			t.Fatalf("payload %q: unexpected header: %+v", tc.name, got)
		}
		if !bytes.Equal(got.Data, tc.data) {
			t.Fatalf("payload %q: plaintext round trip mismatch", tc.name)
		}
	}
}

func TestNamePaddingAndLimit(t *testing.T) {
	key := testSessionKey(t)
	for _, name := range []string{"", "a", "ab", "abc", "dev", "abcdefg"} {
		pkt, err := sealPacket(key, false, commandPut, name, 1, nil, 1200)
		if err != nil {
			t.Fatalf("name %q: seal: %v", name, err)
		}
		want := bytes.Repeat([]byte{' '}, wireNameSize)
		copy(want, name)
		if !bytes.Equal(pkt[1:1+wireNameSize], want) {
			t.Fatalf("name %q: header name field = %q, want %q", name, pkt[1:1+wireNameSize], want)
		}
		got, err := openPacket(key, false, pkt, len(pkt))
		if err != nil {
			t.Fatalf("name %q: open: %v", name, err)
		}
		if got.Name != name {
			t.Fatalf("name %q: parsed Name = %q", name, got.Name)
		}
	}
	for _, bad := range []string{"abcdefgh", "abcdefghi", strings.Repeat("x", 64)} {
		if _, err := sealPacket(key, false, commandPut, bad, 1, nil, 1200); !errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("name of %d bytes: err = %v, want ErrInvalidArgument", len(bad), err)
		}
	}
}

func TestPacketTooLarge(t *testing.T) {
	key := testSessionKey(t)
	bskey := testBootstrapKey(t)
	payloadBytes := func(n int) []byte { return bytes.Repeat([]byte{0x5A}, n) }

	// session：包头 15 + tag 16 = 31，1200 时最大明文 1169。
	const maxDatagram = 1200
	if pkt, err := sealPacket(key, false, commandPut, "dev", 1,
		payloadBytes(maxDatagram-wireHeaderSize-wireTagSize), maxDatagram); err != nil || len(pkt) != maxDatagram {
		t.Fatalf("session boundary seal = (%d, %v), want len %d and nil error", len(pkt), err, maxDatagram)
	}
	if _, err := sealPacket(key, false, commandPut, "dev", 1,
		payloadBytes(maxDatagram-wireHeaderSize-wireTagSize+1), maxDatagram); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("session oversized seal err = %v, want ErrPacketTooLarge", err)
	}

	// bootstrap：包头 15 + 盐 8 + tag 16 = 39，1200 时最大明文 1161。
	if pkt, err := sealPacket(bskey, true, commandConnect, "", 0,
		payloadBytes(maxDatagram-wireHeaderSize-wireSaltSize-wireTagSize), maxDatagram); err != nil || len(pkt) != maxDatagram {
		t.Fatalf("bootstrap boundary seal = (%d, %v), want len %d and nil error", len(pkt), err, maxDatagram)
	}
	if _, err := sealPacket(bskey, true, commandConnect, "", 0,
		payloadBytes(maxDatagram-wireHeaderSize-wireSaltSize-wireTagSize+1), maxDatagram); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("bootstrap oversized seal err = %v, want ErrPacketTooLarge", err)
	}

	// 极小的 maxDatagram。
	if pkt, err := sealPacket(key, false, commandPut, "dev", 1, nil, wireHeaderSize+wireTagSize); err != nil || len(pkt) != wireHeaderSize+wireTagSize {
		t.Fatalf("minimal datagram seal = (%d, %v), want len %d", len(pkt), err, wireHeaderSize+wireTagSize)
	}
	if _, err := sealPacket(key, false, commandPut, "dev", 1, nil, wireHeaderSize+wireTagSize-1); !errors.Is(err, ErrPacketTooLarge) {
		t.Fatalf("undersized maxDatagram err = %v, want ErrPacketTooLarge", err)
	}
}

func TestSealCounterRules(t *testing.T) {
	skey := testSessionKey(t)
	bkey := testBootstrapKey(t)

	if _, err := sealPacket(skey, false, commandPut, "dev", 0, nil, 1200); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("session counter 0: err = %v, want ErrMalformedPacket", err)
	}
	for _, counter := range []uint32{1, 2, 100, ^uint32(0)} {
		if _, err := sealPacket(skey, false, commandPut, "dev", counter, nil, 1200); err != nil {
			t.Fatalf("session counter %d rejected: %v", counter, err)
		}
	}
	for _, counter := range []uint32{1, 2, 0xFFFFFFFF} {
		if _, err := sealPacket(bkey, true, commandConnect, "", counter, nil, 1200); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("bootstrap counter %d: err = %v, want ErrMalformedPacket", counter, err)
		}
	}
	if _, err := sealPacket(bkey, true, commandConnect, "", 0, nil, 1200); err != nil {
		t.Fatalf("bootstrap counter 0 rejected: %v", err)
	}
}

func TestOpenLengthValidation(t *testing.T) {
	key := testSessionKey(t)
	base, err := sealPacket(key, false, commandPut, "dev", 1, []byte("abc"), 1200)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	bkey := testBootstrapKey(t)
	bbase, err := sealPacket(bkey, true, commandConnect, "", 0, nil, 1200)
	if err != nil {
		t.Fatalf("bootstrap seal: %v", err)
	}

	// n 越界属于参数非法。
	if _, err := openPacket(key, false, base, len(base)+1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("n > len(data): err = %v, want ErrInvalidArgument", err)
	}
	if _, err := openPacket(key, false, base, -1); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("negative n: err = %v, want ErrInvalidArgument", err)
	}
	if _, err := openPacket(key, false, nil, 0); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("empty packet: err = %v, want ErrMalformedPacket", err)
	}

	// 包头不完整或负载不足。
	for _, n := range []int{0, 1, wireHeaderSize - 1, wireHeaderSize} {
		if _, err := openPacket(key, false, base, n); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("session n=%d: err = %v, want ErrMalformedPacket", n, err)
		}
	}
	for _, n := range []int{wireHeaderSize, wireHeaderSize + wireSaltSize, len(bbase) - 1} {
		if _, err := openPacket(bkey, true, bbase, n); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("bootstrap n=%d: err = %v, want ErrMalformedPacket", n, err)
		}
	}

	// n 之后的字节必须被忽略。
	longer := append(cloneBytes(base), 0xDE, 0xAD, 0xBE, 0xEF)
	got, err := openPacket(key, false, longer, len(base))
	if err != nil {
		t.Fatalf("open with trailing bytes outside n: %v", err)
	}
	if !bytes.Equal(got.Data, []byte("abc")) {
		t.Fatalf("open with trailing bytes: Data = %q", got.Data)
	}

	// 截断一个密文字节：AEAD 校验失败（而不是 panic）。
	err = noPanic(t, "truncated ciphertext", func() error {
		_, err := openPacket(key, false, base[:len(base)-1], len(base)-1)
		return err
	})
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("truncated ciphertext: err = %v, want ErrAuthFailed", err)
	}
}

func TestSessionOpenHeaderValidation(t *testing.T) {
	key := testSessionKey(t)
	base, err := sealPacket(key, false, commandPut, "dev", 1, []byte("payload"), 1200)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	bkey := testBootstrapKey(t)
	bbase, err := sealPacket(bkey, true, commandConnect, "", 0, nil, 1200)
	if err != nil {
		t.Fatalf("bootstrap seal: %v", err)
	}

	cases := []struct {
		name      string
		data      []byte
		bootstrap bool
	}{
		{"bootstrap bit set, opened as session", tamperByte(base, 12, wireFlagBootstrap), false},
		{"bootstrap bit set and opened as bootstrap", tamperByte(base, 12, wireFlagBootstrap), true},
		{"reserved byte 13 set", tamperByte(base, 13, 0x01), false},
		{"reserved byte 14 set", tamperByte(base, 14, 0xFF), false},
		{"unexpected flag bit 0x02", tamperByte(base, 12, 0x02), false},
		{"unexpected flag bit 0x80", tamperByte(base, 12, 0x80), false},
		{"session counter zero", tamperCounter(base, 0), false},
		{"session opened with bootstrap=true", cloneBytes(base), true},
		{"bootstrap counter nonzero", tamperCounter(bbase, 5), true},
		{"bootstrap opened with bootstrap=false", cloneBytes(bbase), false},
	}
	for _, tc := range cases {
		err := noPanic(t, tc.name, func() error {
			_, err := openPacket(key, tc.bootstrap, tc.data, len(tc.data))
			return err
		})
		if !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("%s: err = %v, want ErrMalformedPacket", tc.name, err)
		}
	}
	// bootstrap 包必须能正常打开（对照组）。
	if _, err := openPacket(bkey, true, bbase, len(bbase)); err != nil {
		t.Fatalf("bootstrap control packet rejected: %v", err)
	}
}

func TestSessionOpenAuthFailures(t *testing.T) {
	key := testSessionKey(t)
	const payload = "payload-data"
	base, err := sealPacket(key, false, commandPut, "dev", 1, []byte(payload), 1200)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	wrongSecretKey, err := sessionKeyFromSecret("another-secret", wireTestServerSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (wrong secret): %v", err)
	}
	otherSalt := []byte{0xA0, 0xA1, 0xA2, 0xA3, 0xA4, 0xA5, 0xA6, 0xA7}
	wrongSaltKey, err := sessionKeyFromSecret(wireTestSecret, otherSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (wrong salt): %v", err)
	}
	bkey := testBootstrapKey(t)
	bbase, err := sealPacket(bkey, true, commandConnect, "", 0, []byte("bootstrap-data"), 1200)
	if err != nil {
		t.Fatalf("bootstrap seal: %v", err)
	}
	otherSecretBootstrap := bootstrapKeyFromSecret("another-secret")

	cases := []struct {
		name      string
		data      []byte
		key       wireKey
		bootstrap bool
	}{
		{"session wrong key", base, wrongSecretKey, false},
		{"session wrong salt", base, wrongSaltKey, false},
		{"session tampered ciphertext", tamperByte(base, wireHeaderSize, 0x01), key, false},
		{"session tampered tag", tamperByte(base, len(base)-1, 0x80), key, false},
		{"session tampered command", tamperByte(base, 0, 0x04), key, false},
		{"session tampered name", tamperByte(base, 1, 0x01), key, false},
		{"session tampered counter", tamperCounter(base, 2), key, false},
		{"session truncated ciphertext", base[:len(base)-1], key, false},
		{"bootstrap wrong key", bbase, otherSecretBootstrap, true},
		{"bootstrap tampered salt", tamperByte(bbase, wireHeaderSize, 0x01), bkey, true},
		{"bootstrap tampered ciphertext", tamperByte(bbase, wireHeaderSize+wireSaltSize, 0x01), bkey, true},
		{"bootstrap tampered tag", tamperByte(bbase, len(bbase)-1, 0x80), bkey, true},
		{"bootstrap tampered name", tamperByte(bbase, 1, 0x01), bkey, true},
	}
	for _, tc := range cases {
		err := noPanic(t, tc.name, func() error {
			_, err := openPacket(tc.key, tc.bootstrap, tc.data, len(tc.data))
			return err
		})
		if !errors.Is(err, ErrAuthFailed) {
			t.Fatalf("%s: err = %v, want ErrAuthFailed", tc.name, err)
		}
	}
}

func TestBootstrapSaltRandomnessAndIsolation(t *testing.T) {
	sessionKey := testSessionKey(t)
	bkey := testBootstrapKey(t)
	// 故意用带非零 Salt 的 session 密钥封 bootstrap 包：随机盐必须来自
	// crypto/rand，而不能复用 wireKey.Salt（非 session 盐混淆）。
	confusedKey := sessionKey
	seen := make(map[[wireSaltSize]byte]struct{}, 100)
	for i := 0; i < 100; i++ {
		pkt, err := sealPacket(confusedKey, true, commandConnect, "", 0, nil, 1200)
		if err != nil {
			t.Fatalf("iteration %d: seal: %v", i, err)
		}
		var salt [wireSaltSize]byte
		copy(salt[:], pkt[wireHeaderSize:wireHeaderSize+wireSaltSize])
		if salt == ([wireSaltSize]byte{}) {
			t.Fatalf("iteration %d: bootstrap salt is all zero", i)
		}
		if salt == confusedKey.Salt {
			t.Fatalf("iteration %d: bootstrap reused wireKey.Salt", i)
		}
		if _, dup := seen[salt]; dup {
			t.Fatalf("iteration %d: duplicate bootstrap salt %x", i, salt)
		}
		seen[salt] = struct{}{}
	}

	// 相同明文与 counter 的两次 bootstrap 包在盐和密文上必须不同。
	a, err := sealPacket(bkey, true, commandConnect, "", 0, []byte("same"), 1200)
	if err != nil {
		t.Fatalf("seal a: %v", err)
	}
	b, err := sealPacket(bkey, true, commandConnect, "", 0, []byte("same"), 1200)
	if err != nil {
		t.Fatalf("seal b: %v", err)
	}
	if bytes.Equal(a[wireHeaderSize:], b[wireHeaderSize:]) {
		t.Fatalf("bootstrap packets with identical plaintext are identical; salt is not random")
	}
	for name, pkt := range map[string][]byte{"a": a, "b": b} {
		if _, err := openPacket(bkey, true, pkt, len(pkt)); err != nil {
			t.Fatalf("bootstrap packet %s rejected: %v", name, err)
		}
	}

	// bootstrap 包与 session 包不能互相打开（flags 必须与调用方参数一致）。
	spkt, err := sealPacket(sessionKey, false, commandPut, "dev", 1, nil, 1200)
	if err != nil {
		t.Fatalf("session seal: %v", err)
	}
	if _, err := openPacket(bkey, true, spkt, len(spkt)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("session packet opened as bootstrap: err = %v, want ErrMalformedPacket", err)
	}
	bpkt, err := sealPacket(bkey, true, commandConnect, "", 0, nil, 1200)
	if err != nil {
		t.Fatalf("bootstrap seal: %v", err)
	}
	if _, err := openPacket(sessionKey, false, bpkt, len(bpkt)); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("bootstrap packet opened as session: err = %v, want ErrMalformedPacket", err)
	}
}

func TestReplayWindowSequential(t *testing.T) {
	w := newReplayWindow()
	steps := []struct {
		counter uint32
		want    bool
	}{
		{0, false},
		{1, true}, {1, false},
		{3, true}, {2, true}, {2, false}, {3, false},
		{100, true},
		{36, false}, {37, true}, {37, false},
		{99, true},
		{101, true},
		{200, true}, {137, true}, {136, false}, {200, false}, {201, true},
		{1000, true}, {937, true}, {936, false}, {1000, false}, {999, true}, {938, true}, {999, false}, {1001, true},
		{0, false},
	}
	for i, step := range steps {
		if got := w.accept(step.counter); got != step.want {
			t.Fatalf("step %d: accept(%d) = %v, want %v", i, step.counter, got, step.want)
		}
	}
}

func TestReplayWindowIndependentInstances(t *testing.T) {
	a := newReplayWindow()
	b := newReplayWindow()
	if !a.accept(7) || !b.accept(7) {
		t.Fatalf("independent windows interfered: accept(7) must succeed on both")
	}
	if !a.accept(8) || !b.accept(8) {
		t.Fatalf("independent windows interfered: accept(8) must succeed on both")
	}
}

func TestReplayWindowConcurrent(t *testing.T) {
	const (
		goroutines = 100
		maxCounter = 1000
	)
	w := newReplayWindow()
	var acceptedCounts [maxCounter + 1]int32

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for counter := uint32(1); counter <= maxCounter; counter++ {
				if w.accept(counter) {
					atomic.AddInt32(&acceptedCounts[counter], 1)
				}
			}
		}()
	}
	wg.Wait()

	for counter := 1; counter <= maxCounter; counter++ {
		if n := atomic.LoadInt32(&acceptedCounts[counter]); n > 1 {
			t.Fatalf("counter %d accepted %d times, want at most 1", counter, n)
		}
	}
	var total int64
	for counter := 1; counter <= maxCounter; counter++ {
		total += int64(atomic.LoadInt32(&acceptedCounts[counter]))
	}
	if total == 0 {
		t.Fatalf("replay window rejected every counter")
	}
}

func TestErrorsDoNotLeakCredentials(t *testing.T) {
	const secret = "wirelab-secret-material"
	serverSalt := []byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}
	otherSalt := []byte{0x31, 0x32, 0x33, 0x34, 0x35, 0x36, 0x37, 0x38}
	key, err := sessionKeyFromSecret(secret, serverSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret: %v", err)
	}
	otherKey, err := sessionKeyFromSecret(secret, otherSalt)
	if err != nil {
		t.Fatalf("sessionKeyFromSecret (other salt): %v", err)
	}
	bkey := bootstrapKeyFromSecret(secret)

	var errs []error

	// seal 的各类失败。
	_, err = sealPacket(key, false, commandPut, "name-too-long", 1, nil, 1200)
	errs = append(errs, err)
	_, err = sealPacket(key, false, commandPut, "dev", 0, nil, 1200)
	errs = append(errs, err)
	_, err = sealPacket(bkey, true, commandConnect, "", 3, nil, 1200)
	errs = append(errs, err)
	_, err = sealPacket(key, false, commandPut, "dev", 1, bytes.Repeat([]byte{0x00}, 4096), 1200)
	errs = append(errs, err)

	// open 的各类失败。
	pkt, err := sealPacket(key, false, commandPut, "dev", 1, []byte("data"), 1200)
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	_, err = openPacket(otherKey, false, pkt, len(pkt))
	errs = append(errs, err)
	_, err = openPacket(key, false, tamperByte(pkt, wireHeaderSize, 0xFF), len(pkt))
	errs = append(errs, err)
	_, err = openPacket(key, false, tamperByte(pkt, 12, 0x40), len(pkt))
	errs = append(errs, err)
	_, err = openPacket(key, false, tamperByte(pkt, 13, 0x01), len(pkt))
	errs = append(errs, err)
	_, err = openPacket(key, false, pkt[:wireHeaderSize], wireHeaderSize)
	errs = append(errs, err)
	_, err = openPacket(key, false, nil, 0)
	errs = append(errs, err)
	bpkt, err := sealPacket(bkey, true, commandConnect, "", 0, []byte("x"), 1200)
	if err != nil {
		t.Fatalf("bootstrap seal: %v", err)
	}
	_, err = openPacket(bootstrapKeyFromSecret("other-secret"), true, bpkt, len(bpkt))
	errs = append(errs, err)
	_, err = openPacket(bkey, true, tamperByte(bpkt, wireHeaderSize, 0x01), len(bpkt))
	errs = append(errs, err)

	needles := []string{
		secret,
		hex.EncodeToString(key.Key[:]),
		hex.EncodeToString(key.Salt[:]),
		hex.EncodeToString(otherKey.Key[:]),
		hex.EncodeToString(otherSalt),
		hex.EncodeToString(bkey.Key[:]),
		hex.EncodeToString(serverSalt),
	}
	for i, e := range errs {
		if e == nil {
			t.Fatalf("error case %d unexpectedly succeeded", i)
		}
		msg := e.Error()
		for _, needle := range needles {
			if strings.Contains(msg, needle) {
				t.Fatalf("error %q contains credential material %q", msg, needle)
			}
		}
	}
}
