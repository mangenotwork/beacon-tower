package udp

// v0.0.3 编解码 / 压缩 / 加密的 characterization 测试。
// 只锁定「确实可用」的行为；已知缺陷放在 knownbugs_test.go。

import (
	"bytes"
	"math/rand"
	"testing"
)

const testSecret = "12345678"

func mustEncode(t *testing.T, cmd CommandCode, name, sign string, payload []byte) []byte {
	t.Helper()
	wire, err := PacketEncoder(cmd, name, sign, testSecret, payload)
	if err != nil {
		t.Fatalf("PacketEncoder(%v, %q, %q, %dB) 失败: %v", cmd, name, sign, len(payload), err)
	}
	return wire
}

func TestPacketRoundTrip(t *testing.T) {
	cases := []struct {
		name    string
		cmd     CommandCode
		payload []byte
	}{
		{"空负载", CommandPut, nil},
		{"连接码", CommandConnect, []byte("c")},
		{"小负载", CommandPut, []byte("hello")},
		{"通知", CommandNotice, []byte("notice-body-1234567890")},
		{"1KB可压缩", CommandGet, bytes.Repeat([]byte("abcdef"), 170)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire := mustEncode(t, tc.cmd, "node1", "abcdefg", tc.payload)
			if len(wire) > 555 {
				t.Fatalf("常规负载编码后 wire=%d，超出 UDP 读缓冲约定", len(wire))
			}
			pkt, err := PacketDecrypt(testSecret, wire, len(wire))
			if err != nil {
				t.Fatalf("PacketDecrypt 往返失败: %v", err)
			}
			if pkt.Command != tc.cmd {
				t.Errorf("Command = %#x，期望 %#x", pkt.Command, tc.cmd)
			}
			if pkt.Name != "node1  " {
				t.Errorf("Name = %q，期望 %q（7 字节补位）", pkt.Name, "node1  ")
			}
			if !bytes.Equal(pkt.Data, tc.payload) {
				t.Errorf("Data = %q，期望 %q", pkt.Data, tc.payload)
			}
		})
	}
}

func TestPacketEncoderNameRules(t *testing.T) {
	wire := mustEncode(t, CommandPut, "", "abcdefg", []byte("x"))
	pkt, err := PacketDecrypt(testSecret, wire, len(wire))
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if pkt.Name != "0000000" {
		t.Errorf("空 name 应编码为 %q，实际 %q", "0000000", pkt.Name)
	}

	wire = mustEncode(t, CommandPut, "1234567", "abcdefg", []byte("x"))
	pkt, err = PacketDecrypt(testSecret, wire, len(wire))
	if err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	if pkt.Name != "1234567" {
		t.Errorf("7 字节 name 应原样保留，实际 %q", pkt.Name)
	}

	if _, err = PacketEncoder(CommandPut, "12345678", "abcdefg", testSecret, []byte("x")); err != ErrNmeLengthAbove {
		t.Errorf("8 字节 name 应返回 ErrNmeLengthAbove，实际 %v", err)
	}
}

func TestPacketEncoderSignRules(t *testing.T) {
	for _, tc := range []struct{ sign, want string }{
		{"abcdefg", "abcdefg"},
		{"ab", "0000000"},
		{"", "0000000"},
	} {
		wire := mustEncode(t, CommandPut, "node1", tc.sign, []byte("x"))
		pkt, err := PacketDecrypt(testSecret, wire, len(wire))
		if err != nil {
			t.Fatalf("sign=%q 解密失败: %v", tc.sign, err)
		}
		if pkt.Sign != tc.want {
			t.Errorf("sign=%q 编码为 %q，期望 %q", tc.sign, pkt.Sign, tc.want)
		}
	}
}

