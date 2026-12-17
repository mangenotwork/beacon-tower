package udp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
)

// 线格式固定尺寸与密钥派生标签（PLAN.md REL-05）。
const (
	wireNonceSize        = 12 // AES-GCM nonce：4 字节 counter（大端）|| 8 字节盐
	wireReplayWindowSize = 64 // 重放窗口宽度（按 counter 计数）

	wireBootstrapLabel = "beacon-tower/bootstrap-v1"
	wireSessionLabel   = "beacon-tower/session-v1"
)

// wireKey 是一把线格式密钥及其 GCM nonce 盐。
//
// 对 session 包，Salt 固定为 serverSalt；对 bootstrap 包，nonce 盐来自
// 包头之后的随机盐（wireKey.Salt 不参与）。字段均为定长数组，错误信息中
// 不会出现密钥或盐的内容。
type wireKey struct {
	Key  [wireKeySize]byte
	Salt [wireSaltSize]byte
}

// bootstrapKeyFromSecret 按固定派生规则得到 bootstrap 包使用的 AES-256 密钥：
// psk = SHA-256(secret)，key = HMAC-SHA256(psk, "beacon-tower/bootstrap-v1")。
func bootstrapKeyFromSecret(secret string) wireKey {
	psk := sha256.Sum256([]byte(secret))
	mac := hmac.New(sha256.New, psk[:])
	_, _ = mac.Write([]byte(wireBootstrapLabel))
	var key wireKey
	copy(key.Key[:], mac.Sum(nil))
	return key
}

// sessionKeyFromSecret 按固定派生规则得到 session 包使用的密钥：
// psk = SHA-256(secret)，key = HMAC-SHA256(psk, "beacon-tower/session-v1" || serverSalt)，
// Salt = serverSalt。serverSalt 必须恰好 8 字节，否则返回 ErrInvalidArgument。
func sessionKeyFromSecret(secret string, serverSalt []byte) (wireKey, error) {
	if len(serverSalt) != wireSaltSize {
		return wireKey{}, fmt.Errorf("%w: session salt must be %d bytes",
			ErrInvalidArgument, wireSaltSize)
	}
	psk := sha256.Sum256([]byte(secret))
	mac := hmac.New(sha256.New, psk[:])
	_, _ = mac.Write([]byte(wireSessionLabel))
	_, _ = mac.Write(serverSalt)
	var key wireKey
	copy(key.Key[:], mac.Sum(nil))
	copy(key.Salt[:], serverSalt)
	return key, nil
}

// wireMeta 是发送一个数据报所需的全部包头字段。
type wireMeta struct {
	Command   commandCode
	Name      string
	Counter   uint32
	MsgID     uint64
	FragIndex uint16
	FragTotal uint16
	Bootstrap bool
}

func (m wireMeta) validate() error {
	if len(m.Name) > wireNameSize {
		return fmt.Errorf("%w: name length %d exceeds %d bytes",
			ErrInvalidArgument, len(m.Name), wireNameSize)
	}
	if m.FragTotal < 1 {
		return fmt.Errorf("%w: fragTotal must be >= 1", ErrInvalidArgument)
	}
	if m.FragIndex >= m.FragTotal {
		return fmt.Errorf("%w: fragIndex %d >= fragTotal %d",
			ErrInvalidArgument, m.FragIndex, m.FragTotal)
	}
	if m.Bootstrap {
		if m.Counter != 0 {
			return fmt.Errorf("%w: bootstrap packet counter must be 0", ErrMalformedPacket)
		}
		if m.MsgID != 0 {
			return fmt.Errorf("%w: bootstrap packet msgID must be 0", ErrMalformedPacket)
		}
		if m.FragTotal != 1 || m.FragIndex != 0 {
			return fmt.Errorf("%w: bootstrap packet cannot be fragmented", ErrMalformedPacket)
		}
		return nil
	}
	if m.Counter == 0 {
		return fmt.Errorf("%w: session packet counter must be >= 1", ErrMalformedPacket)
	}
	if m.MsgID == 0 {
		return fmt.Errorf("%w: session packet msgID must be >= 1", ErrMalformedPacket)
	}
	return nil
}

