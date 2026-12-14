package udp

// 解包入口的 fuzz 测试：任意字节输入不得 panic、不得造成失控的内存分配。
//
// 常规 `go test` 只跑种子语料（很快）；CI 的 nightly job 会实际 fuzz：
//
//	cd udp && go test -run '^$' -fuzz=FuzzPacketDecrypt -fuzztime=60s .
//
// 已知问题：解压没有输出上限（PLAN.md REL-03 的 zip bomb 风险），
// 因此这里把输入显式限制在 64KiB 以内，避免 fuzz 本身把内存打爆。

import (
	"bytes"
	"testing"
)

func FuzzPacketDecrypt(f *testing.F) {
	wire, err := PacketEncoder(CommandPut, "node1", "abcdefg", DefaultSecretKey, []byte("hello"))
	if err != nil {
		f.Fatalf("构造种子失败: %v", err)
	}
	f.Add(wire)
	f.Add([]byte{})
	f.Add(bytes.Repeat([]byte("a"), 15))
	f.Add([]byte("garbage-garbage-garbage-garbage"))
	f.Add(bytes.Repeat([]byte{0xff}, 64))

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 1<<16 {
			return
		}
		pkt, err := PacketDecrypt(DefaultSecretKey, data, len(data))
		if err != nil {
			return
		}
		if pkt == nil {
			t.Fatalf("PacketDecrypt 返回 nil 错误且 nil 包: %q", data)
		}
	})
}
