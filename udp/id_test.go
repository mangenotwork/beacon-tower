package udp

// ID 生成器回归测试（PLAN.md C7）：
// 旧实现在同一时钟 tick 内生成完全相同的 ID（Windows 下 10 万次只有 11 个唯一值）。

import (
	"sync"
	"testing"
)

func TestIDBurstUniqueAndMonotonic(t *testing.T) {
	g, err := newIDGenerator(-1)
	if err != nil {
		t.Fatalf("newIDGenerator: %v", err)
	}
	const n = 200000
	seen := make(map[int64]struct{}, n)
	prev := int64(-1)
	for i := 0; i < n; i++ {
		id := g.nextID()
		if id <= 0 {
			t.Fatalf("ID 必须为正数，实际 %d", id)
		}
		if prev > 0 && id <= prev {
			t.Fatalf("ID 必须严格递增: prev=%d id=%d", prev, id)
		}
		prev = id
		if _, ok := seen[id]; ok {
			t.Fatalf("ID 重复: %d", id)
		}
		seen[id] = struct{}{}
	}
}

func TestIDConcurrentUnique(t *testing.T) {
	g, err := newIDGenerator(-1)
	if err != nil {
		t.Fatalf("newIDGenerator: %v", err)
	}
	const goroutines = 50
	const per = 2000
	results := make(chan int64, goroutines*per)
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < per; j++ {
				results <- g.nextID()
			}
		}()
	}
	wg.Wait()
	close(results)

	seen := make(map[int64]struct{}, goroutines*per)
	dups := 0
	for id := range results {
		if _, ok := seen[id]; ok {
			dups++
			continue
		}
		seen[id] = struct{}{}
	}
	if dups != 0 {
		t.Fatalf("并发生成 %d 个 ID 出现 %d 个重复（唯一 %d）", goroutines*per, dups, len(seen))
	}
}

func TestIDGeneratorNodeValidation(t *testing.T) {
	if _, err := newIDGenerator(1024); err == nil {
		t.Fatal("node=1024 应返回错误")
	}
	if _, err := newIDGenerator(-5); err != nil {
		t.Fatalf("node<0 应自动分配节点号: %v", err)
	}
	g1, _ := newIDGenerator(-1)
	g2, _ := newIDGenerator(-1)
	if g1.node == g2.node {
		t.Fatalf("自动分配的节点号不应相同: %d", g1.node)
	}
	seen := map[int64]struct{}{}
	for i := 0; i < 10000; i++ {
		id := g1.nextID()
		if _, ok := seen[id]; ok {
			t.Fatalf("两个实例的 ID 不应重复（同一进程内节点号自动分配）: %d", id)
		}
		seen[id] = struct{}{}
	}
}
