package udp

import (
	"bytes"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

// 负载编解码：JSON 序列化 + 可选 zlib 压缩（PLAN.md C12：错误必须返回，不吞）。
//
// zlib 压缩器通过 sync.Pool 复用，解决基线里「每条消息新建 writer 固定分配约 800KB」
// 的性能问题（docs/bench-baseline.md §2）；解压设置输出上限，防 zip bomb。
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
	// 多读 1 字节用于判断是否超过上限。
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

// encodePayload 把结构体编码为负载：JSON → (可选) zlib。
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

// decodePayload 把负载解码到结构体：(可选) zlib → JSON。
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

// ---- 线格式负载结构（内部协议，不导出：PLAN.md C13）----

type putPayload struct {
	Label string `json:"label"`
	ID    int64  `json:"id"`
	Body  []byte `json:"body"`
}

type getPayload struct {
	Label string `json:"label"`
	ID    int64  `json:"id"`
	Param []byte `json:"param,omitempty"`
	Data  []byte `json:"data,omitempty"`
}

type noticePayload struct {
	Label string `json:"label"`
	ID    int64  `json:"id"`
	Data  []byte `json:"data"`
}

type replyPayload struct {
	Type        uint8  `json:"type"`
	ID          int64  `json:"id"`
	StateCode   uint8  `json:"state_code"`
	HandlerCode int    `json:"handler_code,omitempty"`
	Data        []byte `json:"data,omitempty"`
}

type connectReplyPayload struct {
	SessionSalt []byte `json:"session_salt"`
}
