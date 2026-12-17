package udp

import (
	"bytes"
	"errors"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 测试辅助：生成确定的负载内容，避免随机内容导致的不可复现。
func asmTestPayload(n int) []byte {
	b := make([]byte, n)
	for i := 0; i < n; i++ {
		b[i] = byte(i*31 + 7)
	}
	return b
}

// 测试辅助：按固定大小切分负载，最后一片可短于 size。
func asmTestSplit(payload []byte, size int) [][]byte {
	parts := make([][]byte, 0, (len(payload)+size-1)/size)
	for off := 0; off < len(payload); off += size {
		end := off + size
		if end > len(payload) {
			end = len(payload)
		}
		parts = append(parts, payload[off:end])
	}
	return parts
}

// 测试辅助：返回 0..n-1 的确定性乱序下标列表。
func asmTestShuffle(n int, seed int64) []int {
	idx := make([]int, n)
	for i := range idx {
		idx[i] = i
	}
	rnd := rand.New(rand.NewSource(seed))
	rnd.Shuffle(n, func(i, j int) {
		idx[i], idx[j] = idx[j], idx[i]
	})
	return idx
}

func TestAssemblerSingleFragment(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Second, MaxStates: 4, MaxBytes: 1 << 10, MaxFragments: 16})
	now := time.Unix(100, 0)

	in := []byte{0x01, 0x02, 0x03}
	complete, data, err := a.add(42, 0, 1, in, now)
	if err != nil {
		t.Fatalf("single fragment add error: %v", err)
	}
	if !complete {
		t.Fatalf("single fragment should complete immediately")
	}
	if !bytes.Equal(data, []byte{0x01, 0x02, 0x03}) {
		t.Fatalf("single fragment data = %q, want %q", data, []byte{0x01, 0x02, 0x03})
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("single fragment must not occupy state: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 返回内容必须是深拷贝。
	in[0] = 0xff
	if data[0] != 0x01 {
		t.Fatalf("returned data aliases input slice: data[0]=%#x", data[0])
	}

	// 空分片也立即完成。
	complete, data, err = a.add(43, 0, 1, nil, now)
	if err != nil || !complete {
		t.Fatalf("empty single fragment: complete=%v err=%v", complete, err)
	}
	if len(data) != 0 {
		t.Fatalf("empty single fragment data length = %d, want 0", len(data))
	}

	// 单分片时 fragIndex 必须是 0。
	_, _, err = a.add(44, 1, 1, []byte("x"), now)
	if !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("fragIndex=1 for total=1: err=%v, want ErrMalformedPacket", err)
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("malformed single fragment must not cache state")
	}
}

