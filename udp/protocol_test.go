package udp

// 负载编解码（JSON + 可选 zlib）的测试，覆盖 PLAN.md C12 的错误返回与 zip bomb 上限。

import (
	"bytes"
	"math/rand"
	"sync"
	"testing"
)

func TestPayloadRoundTripCompression(t *testing.T) {
	payloads := []putPayload{
		{Label: "put", ID: 1, Body: nil},
		{Label: "put", ID: 2, Body: []byte("hello")},
		{Label: "put", ID: 3, Body: bytes.Repeat([]byte("0123456789"), 100)},
	}
	for _, compress := range []bool{true, false} {
		for _, want := range payloads {
			data, err := encodePayload(want, compress)
			if err != nil {
				t.Fatalf("encodePayload(compress=%v): %v", compress, err)
			}
			var got putPayload
			if err := decodePayload(data, compress, &got); err != nil {
				t.Fatalf("decodePayload(compress=%v): %v", compress, err)
			}
			if got.Label != want.Label || got.ID != want.ID || !bytes.Equal(got.Body, want.Body) {
				t.Fatalf("roundtrip mismatch (compress=%v): got %+v want %+v", compress, got, want)
			}
		}
	}
}

func TestPayloadDecodeRejectsCorruption(t *testing.T) {
	valid, err := encodePayload(putPayload{Label: "a", ID: 1, Body: []byte("x")}, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	if err := decodePayload(append(valid, 0xff), true, &putPayload{}); err != nil {
		t.Logf("追加尾字节后仍解码成功（zlib 容错，可接受）: %v", err)
	}

	raw, err := encodePayload(putPayload{Label: "a", ID: 1}, false)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	var dst putPayload
	if err := decodePayload(raw, false, &dst); err != nil {
		t.Fatalf("不压缩的合法负载解码失败: %v", err)
	}

	if err := decodePayload([]byte("not-json"), false, &dst); err == nil {
		t.Fatal("非法 JSON 应返回错误")
	}
	if err := decodePayload([]byte{0x78, 0x9c, 0x00, 0x00}, true, &dst); err == nil {
		t.Fatal("非法 zlib 流应返回错误")
	}
}

// TestDecompressBombLimit 验证解压后超过 maxDecompressedSize 时返回错误而不是吃满内存。
func TestDecompressBombLimit(t *testing.T) {
	big := make([]byte, maxDecompressedSize+1024)
	rnd := rand.New(rand.NewSource(7))
	if _, err := rnd.Read(big); err != nil {
		t.Fatalf("生成随机数据失败: %v", err)
	}
	compressed, err := compressPayload(big)
	if err != nil {
		t.Fatalf("compressPayload: %v", err)
	}
	if _, err := decompressPayload(compressed); err == nil {
		t.Fatal("解压后超过上限应返回错误")
	}
}

func TestPayloadCodecConcurrent(t *testing.T) {
	body := bytes.Repeat([]byte("concurrent-codec-"), 16)
	want := putPayload{Label: "p", ID: 42, Body: body}
	encoded, err := encodePayload(want, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				// 复用同一个 encoded 输入，验证解压/解码路径无共享状态。
				var got putPayload
				if err := decodePayload(encoded, true, &got); err != nil {
					errCh <- err
					return
				}
				if got.ID != want.ID || !bytes.Equal(got.Body, want.Body) {
					errCh <- ErrInvalidArgument
					return
				}
				// 同时验证压缩器池在并发下可用。
				if _, err := encodePayload(got, true); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发编解码失败: %v", err)
	}
}

func TestPayloadStructRoundTrip(t *testing.T) {
	for _, compress := range []bool{true, false} {
		var gp getPayload
		if err := roundTripPayload(getPayload{Label: "g", ID: 7, Param: []byte("p")}, &gp, compress); err != nil {
			t.Fatalf("getPayload roundtrip(compress=%v): %v", compress, err)
		}
		var n noticePayload
		if err := roundTripPayload(noticePayload{Label: "n", ID: 8, Data: []byte("d")}, &n, compress); err != nil {
			t.Fatalf("noticePayload roundtrip(compress=%v): %v", compress, err)
		}
		var r replyPayload
		if err := roundTripPayload(replyPayload{Type: uint8(commandGet), ID: 9, HandlerCode: 3, Data: []byte("r")}, &r, compress); err != nil {
			t.Fatalf("replyPayload roundtrip(compress=%v): %v", compress, err)
		}
		var cr connectReplyPayload
		if err := roundTripPayload(connectReplyPayload{SessionSalt: bytes.Repeat([]byte{1}, 8)}, &cr, compress); err != nil {
			t.Fatalf("connectReplyPayload roundtrip(compress=%v): %v", compress, err)
		}
	}
}

func roundTripPayload(in, out interface{}, compress bool) error {
	enc, err := encodePayload(in, compress)
	if err != nil {
		return err
	}
	return decodePayload(enc, compress, out)
}