// wireHeaderFor 构造固定 30 字节包头（布局见 commandCode.go 注释）。
func wireHeaderFor(meta wireMeta, payloadLen int) []byte {
	header := make([]byte, wireHeaderSize)
	binary.LittleEndian.PutUint16(header[0:2], wireMagic)
	header[2] = wireVersion
	header[3] = byte(meta.Command)
	if meta.Bootstrap {
		header[4] |= wireFlagBootstrap
	}
	if meta.FragTotal > 1 {
		header[4] |= wireFlagFragmented
	}
	copy(header[5:5+wireNameSize], meta.Name)
	for i := 5 + len(meta.Name); i < 5+wireNameSize; i++ {
		header[i] = ' '
	}
	binary.LittleEndian.PutUint32(header[12:16], meta.Counter)
	binary.LittleEndian.PutUint16(header[16:18], uint16(payloadLen))
	binary.LittleEndian.PutUint16(header[18:20], meta.FragIndex)
	binary.LittleEndian.PutUint16(header[20:22], meta.FragTotal)
	binary.LittleEndian.PutUint64(header[22:30], meta.MsgID)
	return header
}

// wireAEAD 用 wireKey 的 AES-256 密钥构造 AES-GCM。
func wireAEAD(key wireKey) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key.Key[:])
	if err != nil {
		return nil, fmt.Errorf("%w: cipher setup failed", ErrInvalidArgument)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("%w: AEAD setup failed", ErrInvalidArgument)
	}
	return aead, nil
}

// sealPacket 把一个消息分片封装成完整数据报。
//
//   - AAD 覆盖完整 30 字节包头；bootstrap 包还覆盖包头后的 8 字节随机盐；
//   - nonce = be32(counter) || 8 字节盐（bootstrap 用随机盐，session 用 key.Salt）；
//   - 包头校验规则见 wireMeta.validate；
//   - 编码后总长超过 maxDatagram 返回 ErrPacketTooLarge。
func sealPacket(key wireKey, meta wireMeta, plaintext []byte, maxDatagram int) ([]byte, error) {
	if err := meta.validate(); err != nil {
		return nil, err
	}

	payloadLen := wireTagSize + len(plaintext)
	if meta.Bootstrap {
		payloadLen += wireSaltSize
	}
	total := wireHeaderSize + payloadLen
	if total > maxDatagram {
		return nil, fmt.Errorf("%w: encoded length %d exceeds limit %d",
			ErrPacketTooLarge, total, maxDatagram)
	}
	if total > 0xFFFF {
		return nil, fmt.Errorf("%w: encoded length %d exceeds header field capacity", ErrPacketTooLarge, total)
	}

	var salt [wireSaltSize]byte
	if meta.Bootstrap {
		if _, err := rand.Read(salt[:]); err != nil {
			return nil, fmt.Errorf("%w: entropy source unavailable for bootstrap salt", ErrInvalidArgument)
		}
	} else {
		salt = key.Salt
	}

	header := wireHeaderFor(meta, payloadLen)
	aad := make([]byte, 0, wireHeaderSize+wireSaltSize)
	aad = append(aad, header...)
	if meta.Bootstrap {
		aad = append(aad, salt[:]...)
	}

	var nonce [wireNonceSize]byte
	binary.BigEndian.PutUint32(nonce[:4], meta.Counter)
	copy(nonce[4:], salt[:])

	aead, err := wireAEAD(key)
	if err != nil {
		return nil, err
	}

	out := make([]byte, wireHeaderSize, total)
	copy(out, header)
	if meta.Bootstrap {
		out = append(out, salt[:]...)
	}
	out = aead.Seal(out, nonce[:], plaintext, aad)
	return out, nil
}

