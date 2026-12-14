package udp

// 积压队列与 .udb 持久化的 characterization 测试。

import (
	"os"
	"sync/atomic"
	"testing"
)

// resetBacklog 清空包级积压状态（多个用例共享同一进程，必须先归零）。
func resetBacklog(tb testing.TB) {
	tb.Helper()
	backlog.Range(func(k, _ any) bool {
		backlog.Delete(k)
		return true
	})
	atomic.StoreInt64(&backlogCount, 0)
}

func TestBacklogAddDeleteLen(t *testing.T) {
	resetBacklog(t)
	defer resetBacklog(t)

	backlogAdd(1, PutData{Label: "a", Id: 1, Body: []byte("one")})
	backlogAdd(2, PutData{Label: "a", Id: 2, Body: []byte("two")})
	if got := backlogLen(); got != 2 {
		t.Fatalf("backlogLen() = %d，期望 2", got)
	}

	backlogDel(1)
	if got := backlogLen(); got != 1 {
		t.Fatalf("删除一条后 backlogLen() = %d，期望 1", got)
	}
	if got := atomic.LoadInt64(&backlogCount); got != 1 {
		t.Fatalf("backlogCount = %d，期望 1", got)
	}

	backlogDel(2)
	if got := backlogLen(); got != 0 {
		t.Fatalf("全部删除后 backlogLen() = %d，期望 0", got)
	}
}

// TestBacklogPersistAndReload 覆盖 toUdb 落盘 + BacklogLoad 回读（进程内模拟重启）。
func TestBacklogPersistAndReload(t *testing.T) {
	resetBacklog(t)
	defer resetBacklog(t)

	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	dir := t.TempDir()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	defer func() {
		if err := os.Chdir(oldWD); err != nil {
			t.Errorf("恢复工作目录失败: %v", err)
		}
	}()

	puts := []PutData{
		{Label: "a", Id: 11, Body: []byte("one")},
		{Label: "b", Id: 12, Body: []byte("two")},
		{Label: "c", Id: 13, Body: []byte("three")},
	}
	for _, p := range puts {
		backlogAdd(p.Id, p)
	}
	if got := backlogLen(); got != 3 {
		t.Fatalf("落盘前 backlogLen() = %d，期望 3", got)
	}

	toUdb()
	if got := backlogLen(); got != 0 {
		t.Fatalf("落盘后内存队列应为空，实际 %d", got)
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	udbFiles := 0
	for _, e := range entries {
		if !e.IsDir() && len(e.Name()) > 4 && e.Name()[len(e.Name())-4:] == ".udb" {
			udbFiles++
			if info, err := e.Info(); err == nil && info.Size() == 0 {
				t.Errorf("%s 是空文件", e.Name())
			}
		}
	}
	if udbFiles != 1 {
		t.Fatalf("落盘后 .udb 文件数量 = %d，期望 1", udbFiles)
	}

	// 模拟重启后回读
	BacklogLoad()
	if got := backlogLen(); got != 3 {
		t.Fatalf("BacklogLoad 后 backlogLen() = %d，期望 3", got)
	}
	for _, p := range puts {
		v, ok := backlog.Load(p.Id)
		if !ok {
			t.Errorf("回读后缺少 Id=%d", p.Id)
			continue
		}
		got, ok := v.(PutData)
		if !ok {
			t.Errorf("Id=%d 的类型不是 PutData", p.Id)
			continue
		}
		if got.Label != p.Label || string(got.Body) != string(p.Body) {
			t.Errorf("Id=%d 回读内容不一致: got %+v want %+v", p.Id, got, p)
		}
	}
}