func TestAssemblerOutOfOrder(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Minute, MaxStates: 8, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(200, 0)

	// 2 片：先 1 后 0。
	complete, data, err := a.add(1, 1, 2, []byte("world"), now)
	if err != nil || complete {
		t.Fatalf("frag 1/2: complete=%v err=%v", complete, err)
	}
	if a.states() != 1 || a.bytes() != int64(len("world")) {
		t.Fatalf("after frag 1/2: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err = a.add(1, 0, 2, []byte("hello"), now)
	if err != nil || !complete {
		t.Fatalf("frag 0/2: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("helloworld")) {
		t.Fatalf("2-fragment data = %q, want %q", data, "helloworld")
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("completed assembly must release state: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 3 片：顺序 2,0,1。
	parts := [][]byte{[]byte("A"), []byte("B"), []byte("C")}
	if _, _, err := a.add(2, 2, 3, parts[2], now); err != nil {
		t.Fatalf("frag 2/3: %v", err)
	}
	if _, _, err := a.add(2, 0, 3, parts[0], now); err != nil {
		t.Fatalf("frag 0/3: %v", err)
	}
	if a.states() != 1 || a.bytes() != 2 {
		t.Fatalf("after frag 0,2/3: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err = a.add(2, 1, 3, parts[1], now)
	if err != nil || !complete {
		t.Fatalf("frag 1/3: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("ABC")) {
		t.Fatalf("3-fragment data = %q, want %q", data, "ABC")
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("completed 3-fragment assembly must release state")
	}
}

func TestAssemblerDuplicateIgnored(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Minute, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(300, 0)

	if _, _, err := a.add(5, 0, 2, []byte("first"), now); err != nil {
		t.Fatalf("first fragment: %v", err)
	}
	if a.states() != 1 || a.bytes() != int64(len("first")) {
		t.Fatalf("after first fragment: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 同 index 重复且内容不同：忽略，返回 nil error，不改变计数。
	complete, data, err := a.add(5, 0, 2, []byte("second-longer"), now)
	if err != nil {
		t.Fatalf("duplicate fragment returned error: %v", err)
	}
	if complete || data != nil {
		t.Fatalf("duplicate fragment: complete=%v data=%v, want false/nil", complete, data)
	}
	if a.states() != 1 || a.bytes() != int64(len("first")) {
		t.Fatalf("duplicate fragment changed counters: states=%d bytes=%d", a.states(), a.bytes())
	}

	complete, data, err = a.add(5, 1, 2, []byte("-tail"), now)
	if err != nil || !complete {
		t.Fatalf("second fragment: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("first-tail")) {
		t.Fatalf("assembled data = %q, want %q", data, "first-tail")
	}

	// 完成后状态必须被删除：再发 index 1（内容不同）应重新开始组装而非被当成重复。
	complete, data, err = a.add(5, 1, 2, []byte("different"), now)
	if err != nil || complete || data != nil {
		t.Fatalf("fragment after completion: complete=%v data=%v err=%v", complete, data, err)
	}
	if a.states() != 1 || a.bytes() != int64(len("different")) {
		t.Fatalf("fragment after completion should start fresh state: states=%d bytes=%d", a.states(), a.bytes())
	}
}

func TestAssemblerMissingFragment(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Minute, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(400, 0)

	parts := [][]byte{[]byte("one"), []byte("two"), []byte("three")}
	if _, _, err := a.add(3, 0, 3, parts[0], now); err != nil {
		t.Fatalf("frag 0/3: %v", err)
	}
	if _, _, err := a.add(3, 2, 3, parts[2], now); err != nil {
		t.Fatalf("frag 2/3: %v", err)
	}
	if a.states() != 1 || a.bytes() != int64(len(parts[0])+len(parts[2])) {
		t.Fatalf("missing fragment: states=%d bytes=%d", a.states(), a.bytes())
	}

	complete, data, err := a.add(3, 1, 3, parts[1], now)
	if err != nil || !complete {
		t.Fatalf("frag 1/3: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("onetwothree")) {
		t.Fatalf("assembled data = %q, want %q", data, "onetwothree")
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("completed assembly must release state")
	}
}

func TestAssemblerTotalMismatch(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Minute, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(500, 0)

	if _, _, err := a.add(7, 0, 3, []byte("a"), now); err != nil {
		t.Fatalf("start assembly: %v", err)
	}
	if a.states() != 1 || a.bytes() != 1 {
		t.Fatalf("after start: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 同一 msgID 总片数从 3 变为 4：报错并丢弃状态。
	complete, data, err := a.add(7, 0, 4, []byte("a"), now)
	if !errors.Is(err, ErrMalformedPacket) {
		t.Fatalf("total mismatch err = %v, want ErrMalformedPacket", err)
	}
	if complete || data != nil {
		t.Fatalf("total mismatch: complete=%v data=%v", complete, data)
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("total mismatch must discard state: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 丢弃后可重新按 4 片组装。
	for i := uint16(0); i < 4; i++ {
		chunk := []byte{byte('a' + i)}
		complete, data, err = a.add(7, i, 4, chunk, now)
		if err != nil {
			t.Fatalf("frag %d/4: %v", i, err)
		}
		if i < 3 && complete {
			t.Fatalf("frag %d/4 completed too early", i)
		}
	}
	if !complete {
		t.Fatalf("4-fragment assembly did not complete")
	}
	if !bytes.Equal(data, []byte("abcd")) {
		t.Fatalf("4-fragment data = %q, want %q", data, "abcd")
	}
}

func TestAssemblerMalformedFragments(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Minute, MaxStates: 4, MaxBytes: 1 << 10, MaxFragments: 4})
	now := time.Unix(600, 0)

	oversize := make([]byte, 1025)
	cases := []struct {
		name  string
		index uint16
		total uint16
		chunk []byte
	}{
		{"zero total", 0, 0, []byte("x")},
		{"total over MaxFragments", 0, 5, []byte("x")},
		{"index equals total", 2, 2, []byte("x")},
		{"index beyond total", 7, 4, []byte("x")},
		{"chunk over MaxBytes", 0, 2, oversize},
		{"single fragment over MaxBytes", 0, 1, oversize},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			beforeStates, beforeBytes := a.states(), a.bytes()
			complete, data, err := a.add(99, tc.index, tc.total, tc.chunk, now)
			if !errors.Is(err, ErrMalformedPacket) {
				t.Fatalf("err = %v, want ErrMalformedPacket", err)
			}
			if complete || data != nil {
				t.Fatalf("malformed fragment: complete=%v data=%v", complete, data)
			}
			if a.states() != beforeStates || a.bytes() != beforeBytes {
				t.Fatalf("malformed fragment changed counters: states=%d->%d bytes=%d->%d",
					beforeStates, a.states(), beforeBytes, a.bytes())
			}
		})
	}
}

func TestAssemblerPruneTimeouts(t *testing.T) {
	const timeout = 10 * time.Second
	a := newAssembler(assemblyConfig{Timeout: timeout, MaxStates: 8, MaxBytes: 1 << 16, MaxFragments: 8})
	t0 := time.Unix(1000, 0)

	if _, _, err := a.add(1, 0, 2, []byte("x"), t0); err != nil {
		t.Fatalf("add 1: %v", err)
	}
	if _, _, err := a.add(2, 0, 3, []byte("yy"), t0); err != nil {
		t.Fatalf("add 2: %v", err)
	}
	if a.states() != 2 || a.bytes() != 3 {
		t.Fatalf("before prune: states=%d bytes=%d", a.states(), a.bytes())
	}

	if got := a.prune(t0); got != 0 {
		t.Fatalf("prune at creation time = %d, want 0", got)
	}
	// 恰好等于 Timeout 不算「超过」。
	if got := a.prune(t0.Add(timeout)); got != 0 {
		t.Fatalf("prune at exactly timeout = %d, want 0", got)
	}
	if got := a.prune(t0.Add(timeout + time.Nanosecond)); got != 2 {
		t.Fatalf("prune just after timeout = %d, want 2", got)
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after prune: states=%d bytes=%d", a.states(), a.bytes())
	}

	// add 时自动回收超时状态，后续分片从新状态重新开始。
	if _, _, err := a.add(3, 0, 2, []byte("oldfrag"), t0); err != nil {
		t.Fatalf("add stale: %v", err)
	}
	now := t0.Add(timeout + time.Nanosecond)
	complete, data, err := a.add(3, 1, 2, []byte("new"), now)
	if err != nil || complete || data != nil {
		t.Fatalf("frag after timeout: complete=%v data=%v err=%v", complete, data, err)
	}
	if a.states() != 1 || a.bytes() != int64(len("new")) {
		t.Fatalf("frag after timeout should start new state: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err = a.add(3, 0, 2, []byte("frag0"), now)
	if err != nil || !complete {
		t.Fatalf("complete restarted assembly: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("frag0new")) {
		t.Fatalf("restarted assembly data = %q, want %q", data, "frag0new")
	}
}

func TestAssemblerMaxStatesEviction(t *testing.T) {
	cfg := assemblyConfig{Timeout: time.Hour, MaxStates: 2, MaxBytes: 1 << 16, MaxFragments: 8}

	t.Run("same timestamp FIFO", func(t *testing.T) {
		a := newAssembler(cfg)
		now := time.Unix(2000, 0)

		// 显式顺序创建，保证创建序号确定（map 遍历顺序不可依赖）。
		if _, _, err := a.add(1, 0, 2, []byte("a0"), now); err != nil {
			t.Fatalf("add msg 1: %v", err)
		}
		if _, _, err := a.add(2, 0, 2, []byte("b0"), now); err != nil {
			t.Fatalf("add msg 2: %v", err)
		}
		if a.states() != 2 || a.bytes() != 4 {
			t.Fatalf("after two states: states=%d bytes=%d", a.states(), a.bytes())
		}

		// 第三个状态应淘汰最旧的 msg 1（同一 now 下按创建序号 FIFO）。
		if _, _, err := a.add(3, 0, 2, []byte("c0"), now); err != nil {
			t.Fatalf("add msg 3: %v", err)
		}
		if a.states() != 2 || a.bytes() != 4 {
			t.Fatalf("after eviction: states=%d bytes=%d", a.states(), a.bytes())
		}

		// msg 1 已被淘汰：单独发 index 1 不会完成（若状态还在则会完成）。
		complete, data, err := a.add(1, 1, 2, []byte("a1"), now)
		if err != nil || complete || data != nil {
			t.Fatalf("evicted msg 1 should restart: complete=%v data=%v err=%v", complete, data, err)
		}
		// 重新开始 msg 1 又需要容量，淘汰最旧的 msg 2（msg 3 更新）。
		if a.states() != 2 || a.bytes() != 4 {
			t.Fatalf("after restart: states=%d bytes=%d", a.states(), a.bytes())
		}

		// msg 3 仍完整：补齐 index 1 应完成。
		complete, data, err = a.add(3, 1, 2, []byte("c1"), now)
		if err != nil || !complete {
			t.Fatalf("surviving msg 3: complete=%v err=%v", complete, err)
		}
		if !bytes.Equal(data, []byte("c0c1")) {
			t.Fatalf("msg 3 data = %q, want %q", data, "c0c1")
		}

		// msg 2 已被淘汰：单独发 index 1 不会完成。
		complete, data, err = a.add(2, 1, 2, []byte("b1"), now)
		if err != nil || complete || data != nil {
			t.Fatalf("evicted msg 2 should restart: complete=%v data=%v err=%v", complete, data, err)
		}
	})

	t.Run("created time precedes sequence", func(t *testing.T) {
		a := newAssembler(cfg)
		t0 := time.Unix(3000, 0)

		// msg 11 后创建（seq 更大）但 createdAt 更晚；msg 12 先创建。
		if _, _, err := a.add(11, 0, 2, []byte("late"), t0.Add(10*time.Second)); err != nil {
			t.Fatalf("add msg 11: %v", err)
		}
		if _, _, err := a.add(12, 0, 2, []byte("early"), t0); err != nil {
			t.Fatalf("add msg 12: %v", err)
		}
		// 加入第三个状态时，应按 createdAt 淘汰 msg 12（而不是按 seq 淘汰 msg 11）。
		if _, _, err := a.add(13, 0, 2, []byte("z"), t0.Add(5*time.Second)); err != nil {
			t.Fatalf("add msg 13: %v", err)
		}
		if a.states() != 2 || a.bytes() != int64(len("late")+len("z")) {
			t.Fatalf("after createdAt eviction: states=%d bytes=%d", a.states(), a.bytes())
		}

		// msg 12 已淘汰：单独发 index 1 不应完成。
		complete, data, err := a.add(12, 1, 2, []byte("x"), t0.Add(5*time.Second))
		if err != nil || complete || data != nil {
			t.Fatalf("evicted msg 12 should restart: complete=%v data=%v err=%v", complete, data, err)
		}
	})
}

func TestAssemblerMaxBytesEviction(t *testing.T) {
	t.Run("evict oldest until fits", func(t *testing.T) {
		a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 10, MaxBytes: 10, MaxFragments: 8})
		now := time.Unix(4000, 0)

		if _, _, err := a.add(1, 0, 2, []byte("aaaa"), now); err != nil {
			t.Fatalf("add msg 1: %v", err)
		}
		if _, _, err := a.add(2, 0, 2, []byte("bbbb"), now); err != nil {
			t.Fatalf("add msg 2: %v", err)
		}
		if a.states() != 2 || a.bytes() != 8 {
			t.Fatalf("after two states: states=%d bytes=%d", a.states(), a.bytes())
		}
		// 8+4>10：淘汰最旧的 msg 1 后容纳 msg 3。
		if _, _, err := a.add(3, 0, 2, []byte("cccc"), now); err != nil {
			t.Fatalf("add msg 3: %v", err)
		}
		if a.states() != 2 || a.bytes() != 8 {
			t.Fatalf("after byte eviction: states=%d bytes=%d", a.states(), a.bytes())
		}

		// 单个 chunk 超过 MaxBytes：报错且不缓存。
		_, _, err := a.add(4, 0, 2, make([]byte, 11), now)
		if !errors.Is(err, ErrMalformedPacket) {
			t.Fatalf("oversize chunk err = %v, want ErrMalformedPacket", err)
		}
		if a.states() != 2 || a.bytes() != 8 {
			t.Fatalf("oversize chunk changed counters: states=%d bytes=%d", a.states(), a.bytes())
		}

		// msg 1 已淘汰：单独发 index 1 不会完成。
		complete, data, err := a.add(1, 1, 2, []byte("a1"), now)
		if err != nil || complete || data != nil {
			t.Fatalf("evicted msg 1 should restart: complete=%v data=%v err=%v", complete, data, err)
		}
	})

	t.Run("exact fit keeps newest", func(t *testing.T) {
		a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 10, MaxBytes: 8, MaxFragments: 8})
		now := time.Unix(5000, 0)

		if _, _, err := a.add(1, 0, 2, []byte("aaaa"), now); err != nil {
			t.Fatalf("add msg 1: %v", err)
		}
		if _, _, err := a.add(2, 0, 2, []byte("bbbb"), now); err != nil {
			t.Fatalf("add msg 2: %v", err)
		}
		if a.states() != 2 || a.bytes() != 8 {
			t.Fatalf("after two states: states=%d bytes=%d", a.states(), a.bytes())
		}
		// 需要 4 字节：淘汰 msg 1 后恰好 8 字节。
		if _, _, err := a.add(3, 0, 2, []byte("cccc"), now); err != nil {
			t.Fatalf("add msg 3: %v", err)
		}
		if a.states() != 2 || a.bytes() != 8 {
			t.Fatalf("after exact-fit eviction: states=%d bytes=%d", a.states(), a.bytes())
		}
	})
}

func TestAssemblerLargeMessage(t *testing.T) {
	payload := asmTestPayload(64 * 1024)
	parts := asmTestSplit(payload, 1024)
	if len(parts) != 64 {
		t.Fatalf("split into %d parts, want 64", len(parts))
	}

	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 8, MaxBytes: 1 << 20, MaxFragments: 128})
	now := time.Unix(6000, 0)
	const msgID = uint64(0xC0FFEE)
	total := uint16(len(parts))

	var completions int
	var assembled []byte
	order := asmTestShuffle(len(parts), 2024)
	for i, idx := range order {
		// 混合重复分片：每 5 个插入一次对上一个已发送分片的重复（内容不同）。
		if i > 0 && i%5 == 0 {
			prev := order[i-1]
			complete, data, err := a.add(msgID, uint16(prev), total, []byte("duplicate"), now)
			if err != nil {
				t.Fatalf("duplicate fragment err: %v", err)
			}
			if complete || data != nil {
				t.Fatalf("duplicate fragment completed: complete=%v", complete)
			}
		}
		complete, data, err := a.add(msgID, uint16(idx), total, parts[idx], now)
		if err != nil {
			t.Fatalf("fragment %d err: %v", idx, err)
		}
		if complete {
			completions++
			assembled = data
		}
	}
	if completions != 1 {
		t.Fatalf("completions = %d, want 1", completions)
	}
	if !bytes.Equal(assembled, payload) {
		t.Fatalf("large message mismatch: got %d bytes, want %d", len(assembled), len(payload))
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("completed large assembly must release state: states=%d bytes=%d", a.states(), a.bytes())
	}
}

func TestAssemblerConcurrentSameMessage(t *testing.T) {
	const (
		goroutines = 10
		fragSize   = 1024
		msgID      = uint64(9001)
	)
	payload := asmTestPayload(64 * 1024)
	parts := asmTestSplit(payload, fragSize)
	if len(parts) < 60 {
		t.Fatalf("need about 60 fragments, got %d", len(parts))
	}
	total := uint16(len(parts))

	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 32, MaxBytes: 2 << 20, MaxFragments: 256})
	now := time.Unix(1700000000, 0)

	var earlyCompletions int32
	var completions int32
	var badData int32
	results := make(chan []byte, goroutines)

	var phase1, phase2 sync.WaitGroup
	phase1.Add(goroutines)
	phase2.Add(goroutines)
	gate := make(chan struct{})

	for g := 0; g < goroutines; g++ {
		go func(seed int64) {
			defer phase2.Done()

			// 第一阶段只发 index 1..len-1，因此此时不可能完成。
			rnd := rand.New(rand.NewSource(seed))
			order := make([]int, len(parts)-1)
			for i := range order {
				order[i] = i + 1
			}
			rnd.Shuffle(len(order), func(i, j int) {
				order[i], order[j] = order[j], order[i]
			})
			for _, idx := range order {
				complete, _, err := a.add(msgID, uint16(idx), total, parts[idx], now)
				if err != nil {
					t.Errorf("phase1 add fragment %d: %v", idx, err)
				}
				if complete {
					atomic.AddInt32(&earlyCompletions, 1)
				}
			}

			phase1.Done()
			<-gate

			// 第二阶段所有 goroutine 同时补发 index 0：只允许恰好一次完成。
			complete, data, err := a.add(msgID, 0, total, parts[0], now)
			if err != nil {
				t.Errorf("phase2 add fragment 0: %v", err)
			}
			if complete {
				if !bytes.Equal(data, payload) {
					atomic.AddInt32(&badData, 1)
				}
				if atomic.AddInt32(&completions, 1) == 1 {
					results <- data
				}
			}
		}(int64(g) + 1)
	}

	phase1.Wait()
	close(gate)
	phase2.Wait()
	close(results)

	if got := atomic.LoadInt32(&earlyCompletions); got != 0 {
		t.Fatalf("completed before all fragments arrived: %d times", got)
	}
	if got := atomic.LoadInt32(&completions); got != 1 {
		t.Fatalf("complete=true count = %d, want exactly 1", got)
	}
	if got := atomic.LoadInt32(&badData); got != 0 {
		t.Fatalf("completed data mismatched in %d goroutines", got)
	}

	var got []byte
	for d := range results {
		got = d
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("concurrent assembly data mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestAssemblerStatesBytesTracking(t *testing.T) {
	const timeout = 10 * time.Second
	a := newAssembler(assemblyConfig{Timeout: timeout, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(7000, 0)

	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("fresh assembler: states=%d bytes=%d", a.states(), a.bytes())
	}

	if _, _, err := a.add(1, 0, 3, []byte("aa"), now); err != nil {
		t.Fatalf("add msg 1: %v", err)
	}
	if a.states() != 1 || a.bytes() != 2 {
		t.Fatalf("after msg 1 frag 0: states=%d bytes=%d", a.states(), a.bytes())
	}
	if _, _, err := a.add(2, 0, 2, []byte("bbb"), now); err != nil {
		t.Fatalf("add msg 2: %v", err)
	}
	if a.states() != 2 || a.bytes() != 5 {
		t.Fatalf("after msg 2 frag 0: states=%d bytes=%d", a.states(), a.bytes())
	}

	// 重复分片不改变计数。
	if _, data, err := a.add(1, 0, 3, []byte("dup"), now); err != nil || data != nil {
		t.Fatalf("duplicate: data=%v err=%v", data, err)
	}
	if a.states() != 2 || a.bytes() != 5 {
		t.Fatalf("duplicate changed counters: states=%d bytes=%d", a.states(), a.bytes())
	}

	complete, data, err := a.add(1, 1, 3, []byte("cc"), now)
	if err != nil || complete {
		t.Fatalf("msg 1 frag 1: complete=%v err=%v", complete, err)
	}
	if a.states() != 2 || a.bytes() != 7 {
		t.Fatalf("after msg 1 frag 1: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err = a.add(1, 2, 3, []byte("d"), now)
	if err != nil || !complete {
		t.Fatalf("msg 1 frag 2: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("aaccd")) {
		t.Fatalf("msg 1 data = %q, want %q", data, "aaccd")
	}
	if a.states() != 1 || a.bytes() != 3 {
		t.Fatalf("after msg 1 completed: states=%d bytes=%d", a.states(), a.bytes())
	}

	if got := a.prune(now); got != 0 {
		t.Fatalf("prune before timeout = %d, want 0", got)
	}
	if got := a.prune(now.Add(timeout + time.Nanosecond)); got != 1 {
		t.Fatalf("prune after timeout = %d, want 1", got)
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after prune: states=%d bytes=%d", a.states(), a.bytes())
	}
}

func TestAssemblerReset(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(8000, 0)

	if _, _, err := a.add(1, 0, 3, []byte("a"), now); err != nil {
		t.Fatalf("add msg 1: %v", err)
	}
	if _, _, err := a.add(2, 0, 2, []byte("bb"), now); err != nil {
		t.Fatalf("add msg 2: %v", err)
	}
	if a.states() != 2 || a.bytes() != 3 {
		t.Fatalf("before reset: states=%d bytes=%d", a.states(), a.bytes())
	}

	a.reset()
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after reset: states=%d bytes=%d", a.states(), a.bytes())
	}

	// reset 之后仍可正常使用（单分片与多分片都要通）。
	complete, data, err := a.add(3, 0, 1, []byte("single"), now)
	if err != nil || !complete || !bytes.Equal(data, []byte("single")) {
		t.Fatalf("add after reset: complete=%v data=%q err=%v", complete, data, err)
	}
	if _, _, err := a.add(4, 1, 2, []byte("world"), now); err != nil {
		t.Fatalf("multi-fragment add after reset: %v", err)
	}
	complete, data, err = a.add(4, 0, 2, []byte("hello"), now)
	if err != nil || !complete || !bytes.Equal(data, []byte("helloworld")) {
		t.Fatalf("complete after reset: complete=%v data=%q err=%v", complete, data, err)
	}
}

func TestAssemblerStoredFragmentsAreCopied(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(9000, 0)

	// 调用方复用/修改缓冲区不应影响已存分片。
	buf := []byte{0x10, 0x20}
	if _, _, err := a.add(9, 0, 2, buf, now); err != nil {
		t.Fatalf("add frag 0: %v", err)
	}
	buf[0] = 0x99
	complete, data, err := a.add(9, 1, 2, buf, now)
	if err != nil || !complete {
		t.Fatalf("add frag 1: complete=%v err=%v", complete, err)
	}
	want := []byte{0x10, 0x20, 0x99, 0x20}
	if !bytes.Equal(data, want) {
		t.Fatalf("stored fragments were aliased: data=% x, want % x", data, want)
	}

	// 返回的 data 同样独立：修改输入缓冲区不影响已完成的结果。
	buf[0] = 0x00
	if data[0] != 0x10 {
		t.Fatalf("returned data aliases input buffer: data[0]=%#x", data[0])
	}
}

func TestAssemblerEmptyFragments(t *testing.T) {
	a := newAssembler(assemblyConfig{Timeout: time.Hour, MaxStates: 4, MaxBytes: 1 << 16, MaxFragments: 8})
	now := time.Unix(10000, 0)

	if _, _, err := a.add(9, 2, 3, nil, now); err != nil {
		t.Fatalf("empty frag 2: %v", err)
	}
	if a.states() != 1 || a.bytes() != 0 {
		t.Fatalf("after empty frag 2: states=%d bytes=%d", a.states(), a.bytes())
	}
	if _, _, err := a.add(9, 0, 3, []byte{}, now); err != nil {
		t.Fatalf("empty frag 0: %v", err)
	}
	if a.states() != 1 || a.bytes() != 0 {
		t.Fatalf("after empty frag 0: states=%d bytes=%d", a.states(), a.bytes())
	}
	complete, data, err := a.add(9, 1, 3, []byte("mid"), now)
	if err != nil || !complete {
		t.Fatalf("middle frag: complete=%v err=%v", complete, err)
	}
	if !bytes.Equal(data, []byte("mid")) {
		t.Fatalf("empty fragments data = %q, want %q", data, "mid")
	}
	if a.states() != 0 || a.bytes() != 0 {
		t.Fatalf("after empty-fragment completion: states=%d bytes=%d", a.states(), a.bytes())
	}
}