// peekWireHeader 在未解密前校验魔数/版本/长度字段/flags，并返回指令与是否握手包。
// 供收发层选择 bootstrap 或 session 密钥；解密仍由 openPacket 完成。
func peekWireHeader(data []byte, n int) (cmd commandCode, bootstrap bool, err error) {
	if n < wireHeaderSize || n > len(data) {
		return 0, false, fmt.Errorf("%w: packet shorter than %d-byte header", ErrMalformedPacket, wireHeaderSize)
	}
	buf := data[:n]
	if binary.LittleEndian.Uint16(buf[0:2]) != wireMagic {
		return 0, false, fmt.Errorf("%w: bad magic", ErrMalformedPacket)
	}
	if buf[2] != wireVersion {
		return 0, false, fmt.Errorf("%w: got %d want %d", ErrVersionMismatch, buf[2], wireVersion)
	}
	flags := buf[4]
	if flags&^byte(wireFlagMask) != 0 {
		return 0, false, fmt.Errorf("%w: unsupported header flags 0x%02x", ErrMalformedPacket, flags)
	}
	if int(binary.LittleEndian.Uint16(buf[16:18])) != n-wireHeaderSize {
		return 0, false, fmt.Errorf("%w: payload length field mismatch", ErrMalformedPacket)
	}
	return commandCode(buf[3]), flags&wireFlagBootstrap != 0, nil
}