func TestPacketDecryptErrorCases(t *testing.T) {
	if _, err := PacketDecrypt(testSecret, nil, 0); err != ErrNonePacket {
		t.Errorf("空包应返回 ErrNonePacket，实际 %v", err)
	}
	if _, err := PacketDecrypt(testSecret, bytes.Repeat([]byte("a"), 14), 14); err != ErrNonePacket {
		t.Errorf("14 字节包应返回 ErrNonePacket，实际 %v", err)
	}
	if _, err := PacketDecrypt(testSecret, bytes.Repeat([]byte("a"), 15), 15); err == nil {
		t.Error("只有头、没有负载的包应解密失败")
	}

	garbage := make([]byte, 64)
	if _, err := rand.New(rand.NewSource(7)).Read(garbage); err != nil {
		t.Fatalf("生成垃圾包失败: %v", err)
	}
	if _, err := PacketDecrypt(testSecret, garbage, len(garbage)); err == nil {
		t.Error("随机垃圾字节应解密失败")
	}

	wire := mustEncode(t, CommandPut, "node1", "abcdefg", []byte("hello"))
	if _, err := PacketDecrypt("87654321", wire, len(wire)); err == nil {
		t.Error("错误密钥应解密失败")
	}
	if _, err := PacketDecrypt(testSecret, wire[:len(wire)-3], len(wire)-3); err == nil {
		t.Error("截断的包应解密失败")
	}
}

func TestZlibRoundTrip(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("a"), bytes.Repeat([]byte("compress-me-"), 100)} {
		compressed := ZlibCompress(payload)
		got, err := ZlibDecompress(compressed)
		if err != nil {
			t.Fatalf("zlib 往返失败: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("zlib 往返数据不一致: got %q want %q", got, payload)
		}
	}
}

func TestGzipRoundTrip(t *testing.T) {
	for _, payload := range [][]byte{nil, []byte("a"), bytes.Repeat([]byte("compress-me-"), 100)} {
		compressed := GzipCompress(payload)
		got, err := GzipDecompress(compressed)
		if err != nil {
			t.Fatalf("gzip 往返失败: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Errorf("gzip 往返数据不一致: got %q want %q", got, payload)
		}
	}
}

func TestDESECBRoundTrip(t *testing.T) {
	key := []byte("12345678")
	for _, payload := range [][]byte{nil, []byte("hello"), bytes.Repeat([]byte("des"), 100)} {
		enc := DesECBEncrypt(payload, key)
		got := DesECBDecrypt(enc, key)
		if !bytes.Equal(got, payload) {
			t.Errorf("DES-ECB 往返数据不一致: got %q want %q", got, payload)
		}
	}
}

func TestDESECBInvalidKeyAndData(t *testing.T) {
	// 7 字节密钥：des.NewCipher 返回错误，函数返回 nil 而不 panic。
	if got := DesECBEncrypt([]byte("hello"), []byte("1234567")); got != nil {
		t.Error("非法密钥的加密结果应为 nil")
	}
	if got := DesECBDecrypt([]byte("hello"), []byte("1234567")); got != nil {
		t.Error("非法密钥的解密结果应为 nil")
	}
	// 空数据解密不能 panic（pkcs5UnPadding 依赖 recover 兜底）。
	if got := DesECBDecrypt(nil, []byte("12345678")); got != nil {
		t.Errorf("空数据解密应返回 nil，实际 %q", got)
	}
	// 非法密文（尾部填充字节越界）不能 panic。
	if got := DesECBDecrypt(bytes.Repeat([]byte{0xff}, 16), []byte("12345678")); got != nil {
		t.Logf("非法密文解密返回 %q（不 panic 即可）", got)
	}
}

type jsonSample struct {
	A string `json:"a"`
	B int    `json:"b"`
}

func TestJSONObjByteRoundTrip(t *testing.T) {
	in := jsonSample{A: "hello", B: 42}
	b, err := ObjToByte(in)
	if err != nil {
		t.Fatalf("ObjToByte: %v", err)
	}
	var out jsonSample
	if err := ByteToObj(b, &out); err != nil {
		t.Fatalf("ByteToObj: %v", err)
	}
	if out != in {
		t.Errorf("JSON 往返不一致: got %+v want %+v", out, in)
	}
	if err := ByteToObj([]byte("not-json"), &out); err == nil {
		t.Error("非法 JSON 应返回错误")
	}
}
