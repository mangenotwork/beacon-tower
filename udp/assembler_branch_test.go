package udp

// 本文件补测 udp/assembler.go 的防御性与异常分支，不修改任何已有测试或源码。
// 只使用显式传入的 now，不读系统时钟，因此不依赖 sleep、可重复运行。

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// TestAssemblerBranch_ConfigNormalization 覆盖 newAssembler 对零值/负值/超上限配置的归一化，
// 并验证归一化后的实例确实可用（而不是只改了字段）。
func TestAssemblerBranch_ConfigNormalization(t *testing.T) {
	now := time.Unix(12000, 0)

	t.Run("zero config falls back to defaults", func(t *testing.T) {
		a := newAssembler(assemblyConfig{})
		// 契约要求 >=1 的只有 Timeout 之外的字段；Timeout=0 不参与归一化。
		if a.cfg.Timeout != 0 {
			t.Fatalf("zero config Timeout = %v, want 0 (Timeout must not be normalized)", a.cfg.Timeout)
		}
		if a.cfg.MaxStates != defaultAssemblyMaxStates ||
			a.cfg.MaxBytes != defaultAssemblyMaxBytes ||
			a.cfg.MaxFragments != defaultAssemblyMaxFragments {
			t.Fatalf("zero config not normalized: %+v", a.cfg)
		}

		// 单分片仍立即完成。
		complete, data, err := a.add(1, 0, 1, []byte("single"), now)
		if err != nil || !complete || !bytes.Equal(data, []byte("single")) {
			t.Fatalf("single fragment after normalization: complete=%v data=%q err=%v", complete, data, err)
		}
		if a.states() != 0 || a.bytes() != 0 {
			t.Fatalf("single fragment must not occupy state: states=%d bytes=%d", a.states(), a.bytes())
		}

		// 多分片组装同样可用（默认 MaxStates/MaxBytes 足够容纳）。
		if _, _, err := a.add(2, 1, 2, []byte("world"), now); err != nil {
			t.Fatalf("add frag 1/2: %v", err)
		}
		if a.states() != 1 || a.bytes() != int64(len("world")) {
			t.Fatalf("after frag 1/2: states=%d bytes=%d", a.states(), a.bytes())
		}
		complete, data, err = a.add(2, 0, 2, []byte("hello"), now)
		if err != nil || !complete || !bytes.Equal(data, []byte("helloworld")) {
			t.Fatalf("complete after normalization: complete=%v data=%q err=%v", complete, data, err)
		}

		// 默认 MaxFragments 必须真正生效：超过默认值被拒绝。
		if _, _, err := a.add(3, 0, uint16(defaultAssemblyMaxFragments+1), []byte("x"), now); !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("fragTotal over default MaxFragments: err=%v, want ErrMalformedPacket", err)
		}
		if a.states() != 0 || a.bytes() != 0 {
			t.Fatalf("rejected fragment cached state: states=%d bytes=%d", a.states(), a.bytes())
		}
	})

	t.Run("negative config falls back to defaults", func(t *testing.T) {
		a := newAssembler(assemblyConfig{
			Timeout:      time.Hour,
			MaxStates:    -3,
			MaxBytes:     -1024,
			MaxFragments: -9,
		})
		if a.cfg.Timeout != time.Hour {
			t.Fatalf("Timeout = %v, want %v (positive value must be kept)", a.cfg.Timeout, time.Hour)
		}
		if a.cfg.MaxStates != defaultAssemblyMaxStates ||
			a.cfg.MaxBytes != defaultAssemblyMaxBytes ||
			a.cfg.MaxFragments != defaultAssemblyMaxFragments {
			t.Fatalf("negative config not normalized: %+v", a.cfg)
		}

		complete, data, err := a.add(11, 0, 1, []byte("ok"), now)
		if err != nil || !complete || !bytes.Equal(data, []byte("ok")) {
			t.Fatalf("single fragment: complete=%v data=%q err=%v", complete, data, err)
		}
		if _, _, err := a.add(12, 1, 2, []byte("cd"), now); err != nil {
			t.Fatalf("add frag 1/2: %v", err)
		}
		complete, data, err = a.add(12, 0, 2, []byte("ab"), now)
		if err != nil || !complete || !bytes.Equal(data, []byte("abcd")) {
			t.Fatalf("two-fragment completion: complete=%v data=%q err=%v", complete, data, err)
		}
	})

	t.Run("fragment limit clamped to uint16 total", func(t *testing.T) {
		const overCap = maxAssemblyFragmentTotal + 1000
		a := newAssembler(assemblyConfig{
			Timeout:      time.Minute,
			MaxStates:    2,
			MaxBytes:     4096,
			MaxFragments: overCap,
		})
		if a.cfg.MaxFragments != maxAssemblyFragmentTotal {
			t.Fatalf("MaxFragments = %d, want clamp to %d", a.cfg.MaxFragments, maxAssemblyFragmentTotal)
		}
		// 未超范围的其它字段不应被改动。
		if a.cfg.MaxStates != 2 || a.cfg.MaxBytes != 4096 {
			t.Fatalf("clamp touched unrelated fields: %+v", a.cfg)
		}

		// fragTotal 为 uint16，65535 是硬上限：clamp 之后必须被接受。
		if _, _, err := a.add(13, 0, uint16(maxAssemblyFragmentTotal), []byte("x"), now); err != nil {
			t.Fatalf("fragTotal=%d rejected after clamp: %v", maxAssemblyFragmentTotal, err)
		}
		if a.states() != 1 || a.bytes() != 1 {
			t.Fatalf("after clamped add: states=%d bytes=%d", a.states(), a.bytes())
		}
		a.reset()
		if a.states() != 0 || a.bytes() != 0 {
			t.Fatalf("reset after clamped add: states=%d bytes=%d", a.states(), a.bytes())
		}
	})
}

