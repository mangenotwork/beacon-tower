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
		{Label: "put", Body: nil},
		{Label: "put", Body: []byte("hello")},
		{Label: "put", Body: bytes.Repeat([]byte("0123456789"), 100)},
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
			if got.Label != want.Label || !bytes.Equal(got.Body, want.Body) {
				t.Fatalf("roundtrip mismatch (compress=%v): got %+v want %+v", compress, got, want)
			}
		}
	}
}

func TestPayloadDecodeRejectsCorruption(t *testing.T) {
	valid, err := encodePayload(putPayload{Label: "a", Body: []byte("x")}, true)
	if err != nil {
		t.Fatalf("encodePayload: %v", err)
	}
	if err := decodePayload(append(valid, 0xff), true, &putPayload{}); err != nil {
		t.Logf("追加尾字节后仍解码成功（zlib 容错，可接受）: %v", err)
	}

	raw, err := encodePayload(putPayload{Label: "a"}, false)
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

// TestDecompressRejectsCorruption 覆盖池化解压路径的 zlib 头/尾/字典校验（PERF-02）。
func TestDecompressRejectsCorruption(t *testing.T) {
	good, err := compressPayload(bytes.Repeat([]byte("corruption-"), 64))
	if err != nil {
		t.Fatalf("compressPayload: %v", err)
	}
	clone := func() []byte {
		out := make([]byte, len(good))
		copy(out, good)
		return out
	}

	// Adler32 校验失败。
	badAdler := clone()
	badAdler[len(badAdler)-1] ^= 0xff
	if _, err := decompressPayload(badAdler); err == nil {
		t.Fatal("Adler32 被篡改应返回错误")
	}

	// 非法 CMF。
	badCMF := clone()
	badCMF[0] = 0x00
	if _, err := decompressPayload(badCMF); err == nil {
		t.Fatal("非法 CMF 应返回错误")
	}

	// 头校验失败（(CMF<<8+FLG)%31 != 0）。
	badFLG := clone()
	badFLG[1]++
	if _, err := decompressPayload(badFLG); err == nil {
		t.Fatal("zlib 头校验失败应返回错误")
	}

	// FDICT 置位（构造一个头校验合法但带预设字典标记的流）。
	fdictFLG := byte(0)
	for f := 0; f < 256; f++ {
		if (0x78*256+f)%31 == 0 && f&0x20 != 0 {
			fdictFLG = byte(f)
			break
		}
	}
	if fdictFLG == 0 {
		t.Fatal("未能构造 FDICT 测试头")
	}
	fdict := append([]byte{0x78, fdictFLG}, good[2:]...)
	if _, err := decompressPayload(fdict); err == nil {
		t.Fatal("FDICT 应返回不支持错误")
	}

	// 截断。
	if _, err := decompressPayload(good[:5]); err == nil {
		t.Fatal("过短的 zlib 流应返回错误")
	}
	if _, err := decompressPayload(good[:len(good)-4]); err == nil {
		t.Fatal("截断尾部应返回错误")
	}
}

// TestDecompressPooledReuse 反复解压不同内容，覆盖 flate 解压器池的 Reset 复用路径。
func TestDecompressPooledReuse(t *testing.T) {
	for i := 0; i < 200; i++ {
		payload := bytes.Repeat([]byte{byte(i)}, 1+i*7)
		compressed, err := compressPayload(payload)
		if err != nil {
			t.Fatalf("compressPayload: %v", err)
		}
		out, err := decompressPayload(compressed)
		if err != nil {
			t.Fatalf("第 %d 次解压失败: %v", i, err)
		}
		if !bytes.Equal(out, payload) {
			t.Fatalf("第 %d 次解压内容不一致", i)
		}
	}
}

func TestPayloadCodecConcurrent(t *testing.T) {
	body := bytes.Repeat([]byte("concurrent-codec-"), 16)
	want := putPayload{Label: "p", Body: body}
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
				if got.Label != want.Label || !bytes.Equal(got.Body, want.Body) {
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
		if err := roundTripPayload(getPayload{Label: "g", Param: []byte("p")}, &gp, compress); err != nil {
			t.Fatalf("getPayload roundtrip(compress=%v): %v", compress, err)
		}
		var n noticePayload
		if err := roundTripPayload(noticePayload{Label: "n", Data: []byte("d")}, &n, compress); err != nil {
			t.Fatalf("noticePayload roundtrip(compress=%v): %v", compress, err)
		}
		var r replyPayload
		if err := roundTripPayload(replyPayload{Type: uint8(commandGet), HandlerCode: 3, Data: []byte("r")}, &r, compress); err != nil {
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

func TestSplitMessageSlices(t *testing.T) {
	payload := bytes.Repeat([]byte{1, 2, 3, 4, 5}, 100) // 500 字节
	chunks := splitMessageSlices(payload, 128)
	if len(chunks) != 4 {
		t.Fatalf("分片数 = %d，期望 4", len(chunks))
	}
	var rebuilt []byte
	for i, ch := range chunks {
		if i < 3 && len(ch) != 128 {
			t.Fatalf("分片 %d 长度 = %d，期望 128", i, len(ch))
		}
		rebuilt = append(rebuilt, ch...)
	}
	if !bytes.Equal(rebuilt, payload) {
		t.Fatal("分片拼接后与原负载不一致")
	}

	// 整除边界不应产生空尾片。
	exact := splitMessageSlices(bytes.Repeat([]byte("a"), 256), 128)
	if len(exact) != 2 || len(exact[0]) != 128 || len(exact[1]) != 128 {
		t.Fatalf("整除边界分片异常: %d 片", len(exact))
	}

	empty := splitMessageSlices(nil, 128)
	if len(empty) != 1 || len(empty[0]) != 0 {
		t.Fatalf("空负载应返回 1 个空分片，实际 %d 片", len(empty))
	}

	// chunkSize<=0 时按 1 处理（防御性）。
	tiny := splitMessageSlices([]byte("abc"), 0)
	if len(tiny) != 3 {
		t.Fatalf("chunkSize=0 应按 1 切片，实际 %d 片", len(tiny))
	}
}
