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

// 线格式固定尺寸与密钥派生标签。
const (
	wireNameSize         = 7  // 包头内 name 字段字节数（不足空格补位）
	wireNonceSize        = 12 // AES-GCM nonce：4 字节 counter（大端）|| 8 字节盐
	wireReplayWindowSize = 64 // 重放窗口宽度（按 counter 计数）

	wireBootstrapLabel = "beacon-tower/bootstrap-v1"
	wireSessionLabel   = "beacon-tower/session-v1"
)

// wireKey 是一把线格式密钥及其 GCM nonce 盐。
//
// 对 session 包，Salt 固定为 serverSalt；对 bootstrap 包，nonce 盐来自
// 包头之后的随机盐（wireKey.Salt 不参与），因此 bootstrapKeyFromSecret
// 返回的 Salt 为零值。字段均为定长数组，错误信息中不会出现密钥或盐的内容。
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

// wireHeaderFor 构造固定 15 字节包头：
// command | name(7B，空格补位) | counter(uint32 小端) | flags | reserved(必须为 0)。
func wireHeaderFor(cmd commandCode, name string, counter uint32, bootstrap bool) []byte {
	header := make([]byte, wireHeaderSize)
	header[0] = byte(cmd)
	copy(header[1:1+wireNameSize], name)
	for i := 1 + len(name); i < 1+wireNameSize; i++ {
		header[i] = ' '
	}
	binary.LittleEndian.PutUint32(header[8:12], counter)
	if bootstrap {
		header[12] = wireFlagBootstrap
	}
	return header
}

// wireAEAD 用 wireKey 的 AES-256 密钥构造 AES-GCM。
// 密钥长度固定为 32 字节，因此这里的分支实际上不可达，仅作防御。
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

// sealPacket 把一个负载封装成完整的线格式数据报。
//
//   - AAD 覆盖完整 15 字节包头；bootstrap 包还覆盖包头后的 8 字节随机盐；
//   - nonce = be32(counter) || 8 字节盐（bootstrap 用随机盐，session 用 key.Salt）；
//   - bootstrap 包头 counter 必须为 0，session 包头 counter 必须 >= 1；
//   - 编码后总长超过 maxDatagram 返回 ErrPacketTooLarge。
func sealPacket(key wireKey, bootstrap bool, cmd commandCode, name string, counter uint32,
	plaintext []byte, maxDatagram int) ([]byte, error) {

	if len(name) > wireNameSize {
		return nil, fmt.Errorf("%w: name length %d exceeds %d bytes",
			ErrInvalidArgument, len(name), wireNameSize)
	}
	if bootstrap {
		if counter != 0 {
			return nil, fmt.Errorf("%w: bootstrap packet counter must be 0", ErrMalformedPacket)
		}
	} else if counter == 0 {
		return nil, fmt.Errorf("%w: session packet counter must be >= 1", ErrMalformedPacket)
	}

	payloadLen := wireTagSize + len(plaintext)
	if bootstrap {
		payloadLen += wireSaltSize
	}
	total := wireHeaderSize + payloadLen
	if total > maxDatagram {
		return nil, fmt.Errorf("%w: encoded length %d exceeds limit %d",
			ErrPacketTooLarge, total, maxDatagram)
	}

	var salt [wireSaltSize]byte
	if bootstrap {
		if _, err := rand.Read(salt[:]); err != nil {
			// 不包含任何凭据材料，只描述随机源故障。
			return nil, fmt.Errorf("%w: entropy source unavailable for bootstrap salt",
				ErrInvalidArgument)
		}
	} else {
		salt = key.Salt
	}

	header := wireHeaderFor(cmd, name, counter, bootstrap)
	aad := make([]byte, 0, wireHeaderSize+wireSaltSize)
	aad = append(aad, header...)
	if bootstrap {
		aad = append(aad, salt[:]...)
	}

	var nonce [wireNonceSize]byte
	binary.BigEndian.PutUint32(nonce[:4], counter)
	copy(nonce[4:], salt[:])

	aead, err := wireAEAD(key)
	if err != nil {
		return nil, err
	}

	// 先放包头（bootstrap 再放随机盐），再由 Seal 追加密文与 tag。
	out := make([]byte, wireHeaderSize, total)
	copy(out, header)
	if bootstrap {
		out = append(out, salt[:]...)
	}
	out = aead.Seal(out, nonce[:], plaintext, aad)
	return out, nil
}