// TestAssemblerBranch_NilReceiverDefensive 覆盖汇编器的 nil 接收者防御：全部返回零值而不是 panic。
func TestAssemblerBranch_NilReceiverDefensive(t *testing.T) {
	var a *assembler
	now := time.Unix(13000, 0)

	if _, _, err := a.add(1, 0, 1, []byte("x"), now); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("nil assembler add error = %v, want ErrMalformedPacket", err)
	}
	if got := a.prune(now); got != 0 {
		t.Fatalf("nil assembler prune = %d, want 0", got)
	}
	if got := a.states(); got != 0 {
		t.Fatalf("nil assembler states = %d, want 0", got)
	}
	if got := a.bytes(); got != 0 {
		t.Fatalf("nil assembler bytes = %d, want 0", got)
	}
	a.reset() // 必须安全返回，不得 panic
}

// TestAssemblerBranch_ZeroValueInitLocked 覆盖 initLocked 对 pending/order 缺失时的补全。
func TestAssemblerBranch_ZeroValueInitLocked(t *testing.T) {
	now := time.Unix(14000, 0)

	// 完全零值：initLocked 会先补齐内部容器，随后未归一化的 cfg 拒绝分片（不 panic）。
	zero := &assembler{}
	if _, _, err := zero.add(5, 0, 1, []byte("x"), now); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("zero-value assembler add error = %v, want ErrMalformedPacket", err)
	}
	if zero.states() != 0 || zero.bytes() != 0 {
		t.Fatalf("zero-value assembler counters: states=%d bytes=%d", zero.states(), zero.bytes())
	}
	if got := zero.prune(now); got != 0 {
		t.Fatalf("zero-value assembler prune = %d, want 0", got)
	}

	// 只缺内部容器、配置有效：initLocked 之后必须能完成多分片组装。
	a := &assembler{cfg: assemblyConfig{Timeout: time.Hour, MaxStates: 4, MaxBytes: 1 << 10, MaxFragments: 8}}
	if _, _, err := a.add(6, 1, 2, []byte("world"), now); err != nil {
		t.Fatalf("add frag 1/2 on lazily-initialized assembler: %v", err)
	}
	if a.states() != 1 || a.bytes() != int64(len("world")) {
		t.Fatalf("after frag 1/2: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err := a.add(6, 0, 2, []byte("hello"), now)
	if err != nil || !complete || !bytes.Equal(data, []byte("helloworld")) {
		t.Fatalf("complete on lazily-initialized assembler: complete=%v data=%q err=%v", complete, data, err)
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after completion: states=%d bytes=%d", a.states(), a.bytes())
	}
}

// TestAssemblerBranch_EvictSelfOnlyRejectsChunk 覆盖「增长中的自身是唯一可淘汰对象」时
// evictOldestLocked(except) 返回 false 的错误分支，并确认失败不会破坏已缓存状态。
func TestAssemblerBranch_EvictSelfOnlyRejectsChunk(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 2, MaxBytes: 4, MaxFragments: 4})
	now := time.Unix(15000, 0)

	// 2 字节在飞行中，未超上限。
	if _, _, err := a.add(10, 0, 3, []byte("aa"), now); err != nil {
		t.Fatalf("add frag 0/3: %v", err)
	}
	if a.states() != 1 || a.bytes() != 2 {
		t.Fatalf("after frag 0/3: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 2+3 > MaxBytes=4，且唯一状态就是当前正在追加的状态 → 无法淘汰 → 报错。
	complete, data, err := a.add(10, 1, 3, []byte("ccc"), now)
	if !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("self-only eviction err = %v, want ErrMalformedPacket", err)
	}
	if complete || data != nil {
		t.Fatalf("self-only eviction: complete=%v data=%v", complete, data)
	}
	if a.states() != 1 || a.bytes() != 2 {
		t.Fatalf("self-only eviction corrupted state: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 失败的分片不得被缓存：补齐 frag 2 与 frag 1（更小的内容）后仍应正确完成。
	if _, _, err := a.add(10, 2, 3, []byte("b"), now); err != nil {
		t.Fatalf("add frag 2/3: %v", err)
	}
	complete, data, err = a.add(10, 1, 3, []byte("c"), now)
	if err != nil || !complete {
		t.Fatalf("add frag 1/3: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("aacb")) {
		t.Fatalf("assembled data = %q, want %q", data, "aacb")
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after completion: states=%d bytes=%d", a.states(), a.bytes())
	}
}

// TestAssemblerBranch_ChunkAtMaxBytesBoundary 覆盖单分片 chunk 恰好等于 MaxBytes 的边界
// （> 才拒绝；== 必须接受），以及多分片状态占用满额度后的后续分片行为。
func TestAssemblerBranch_ChunkAtMaxBytesBoundary(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 2, MaxBytes: 8, MaxFragments: 4})
	now := time.Unix(16000, 0)

	exact := asmTestPayload(8)
	complete, data, err := a.add(1, 0, 1, exact, now)
	if err != nil || !complete || !bytes.Equal(data, exact) {
		t.Fatalf("chunk == MaxBytes rejected: complete=%v err=%v", complete, err)
	}

	over := make([]byte, 9)
	if _, _, err := a.add(2, 0, 1, over, now); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("chunk > MaxBytes err = %v, want ErrMalformedPacket", err)
	}

	// 多分片：首片恰好占满额度可以建立状态，第二片只能淘汰自身 → 被拒绝。
	if _, _, err := a.add(3, 0, 2, exact, now); err != nil {
		t.Fatalf("add frag 0/2 with exact MaxBytes: %v", err)
	}
	if _, _, err := a.add(3, 1, 2, []byte("x"), now); !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("second fragment over MaxBytes err = %v, want ErrMalformedPacket", err)
	}
}

