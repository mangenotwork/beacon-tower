package udp

// fuzz：AEAD 解包与负载解码的健壮性（任意字节输入不得 panic、不得失控分配）。
//
// 常规 `go test` 只跑种子语料；CI nightly 会实际 fuzz：
//
//	cd udp && go test -run '^$' -fuzz=FuzzOpenPacketSession -fuzztime=60s .

import (
	"testing"
)

func fuzzSessionKey(f *testing.F) wireKey {
	f.Helper()
	salt := make([]byte, wireSaltSize)
	for i := range salt {
		salt[i] = byte(i + 1)
	}
	key, err := sessionKeyFromSecret(testSecret, salt)
	if err != nil {
		f.Fatalf("sessionKeyFromSecret: %v", err)
	}
	return key
}

func FuzzOpenPacketSession(f *testing.F) {
	key := fuzzSessionKey(f)
	payload := []byte("hello-fuzz-payload")
	wire, err := sealPacket(key, wireMeta{Command: commandPut, Name: "node1", Counter: 1, MsgID: 1, FragTotal: 1}, payload, defaultMaxDatagram)
	if err != nil {
		f.Fatalf("sealPacket: %v", err)
	}
	f.Add(wire)
	f.Add([]byte{})
	f.Add(make([]byte, wireHeaderSize))
	f.Add([]byte("garbage-garbage-garbage"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		pkt, err := openPacket(key, false, data, len(data))
		if err != nil {
			return
		}
		if pkt.Counter == 0 {
			t.Fatalf("session 包 counter 不应为 0")
		}
	})
}

func FuzzOpenPacketBootstrap(f *testing.F) {
	key := bootstrapKeyFromSecret(testSecret)
	wire, err := sealPacket(key, wireMeta{Command: commandConnect, Name: "node1", FragTotal: 1, Bootstrap: true}, []byte("connect-code"), defaultMaxDatagram)
	if err != nil {
		f.Fatalf("sealPacket: %v", err)
	}
	f.Add(wire)
	f.Add([]byte{})
	f.Add(make([]byte, wireHeaderSize+wireSaltSize))
	f.Add([]byte("garbage-garbage-garbage"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		pkt, err := openPacket(key, true, data, len(data))
		if err != nil {
			return
		}
		if !pkt.Bootstrap {
			t.Fatalf("bootstrap 包解析结果 Bootstrap=false")
		}
	})
}

func FuzzDecodePayload(f *testing.F) {
	valid, err := encodePayload(putPayload{Label: "put", Body: []byte("x")}, true)
	if err != nil {
		f.Fatalf("encodePayload: %v", err)
	}
	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte("not-json"))
	f.Add([]byte{0x78, 0x9c, 0x00, 0x00})

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		var dst putPayload
		// 允许返回错误；唯一要求是不 panic、不因压缩炸弹 OOM（解压有 1MiB 上限）。
		_ = decodePayload(data, true, &dst)
	})
}