// openPacket 解析一个长度为 n 的线格式数据报（data 中第 n 字节之后的内容被忽略）。
//
// 包头格式、flags、reserved、counter 与长度校验失败返回 ErrMalformedPacket；
// bootstrap 标志与调用方参数不一致返回 ErrMalformedPacket；AEAD 校验失败
// 返回 ErrAuthFailed。n 越界属于参数非法，返回 ErrInvalidArgument。
func openPacket(key wireKey, bootstrap bool, data []byte, n int) (wirePacket, error) {
	if n < 0 || n > len(data) {
		return wirePacket{}, fmt.Errorf("%w: packet length %d outside available buffer [0,%d]",
			ErrInvalidArgument, n, len(data))
	}
	buf := data[:n]
	if len(buf) < wireHeaderSize {
		return wirePacket{}, fmt.Errorf("%w: packet shorter than %d-byte header",
			ErrMalformedPacket, wireHeaderSize)
	}

	flags := buf[12]
	// 只允许 flags 为 0 或 bit0（bootstrap），其余位必须为 0。
	if flags != 0 && flags != wireFlagBootstrap {
		return wirePacket{}, fmt.Errorf("%w: unsupported header flags 0x%02x", ErrMalformedPacket, flags)
	}
	if buf[13] != 0 || buf[14] != 0 {
		return wirePacket{}, fmt.Errorf("%w: reserved header bytes must be zero", ErrMalformedPacket)
	}
	isBootstrap := flags&wireFlagBootstrap != 0
	if isBootstrap != bootstrap {
		return wirePacket{}, fmt.Errorf("%w: header bootstrap flag mismatch", ErrMalformedPacket)
	}

	counter := binary.LittleEndian.Uint32(buf[8:12])
	if bootstrap {
		if counter != 0 {
			return wirePacket{}, fmt.Errorf("%w: bootstrap packet counter must be 0", ErrMalformedPacket)
		}
	} else if counter == 0 {
		return wirePacket{}, fmt.Errorf("%w: session packet counter must be >= 1", ErrMalformedPacket)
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
		// 不转发底层错误内容，避免泄漏额外信息；统一映射为认证失败。
		return wirePacket{}, fmt.Errorf("%w: AEAD verification failed", ErrAuthFailed)
	}

	return wirePacket{
		Command:   commandCode(buf[0]),
		Name:      strings.TrimRight(string(buf[1:1+wireNameSize]), " "),
		Counter:   counter,
		Bootstrap: bootstrap,
		Data:      plaintext,
	}, nil
}

// wirePacket 是解析后的数据报。Name 已去掉右侧空格补位。
type wirePacket struct {
	Command   commandCode
	Name      string
	Counter   uint32
	Bootstrap bool
	Data      []byte
}

// replayWindow 是每会话的 64 位重放窗口（并发安全）。
//
// bitmap 的第 i 位表示 max-i 号 counter 已经出现过（bit0 即 max 本身）。
type replayWindow struct {
	mu     sync.Mutex
	max    uint32
	bitmap uint64
}

// newReplayWindow 返回一个空的重放窗口。
func newReplayWindow() *replayWindow {
	return &replayWindow{}
}

// accept 判断 counter 是否可以接受；接受时更新窗口状态并返回 true。
//
// 规则：counter 为 0 拒绝；已出现过拒绝；落后窗口 >= 64 拒绝；窗口内未见过的
// 乱序包接受；超前包接受并滑动窗口。实现加锁，可被多 goroutine 并发调用。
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
