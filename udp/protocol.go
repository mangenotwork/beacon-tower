package udp

// 负载编解码：JSON 序列化 + 可选 zlib 压缩（PLAN.md C12：错误必须返回，不吞）。
//
// msgID / 分片信息在线格式包头中（REL-05），负载只承载业务字段。
// zlib 压缩器通过 sync.Pool 复用；解压设置输出上限，防 zip bomb。

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

const maxDecompressedSize = 1 << 20 // 1 MiB

var zlibWriterPool = sync.Pool{
	New: func() interface{} {
		w, err := zlib.NewWriterLevel(io.Discard, zlib.BestSpeed)
		if err != nil {
			panic("beacon-tower: 初始化 zlib writer 失败: " + err.Error())
		}
		return w
	},
}

func compressPayload(src []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := zlibWriterPool.Get().(*zlib.Writer)
	w.Reset(&buf)
	_, werr := w.Write(src)
	cerr := w.Close()
	zlibWriterPool.Put(w)
	if werr != nil {
		return nil, fmt.Errorf("%w: zlib 写入失败: %v", ErrMalformedPacket, werr)
	}
	if cerr != nil {
		return nil, fmt.Errorf("%w: zlib 结束流失败: %v", ErrMalformedPacket, cerr)
	}
	return buf.Bytes(), nil
}

func decompressPayload(src []byte) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, fmt.Errorf("%w: zlib 打开失败: %v", ErrMalformedPacket, err)
	}
	defer func() { _ = zr.Close() }()

	var buf bytes.Buffer
	lr := io.LimitReader(zr, maxDecompressedSize+1)
	n, err := io.Copy(&buf, lr)
	if err != nil {
		return nil, fmt.Errorf("%w: zlib 解压失败: %v", ErrMalformedPacket, err)
	}
	if n > maxDecompressedSize {
		return nil, fmt.Errorf("%w: 解压后超过 %d 字节", ErrMalformedPacket, maxDecompressedSize)
	}
	return buf.Bytes(), nil
}

// encodePayload 把结构体编码为消息负载：JSON → (可选) zlib。
func encodePayload(v interface{}, compress bool) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: JSON 编码失败: %v", ErrMalformedPacket, err)
	}
	if !compress {
		return raw, nil
	}
	return compressPayload(raw)
}

// decodePayload 把重组后的完整负载解码到结构体：(可选) zlib → JSON。
func decodePayload(data []byte, compress bool, v interface{}) error {
	raw := data
	if compress {
		var err error
		raw, err = decompressPayload(data)
		if err != nil {
			return err
		}
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%w: JSON 解码失败: %v", ErrMalformedPacket, err)
	}
	return nil
}

// splitMessageSlices 把消息负载切成不超过 chunkSize 的分片；空负载返回一个空分片。
// 返回的是 payload 的子切片（只读使用，不做深拷贝）。
func splitMessageSlices(payload []byte, chunkSize int) [][]byte {
	if chunkSize < 1 {
		chunkSize = 1
	}
	if len(payload) == 0 {
		return [][]byte{make([]byte, 0)}
	}
	n := (len(payload) + chunkSize - 1) / chunkSize
	out := make([][]byte, 0, n)
	for start := 0; start < len(payload); start += chunkSize {
		end := start + chunkSize
		if end > len(payload) {
			end = len(payload)
		}
		out = append(out, payload[start:end])
	}
	return out
}

// ---- 线格式负载结构（内部协议，不导出：PLAN.md C13）----
// 消息 ID 与分片信息在包头，负载里不再重复。

type putPayload struct {
	Label string `json:"label"`
	Body  []byte `json:"body"`
}

type getPayload struct {
	Label string `json:"label"`
	Param []byte `json:"param,omitempty"`
}

type noticePayload struct {
	Label string `json:"label"`
	Data  []byte `json:"data"`
}

type replyPayload struct {
	Type        uint8  `json:"type"`
	StateCode   uint8  `json:"state_code"`
	HandlerCode int    `json:"handler_code,omitempty"`
	Data        []byte `json:"data,omitempty"`
}

type connectRequestPayload struct {
	Code        string `json:"code"`
	ClientNonce []byte `json:"client_nonce"` // challenge-response：服务端必须在应答中回显（SEC-03/06）
}

type connectReplyPayload struct {
	ClientNonce []byte `json:"client_nonce"`
	SessionSalt []byte `json:"session_salt"`
	ServerName  string `json:"server_name,omitempty"`
}