// TestAssemblerBranch_RemoveStateLockedDefensive 覆盖 removeStateLocked 的 nil/重复回收防御
// 以及 totalBytes 防御性 clamp。
func TestAssemblerBranch_RemoveStateLockedDefensive(t *testing.T) {
	cfg := assemblyConfig{Timeout: time.Hour, MaxStates: 4, MaxBytes: 1 << 10, MaxFragments: 8}
	now := time.Unix(17000, 0)

	a := newAssembler(cfg)
	if _, _, err := a.add(21, 0, 2, []byte("zz"), now); err != nil {
		t.Fatalf("add: %v", err)
	}
	st := a.pending[21]
	if st == nil {
		t.Fatalf("state for msg 21 missing")
	}
	a.removeStateLocked(st)  // 正常回收
	a.removeStateLocked(st)  // removed 防御：第二次必须是空操作
	a.removeStateLocked(nil) // nil 防御
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after defensive removals: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 防御性 clamp：直接构造「计数小于状态 size」的不一致场景，验证不会留下负计数。
	neg := newAssembler(cfg)
	neg.totalBytes = 1
	neg.pending[77] = &assemblyState{msgID: 77, total: 2, size: 10, frags: map[uint16][]byte{}}
	neg.removeStateLocked(neg.pending[77])
	if neg.states() != 0 {
		t.Fatalf("states after clamp removal = %d, want 0", neg.states())
	}
	if neg.bytes() != 0 {
		t.Fatalf("totalBytes = %d, want clamped to 0", neg.bytes())
	}
}

// TestAssemblerBranch_PayloadDefensive 覆盖 payload 的防御分支：
// size 为负（clamp 到 0）与缺失下标（跳过）都不得 panic。
func TestAssemblerBranch_PayloadDefensive(t *testing.T) {
	st := &assemblyState{total: 2, size: -3, frags: map[uint16][]byte{
		0: []byte("ab"),
		1: []byte("cd"),
	}}
	if got := st.payload(); !bytes.Equal(got, []byte("abcd")) {
		t.Fatalf("payload with negative size = %q, want %q", got, "abcd")
	}

	gapped := &assemblyState{total: 3, frags: map[uint16][]byte{
		0: []byte("a"),
		2: []byte("b"),
	}}
	if got := gapped.payload(); !bytes.Equal(got, []byte("ab")) {
		t.Fatalf("payload with missing index = %q, want %q", got, "ab")
	}
}