// openPacket 解析一个长度为 n 的线格式数据报（data 中第 n 字节之后的内容被忽略）。
//
// 魔数/版本/长度/flags/分片字段/msgID/counter 校验失败分别返回
// ErrMalformedPacket 或 ErrVersionMismatch；AEAD 校验失败返回 ErrAuthFailed。
func openPacket(key wireKey, bootstrap bool, data []byte, n int) (wirePacket, error) {
	if n < 0 || n > len(data) {
		return wirePacket{}, fmt.Errorf("%w: packet length %d outside available buffer [0,%d]",
			ErrInvalidArgument, n, len(data))
	}
	if n < wireHeaderSize {
		return wirePacket{}, fmt.Errorf("%w: packet shorter than %d-byte header",
			ErrMalformedPacket, wireHeaderSize)
	}
	buf := data[:n]
	if binary.LittleEndian.Uint16(buf[0:2]) != wireMagic {
		return wirePacket{}, fmt.Errorf("%w: bad magic", ErrMalformedPacket)
	}
	if buf[2] != wireVersion {
		return wirePacket{}, fmt.Errorf("%w: got %d want %d", ErrVersionMismatch, buf[2], wireVersion)
	}

	flags := buf[4]
	if flags&^byte(wireFlagMask) != 0 {
		return wirePacket{}, fmt.Errorf("%w: unsupported header flags 0x%02x", ErrMalformedPacket, flags)
	}
	isBootstrap := flags&wireFlagBootstrap != 0
	if isBootstrap != bootstrap {
		return wirePacket{}, fmt.Errorf("%w: header bootstrap flag mismatch", ErrMalformedPacket)
	}
	isFragmented := flags&wireFlagFragmented != 0

	payloadLen := int(binary.LittleEndian.Uint16(buf[16:18]))
	if payloadLen != n-wireHeaderSize {
		return wirePacket{}, fmt.Errorf("%w: payload length field %d does not match datagram (%d)",
			ErrMalformedPacket, payloadLen, n-wireHeaderSize)
	}

	cmd := commandCode(buf[3])
	counter := binary.LittleEndian.Uint32(buf[12:16])
	fragIndex := binary.LittleEndian.Uint16(buf[18:20])
	fragTotal := binary.LittleEndian.Uint16(buf[20:22])
	msgID := binary.LittleEndian.Uint64(buf[22:30])

	if fragTotal < 1 || fragIndex >= fragTotal {
		return wirePacket{}, fmt.Errorf("%w: invalid fragment fields index=%d total=%d",
			ErrMalformedPacket, fragIndex, fragTotal)
	}
	if isFragmented != (fragTotal > 1) {
		return wirePacket{}, fmt.Errorf("%w: fragmented flag does not match fragTotal", ErrMalformedPacket)
	}

	if bootstrap {
		if counter != 0 || msgID != 0 || fragTotal != 1 || fragIndex != 0 {
			return wirePacket{}, fmt.Errorf("%w: illegal bootstrap header fields", ErrMalformedPacket)
		}
	} else {
		if counter == 0 {
			return wirePacket{}, fmt.Errorf("%w: session packet counter must be >= 1", ErrMalformedPacket)
		}
		if msgID == 0 {
			return wirePacket{}, fmt.Errorf("%w: session packet msgID must be >= 1", ErrMalformedPacket)
		}
	}

	payload := buf[wireHeaderSize:]
	var salt []byte
	ciphertext := payload
	if bootstrap {
		if len(payload) < wireSaltSize+wireTagSize {
			return wirePacket{}, fmt.Errorf("%w: bootstrap payload shorter than salt plus tag", ErrMalformedPacket)
		}
		salt = payload[:wireSaltSize]
		ciphertext = payload[wireSaltSize:]
	} else if len(payload) < wireTagSize {
		return wirePacket{}, fmt.Errorf("%w: session payload shorter than tag", ErrMalformedPacket)
	}

	aad := buf[:wireHeaderSize]
	nonceSalt := key.Salt[:]
	if bootstrap {
		aad = buf[:wireHeaderSize+wireSaltSize]
		nonceSalt = salt
	}

	var nonce [wireNonceSize]byte
	binary.BigEndian.PutUint32(nonce[:4], counter)
	copy(nonce[4:], nonceSalt)

	aead, err := wireAEAD(key)
	if err != nil {
		return wirePacket{}, err
	}
	plaintext, err := aead.Open(nil, nonce[:], ciphertext, aad)
	if err != nil {
		return wirePacket{}, fmt.Errorf("%w: AEAD verification failed", ErrAuthFailed)
	}

	return wirePacket{
		Command:   cmd,
		Name:      strings.TrimRight(string(buf[5:5+wireNameSize]), " "),
		Counter:   counter,
		MsgID:     msgID,
		FragIndex: fragIndex,
		FragTotal: fragTotal,
		Bootstrap: bootstrap,
		Data:      plaintext,
	}, nil
}

// wirePacket 是解析后的数据报。Name 已去掉右侧空格补位。
type wirePacket struct {
	Command   commandCode
	Name      string
	Counter   uint32
	MsgID     uint64
	FragIndex uint16
	FragTotal uint16
	Bootstrap bool
	Data      []byte
}

// replayWindow 是每会话的 64 位重放窗口（并发安全）。
type replayWindow struct {
	mu     sync.Mutex
	max    uint32
	bitmap uint64
}

func newReplayWindow() *replayWindow { return &replayWindow{} }

// accept 判断 counter 是否可以接受；接受时更新窗口状态并返回 true。
func (w *replayWindow) accept(counter uint32) bool {
	if counter == 0 {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.max == 0 {
		w.max = counter
		w.bitmap = 1
		return true
	}

	diff := int64(counter) - int64(w.max)
	switch {
	case diff > 0:
		if diff >= wireReplayWindowSize {
			w.bitmap = 1
		} else {
			w.bitmap = (w.bitmap << uint(diff)) | 1
		}
		w.max = counter
		return true
	case diff == 0:
		return false
	default:
		behind := -diff
		if behind >= wireReplayWindowSize {
			return false
		}
		bit := uint64(1) << uint(behind)
		if w.bitmap&bit != 0 {
			return false
		}
		w.bitmap |= bit
		return true
	}
}
