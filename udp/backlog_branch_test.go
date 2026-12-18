package udp

// 本文件补测 udp/backlog.go 的异常/防御分支，不修改任何已有测试或源码。
// 全部使用 t.TempDir，不 sleep、不依赖真实时间，因此 -count=3 稳定。
// Windows 专属分支（rename 回退、非法文件名的 stat 错误）用 runtime.GOOS 显式跳过，
// 其余用例跨平台可跑。

import (
	"bytes"
	"container/list"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestBacklogBranch_NewBacklogNilLogger 覆盖 newBacklog 未注入 Logger 时回退到静默 logger（不 panic）。
func TestBacklogBranch_NewBacklogNilLogger(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "nillog.udb", MemMax: 4, BatchSize: 2}

	b, err := newBacklog(cfg, nil)
	if err != nil {
		t.Fatalf("newBacklog(nil logger): %v", err)
	}
	if b.logger == nil {
		t.Fatalf("nil Logger was not replaced by nop logger")
	}
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b1")}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := b.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := b.close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	b2, err := newBacklog(cfg, nil)
	if err != nil {
		t.Fatalf("newBacklog reload: %v", err)
	}
	n, err := b2.load()
	if err != nil || n != 1 {
		t.Fatalf("load = (%d, %v), want (1, nil)", n, err)
	}

	// 纯内存实例 + nil logger 同样可用。
	mem, err := newBacklog(backlogConfig{FileName: "mem.udb", MemMax: 2, BatchSize: 1}, nil)
	if err != nil {
		t.Fatalf("newBacklog memory-only: %v", err)
	}
	if err := mem.add(backlogItem{ID: 2, Label: "two", Body: []byte("b2")}); err != nil {
		t.Fatalf("memory add: %v", err)
	}
	mem.del(2)
	if err := mem.close(); err != nil {
		t.Fatalf("memory close: %v", err)
	}
}

// TestBacklogBranch_NewBacklogMkdirError 覆盖构造时创建目录失败被包装为 ErrPersistence。
func TestBacklogBranch_NewBacklogMkdirError(t *testing.T) {
	base := t.TempDir()
	blocker := filepath.Join(base, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("write blocker file: %v", err)
	}

	cfg := backlogConfig{Dir: filepath.Join(blocker, "sub"), FileName: "x.udb", MemMax: 1, BatchSize: 1}
	b, err := newBacklog(cfg, NopLogger())
	if b != nil {
		t.Fatalf("newBacklog returned non-nil backlog despite MkdirAll failure")
	}
	if !errors.Is(err, ErrPersistence) {
		t.Fatalf("newBacklog error = %v, want ErrPersistence", err)
	}
}

// TestBacklogBranch_AckedIdempotentAndOverflow 覆盖 markAckedLocked 的重复标记（幂等）
// 与 ackedOrder 超过上限后的 FIFO 淘汰。
func TestBacklogBranch_AckedIdempotentAndOverflow(t *testing.T) {
	b := testNewBacklog(t, backlogConfig{FileName: "acked.udb", MemMax: 4, BatchSize: 2}, NopLogger())
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte{1}}); err != nil {
		t.Fatalf("add: %v", err)
	}

	// 重复 del 同一 ID：内存删除一次，acked 只记录一次。
	b.del(1)
	b.del(1)
	b.del(1)
	if _, ok := b.index[1]; ok {
		t.Fatalf("del did not remove memory item")
	}
	if len(b.acked) != 1 || len(b.ackedOrder) != 1 {
		t.Fatalf("repeated del: len(acked)=%d len(ackedOrder)=%d, want 1/1", len(b.acked), len(b.ackedOrder))
	}

	// 未知 ID 也计入 acked（del 对未知 ID 是安全空操作，但仍记录确认供 compact 回收）。
	b.del(999)
	if len(b.acked) != 2 || len(b.ackedOrder) != 2 {
		t.Fatalf("unknown id del: len(acked)=%d len(ackedOrder)=%d, want 2/2", len(b.acked), len(b.ackedOrder))
	}

	// 溢出：插入超过 backlogAckedMax 个不同 ID，集合必须保持上限并按 FIFO 淘汰最旧。
	for id := int64(0); id <= backlogAckedMax; id++ {
		b.del(id)
	}
	if len(b.acked) != backlogAckedMax || len(b.ackedOrder) != backlogAckedMax {
		t.Fatalf("overflow: len(acked)=%d len(ackedOrder)=%d, want %d/%d",
			len(b.acked), len(b.ackedOrder), backlogAckedMax, backlogAckedMax)
	}
	// 唯一插入顺序为 1,999,0,2,...,8192（1/999 在循环里被跳过），共 8193 条 → 只淘汰最旧的 1。
	if _, ok := b.acked[1]; ok {
		t.Fatalf("oldest acked id 1 was not evicted on overflow")
	}
	if _, ok := b.acked[999]; !ok {
		t.Fatalf("acked id 999 evicted too early, want it inside the 8192 window")
	}
	if _, ok := b.acked[0]; !ok {
		t.Fatalf("newly acked id 0 missing after overflow")
	}
	if _, ok := b.acked[backlogAckedMax]; !ok {
		t.Fatalf("newest acked id %d missing after overflow", backlogAckedMax)
	}

	// 继续溢出：容量保持上限，最旧的 999,0,2,3,4 依次被淘汰，不 panic。
	for id := int64(backlogAckedMax + 1); id <= backlogAckedMax+5; id++ {
		b.del(id)
	}
	if len(b.acked) != backlogAckedMax || len(b.ackedOrder) != backlogAckedMax {
		t.Fatalf("continued overflow: len(acked)=%d len(ackedOrder)=%d, want %d",
			len(b.acked), len(b.ackedOrder), backlogAckedMax)
	}
	for _, evicted := range []int64{999, 0, 2, 3, 4} {
		if _, ok := b.acked[evicted]; ok {
			t.Fatalf("id %d was not evicted after continued overflow", evicted)
		}
	}
	if _, ok := b.acked[backlogAckedMax+5]; !ok {
		t.Fatalf("newest acked id %d missing after continued overflow", backlogAckedMax+5)
	}
}

// TestBacklogBranch_ItemUnknownID 覆盖 item 对未知 ID 的返回值与命中时的深拷贝语义。
func TestBacklogBranch_ItemUnknownID(t *testing.T) {
	b := testNewBacklog(t, backlogConfig{FileName: "item.udb", MemMax: 4, BatchSize: 1}, NopLogger())
	if err := b.add(backlogItem{ID: 3, Label: "three", Body: []byte{3}}); err != nil {
		t.Fatalf("add: %v", err)
	}

	if got, ok := b.item(404); ok || got.ID != 0 || got.Label != "" || len(got.Body) != 0 {
		t.Fatalf("item(404) = (%+v, %v), want zero value and false", got, ok)
	}

	got, ok := b.item(3)
	if !ok || got.ID != 3 || got.Label != "three" || !bytes.Equal(got.Body, []byte{3}) {
		t.Fatalf("item(3) = (%+v, %v), want ({3 three [3]}, true)", got, ok)
	}
	// 快照必须是深拷贝。
	got.Body[0] = 0xFF
	if it, ok := b.item(3); !ok || it.Body[0] != 3 {
		t.Fatalf("item snapshot aliases internal body: %+v", it)
	}
}

// TestBacklogBranch_CompactRecordSelection 覆盖 compactLocked 读取磁盘记录时的
// 保留/回收/损坏跳过/提前 break/内存优先等分支。
func TestBacklogBranch_CompactRecordSelection(t *testing.T) {
	cases := []struct {
		name    string
		file    func(t *testing.T) []byte
		prepare func(t *testing.T, b *backlog)
		want    []backlogRecord
	}{
		{
			name: "keeps unacked, skips corrupt crc and malformed json, breaks on partial tail",
			file: func(t *testing.T) []byte {
				var out []byte
				out = append(out, testBacklogRecord(t, 1, "keep-1", []byte("a"))...)
				out = append(out, bdBranchCorruptCRC(testBacklogRecord(t, 2, "crc-bad", []byte("b")))...)
				out = append(out, bdBranchRawRecord(t, []byte("not-json"))...)
				out = append(out, testBacklogRecord(t, 4, "keep-4", []byte("d"))...)
				out = append(out, 0xDE, 0xAD, 0xBE) // 不足 8 字节的尾部 → 扫描直接 break
				return out
			},
			prepare: func(t *testing.T, b *backlog) {
				t.Helper()
				if err := b.add(backlogItem{ID: 5, Label: "mem-5", Body: []byte("e")}); err != nil {
					t.Fatalf("add memory pending: %v", err)
				}
			},
			want: []backlogRecord{
				{ID: 1, Label: "keep-1", Body: []byte("a")},
				{ID: 4, Label: "keep-4", Body: []byte("d")},
				{ID: 5, Label: "mem-5", Body: []byte("e")},
			},
		},
		{
			name: "zero declared length breaks scan",
			file: func(t *testing.T) []byte {
				out := testBacklogRecord(t, 6, "keep-6", []byte("f"))
				return append(out, make([]byte, backlogRecordHeaderSize)...) // 长度字段为 0
			},
			want: []backlogRecord{{ID: 6, Label: "keep-6", Body: []byte("f")}},
		},
		{
			name: "oversized declared length breaks scan",
			file: func(t *testing.T) []byte {
				hdr := make([]byte, backlogRecordHeaderSize)
				binary.LittleEndian.PutUint32(hdr[0:4], 0xFFFFFF00)
				out := testBacklogRecord(t, 7, "keep-7", []byte("g"))
				return append(out, hdr...)
			},
			want: []backlogRecord{{ID: 7, Label: "keep-7", Body: []byte("g")}},
		},
		{
			name: "acked disk record dropped",
			file: func(t *testing.T) []byte {
				return testBacklogRecord(t, 8, "acked-8", []byte("h"))
			},
			prepare: func(t *testing.T, b *backlog) {
				t.Helper()
				b.del(8) // 标记已确认，compact 时回收
			},
			want: nil,
		},
		{
			name: "memory pending wins over disk duplicate",
			file: func(t *testing.T) []byte {
				return testBacklogRecord(t, 9, "disk-9", []byte("old"))
			},
			prepare: func(t *testing.T, b *backlog) {
				t.Helper()
				if err := b.add(backlogItem{ID: 9, Label: "mem-9", Body: []byte("new")}); err != nil {
					t.Fatalf("add memory pending: %v", err)
				}
			},
			want: []backlogRecord{{ID: 9, Label: "mem-9", Body: []byte("new")}},
		},
	}

	for i, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			name := fmt.Sprintf("compact-%d.udb", i)
			testWriteFile(t, dir, name, tc.file(t))
			cfg := backlogConfig{Dir: dir, FileName: name, MemMax: 8, BatchSize: 2}
			b := testNewBacklog(t, cfg, NopLogger())
			if tc.prepare != nil {
				tc.prepare(t, b)
			}
			if err := b.compact(); err != nil {
				t.Fatalf("compact: %v", err)
			}

			recs := bdBranchReadRecords(t, filepath.Join(dir, name))
			if len(recs) != len(tc.want) {
				t.Fatalf("records after compact = %+v, want %d records %+v", recs, len(tc.want), tc.want)
			}
			for j := range tc.want {
				if recs[j].ID != tc.want[j].ID || recs[j].Label != tc.want[j].Label ||
					!bytes.Equal(recs[j].Body, tc.want[j].Body) {
					t.Fatalf("record %d after compact = %+v, want %+v", j, recs[j], tc.want[j])
				}
			}
		})
	}
}

// TestBacklogBranch_CompactMemoryOnlyNoop 覆盖 compactLocked 在 Dir=="" 时的空操作。
func TestBacklogBranch_CompactMemoryOnlyNoop(t *testing.T) {
	b := testNewBacklog(t, backlogConfig{FileName: "memonly.udb", MemMax: 4, BatchSize: 2}, NopLogger())
	if b.path != "" {
		t.Fatalf("memory-only path = %q, want empty", b.path)
	}
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b")}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := b.compact(); err != nil {
		t.Fatalf("compact memory-only: %v", err)
	}
	if got := b.len(); got != 1 {
		t.Fatalf("len() after memory-only compact = %d, want 1 (compact must be a no-op)", got)
	}
}

// TestBacklogBranch_CompactReadErrorWrapped 覆盖 compact/load 读取积压文件失败（且非不存在）的分支。
func TestBacklogBranch_CompactReadErrorWrapped(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "readerr.udb", MemMax: 4, BatchSize: 2}
	b := testNewBacklog(t, cfg, NopLogger())

	// 用同名目录占据文件路径：os.ReadFile 失败且不是 os.IsNotExist。
	if err := os.MkdirAll(filepath.Join(dir, cfg.FileName), 0o755); err != nil {
		t.Fatalf("create blocking dir: %v", err)
	}
	if err := b.compact(); !errors.Is(err, ErrPersistence) {
		t.Fatalf("compact read error = %v, want ErrPersistence", err)
	}
	if _, err := b.load(); !errors.Is(err, ErrPersistence) {
		t.Fatalf("load read error = %v, want ErrPersistence", err)
	}
}

// TestBacklogBranch_CompactCreateTempErrorWrapped 覆盖 compact 创建临时文件失败的分支。
func TestBacklogBranch_CompactCreateTempErrorWrapped(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "gone")
	cfg := backlogConfig{Dir: dir, FileName: "tmp.udb", MemMax: 4, BatchSize: 2}
	b := testNewBacklog(t, cfg, NopLogger())
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b")}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove backlog dir: %v", err)
	}

	err := b.compact()
	if !errors.Is(err, ErrPersistence) {
		t.Fatalf("compact CreateTemp error = %v, want ErrPersistence", err)
	}
	if _, statErr := os.Stat(dir); !os.IsNotExist(statErr) {
		t.Fatalf("backlog dir unexpectedly exists after failed compact: %v", statErr)
	}
	if got := b.len(); got != 1 {
		t.Fatalf("len() after failed compact = %d, want 1", got)
	}
}

// TestBacklogBranch_CompactRenameFallbackWindows 在 Windows 上持有目标文件句柄，
// 使 os.Rename 失败（触发 remove+rename 回退），而 remove 也因共享冲突失败 → ErrPersistence。
// POSIX 上 rename 会直接覆盖被占用的文件，该回退分支不可达，因此显式跳过。
func TestBacklogBranch_CompactRenameFallbackWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("POSIX rename 会直接覆盖被占用目标文件，rename 回退分支在非 Windows 上不可达")
	}

	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "rename.udb", MemMax: 4, BatchSize: 2}
	path := filepath.Join(dir, cfg.FileName)
	testWriteFile(t, dir, cfg.FileName, testBacklogRecord(t, 1, "disk-1", []byte("d")))

	b := testNewBacklog(t, cfg, NopLogger())
	if err := b.add(backlogItem{ID: 2, Label: "mem-2", Body: []byte("m")}); err != nil {
		t.Fatalf("add: %v", err)
	}

	held, err := os.Open(path) // 持有句柄：rename/remove 都会失败
	if err != nil {
		t.Fatalf("open backlog file: %v", err)
	}
	compactErr := b.compact()
	_ = held.Close()

	if !errors.Is(compactErr, ErrPersistence) {
		t.Fatalf("compact rename fallback error = %v, want ErrPersistence", compactErr)
	}
	if got := b.len(); got != 1 {
		t.Fatalf("len() after failed compact = %d, want 1 (memory must be retained)", got)
	}

	// 失败的 compact 必须清理临时文件，且不破坏原文件内容。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), cfg.FileName+".compact-") {
			t.Fatalf("compact temp file leaked: %s", e.Name())
		}
	}
	recs := bdBranchReadRecords(t, path)
	if len(recs) != 1 || recs[0].ID != 1 {
		t.Fatalf("original file corrupted by failed compact: %+v", recs)
	}
}

// TestBacklogBranch_FlushOpenErrorWrapped 覆盖 flush 打开积压文件失败的分支，且内存数据必须保留。
func TestBacklogBranch_FlushOpenErrorWrapped(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "openerr.udb", MemMax: 4, BatchSize: 2}
	b := testNewBacklog(t, cfg, NopLogger())

	// 同名目录：backlogFileSize（os.Stat）成功，但 os.OpenFile 失败。
	if err := os.MkdirAll(filepath.Join(dir, cfg.FileName), 0o755); err != nil {
		t.Fatalf("create blocking dir: %v", err)
	}
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b")}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := b.flush(); !errors.Is(err, ErrPersistence) {
		t.Fatalf("flush open error = %v, want ErrPersistence", err)
	}
	if got := b.len(); got != 1 {
		t.Fatalf("len() after failed flush = %d, want 1 (memory retained)", got)
	}

	// 内存为空时 flush 是空操作，不会触碰同名目录。
	b.del(1)
	if err := b.flush(); err != nil {
		t.Fatalf("empty flush after failed flush: %v", err)
	}
}

// TestBacklogBranch_FlushBatchSizeNormalized 覆盖 flushLocked 把非正 BatchSize 归一化为 1 的分支。
// newBacklog 会拒绝 BatchSize<1，因此这里直接构造实例，测的是内部防御。
func TestBacklogBranch_FlushBatchSizeNormalized(t *testing.T) {
	for _, batchSize := range []int{0, -3} {
		batchSize := batchSize
		t.Run(fmt.Sprintf("batch=%d", batchSize), func(t *testing.T) {
			dir := t.TempDir()
			cfg := backlogConfig{
				Dir:       dir,
				FileName:  fmt.Sprintf("batch-%d.udb", batchSize),
				MemMax:    4,
				BatchSize: batchSize,
			}
			b := bdBranchNewDirect(cfg)
			for id := int64(1); id <= 3; id++ {
				if err := b.add(backlogItem{ID: id, Label: fmt.Sprintf("l-%d", id), Body: []byte{byte(id)}}); err != nil {
					t.Fatalf("add(%d): %v", id, err)
				}
			}
			if err := b.flush(); err != nil {
				t.Fatalf("flush with BatchSize=%d: %v", batchSize, err)
			}
			if got := b.len(); got != 0 {
				t.Fatalf("len() after flush = %d, want 0", got)
			}
			recs := bdBranchReadRecords(t, b.path)
			if len(recs) != 3 {
				t.Fatalf("file records = %d, want 3", len(recs))
			}
			for i, rec := range recs {
				if rec.ID != int64(i+1) {
					t.Fatalf("record %d id = %d, want %d", i, rec.ID, i+1)
				}
			}
		})
	}
}

// TestBacklogBranch_BacklogFileSizeEdges 覆盖 backlogFileSize 的空路径/不存在/目录/stat 错误分支。
func TestBacklogBranch_BacklogFileSizeEdges(t *testing.T) {
	if size, err := backlogFileSize(""); err != nil || size != 0 {
		t.Fatalf("backlogFileSize(\"\") = (%d, %v), want (0, nil)", size, err)
	}
	if size, err := backlogFileSize(filepath.Join(t.TempDir(), "missing.udb")); err != nil || size != 0 {
		t.Fatalf("backlogFileSize(missing) = (%d, %v), want (0, nil)", size, err)
	}

	// 目录路径：os.Stat 本身成功，因此「目录」并不能覆盖 stat 错误分支（记录该现状）。
	dirAsFile := t.TempDir()
	size, err := backlogFileSize(dirAsFile)
	if err != nil || size < 0 {
		t.Fatalf("backlogFileSize(dir) = (%d, %v), want (>=0, nil)", size, err)
	}

	// 真正的 stat 错误需要非 IsNotExist 的失败：Windows 上非法文件名字符可稳定触发。
	t.Run("stat error is wrapped as ErrPersistence", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("非 Windows 上 '?' 是合法文件名字符，os.Stat 只会返回 IsNotExist")
		}
		bad := filepath.Join(t.TempDir(), "bad?name.udb")
		size, err := backlogFileSize(bad)
		if !errors.Is(err, ErrPersistence) {
			t.Fatalf("backlogFileSize(bad name) error = %v, want ErrPersistence", err)
		}
		if size != 0 {
			t.Fatalf("backlogFileSize(bad name) size = %d, want 0", size)
		}

		// flushLocked 走同一个 helper（newBacklog 只拒绝路径分隔符）：stat 错误原样包装返回。
		dir := t.TempDir()
		b := testNewBacklog(t, backlogConfig{Dir: dir, FileName: "bad?name.udb", MemMax: 2, BatchSize: 1}, NopLogger())
		if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b")}); err != nil {
			t.Fatalf("add: %v", err)
		}
		if err := b.flush(); !errors.Is(err, ErrPersistence) {
			t.Fatalf("flush stat error = %v, want ErrPersistence", err)
		}
		if got := b.len(); got != 1 {
			t.Fatalf("len() after stat-failed flush = %d, want 1", got)
		}
	})
}

// TestBacklogBranch_WarnBudget 覆盖 warnBacklog 的告警预算（超出后静默）与 nil logger 防御。
func TestBacklogBranch_WarnBudget(t *testing.T) {
	dir := t.TempDir()
	name := "budget.udb"
	var fileBytes []byte
	for i := 0; i < backlogWarnBudget+4; i++ {
		rec := testBacklogRecord(t, int64(i), fmt.Sprintf("rec-%d", i), []byte("body"))
		rec[4] ^= 0xFF // 破坏 CRC，但记录结构完整，解析会继续到下一条
		fileBytes = append(fileBytes, rec...)
	}
	testWriteFile(t, dir, name, fileBytes)

	logger := &recordingLogger{}
	b := testNewBacklog(t, backlogConfig{Dir: dir, FileName: name, MemMax: 100, BatchSize: 4}, logger)
	n, err := b.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n != 0 {
		t.Fatalf("load count = %d, want 0 (all records corrupted)", n)
	}
	if got := logger.count(); got != backlogWarnBudget {
		t.Fatalf("warnings = %d, want exactly backlogWarnBudget=%d", got, backlogWarnBudget)
	}

	// logger 为 nil 的防御分支：预算不递减、不 panic。
	nilLog := &backlog{}
	budget := backlogWarnBudget
	nilLog.warnBacklog(&budget, "backlog: nil logger %d", 1)
	if budget != backlogWarnBudget {
		t.Fatalf("nil logger consumed budget: %d -> %d", backlogWarnBudget, budget)
	}

	// 预算耗尽后的静默分支。
	zeroBudget := 0
	counting := &recordingLogger{}
	(&backlog{logger: counting}).warnBacklog(&zeroBudget, "backlog: budget exhausted")
	if counting.count() != 0 {
		t.Fatalf("exhausted budget still emitted %d warning(s)", counting.count())
	}
}

// TestBacklogBranch_DecodeSkipsAckedIDs 覆盖 decodeRecordsLocked 跳过已确认 ID 的分支。
func TestBacklogBranch_DecodeSkipsAckedIDs(t *testing.T) {
	dir := t.TempDir()
	name := "acked-decode.udb"
	var fileBytes []byte
	fileBytes = append(fileBytes, testBacklogRecord(t, 20, "acked-20", []byte("a"))...)
	fileBytes = append(fileBytes, testBacklogRecord(t, 21, "fresh-21", []byte("b"))...)
	testWriteFile(t, dir, name, fileBytes)

	b := testNewBacklog(t, backlogConfig{Dir: dir, FileName: name, MemMax: 4, BatchSize: 2}, NopLogger())
	b.del(20) // 只确认 20：21 仍应重放
	n, err := b.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n != 1 {
		t.Fatalf("load count = %d, want 1 (only unacked id 21 replayed)", n)
	}
	items := b.pending(0)
	if len(items) != 1 || items[0].ID != 21 || items[0].Label != "fresh-21" {
		t.Fatalf("pending after load = %+v, want only id 21", items)
	}
}

// TestBacklogBranch_CloneBytesEdgeCases 覆盖 cloneBacklogBytes 对 nil/空切片统一返回 nil 的分支。
func TestBacklogBranch_CloneBytesEdgeCases(t *testing.T) {
	if got := cloneBacklogBytes(nil); got != nil {
		t.Fatalf("cloneBacklogBytes(nil) = %v, want nil", got)
	}
	if got := cloneBacklogBytes([]byte{}); got != nil {
		t.Fatalf("cloneBacklogBytes(empty) = %v, want nil", got)
	}

	in := []byte{7, 8, 9}
	out := cloneBacklogBytes(in)
	if !bytes.Equal(out, in) {
		t.Fatalf("cloneBacklogBytes = %v, want %v", out, in)
	}
	out[0] = 0xFF
	if in[0] != 7 {
		t.Fatalf("cloneBacklogBytes aliases input slice")
	}
}

// TestBacklogBranch_ClosedMemoryOnlyErrorMethods 覆盖 Dir=="" 实例 close 后各错误返回值方法。
func TestBacklogBranch_ClosedMemoryOnlyErrorMethods(t *testing.T) {
	b := testNewBacklog(t, backlogConfig{FileName: "closed-mem.udb", MemMax: 2, BatchSize: 1}, NopLogger())
	if err := b.add(backlogItem{ID: 1, Label: "one", Body: []byte("b")}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if err := b.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := b.close(); err != nil {
		t.Fatalf("second close = %v, want nil (idempotent)", err)
	}

	if err := b.add(backlogItem{ID: 2, Label: "two", Body: []byte("b")}); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("add after close = %v, want ErrBacklogClosed", err)
	}
	if err := b.flush(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("flush after close = %v, want ErrBacklogClosed", err)
	}
	if err := b.compact(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("compact after close = %v, want ErrBacklogClosed", err)
	}
	if _, err := b.load(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("load after close = %v, want ErrBacklogClosed", err)
	}
}

// bdBranchRawRecord 构造一条「CRC 正确但 JSON 非法」的磁盘记录。
// 用于覆盖 compact/decode 的 JSON 解析失败分支。
func bdBranchRawRecord(t *testing.T, payload []byte) []byte {
	t.Helper()
	buf := make([]byte, backlogRecordHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[4:8], crc32.ChecksumIEEE(payload))
	copy(buf[backlogRecordHeaderSize:], payload)
	return buf
}

// bdBranchCorruptCRC 返回一份 CRC 字段被故意破坏的合法记录拷贝。
func bdBranchCorruptCRC(rec []byte) []byte {
	out := append([]byte{}, rec...)
	out[4] ^= 0xFF
	return out
}

// bdBranchReadRecords 解析积压文件并返回全部记录（用于断言 compact 重写后的文件内容）。
func bdBranchReadRecords(t *testing.T, path string) []backlogRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read backlog file %s: %v", path, err)
	}
	var out []backlogRecord
	for off := 0; off < len(data); {
		if len(data)-off < backlogRecordHeaderSize {
			t.Fatalf("truncated record header at offset %d in %s", off, path)
		}
		length := int(binary.LittleEndian.Uint32(data[off : off+4]))
		end := off + backlogRecordHeaderSize + length
		if length <= 0 || end > len(data) {
			t.Fatalf("bad record length %d at offset %d in %s", length, off, path)
		}
		var rec backlogRecord
		if err := json.Unmarshal(data[off+backlogRecordHeaderSize:end], &rec); err != nil {
			t.Fatalf("unmarshal record at offset %d in %s: %v", off, path, err)
		}
		out = append(out, rec)
		off = end
	}
	return out
}

// bdBranchNewDirect 直接构造 backlog 实例，用于测试 newBacklog 校验不会放行的内部防御分支。
func bdBranchNewDirect(cfg backlogConfig) *backlog {
	return &backlog{
		cfg:    cfg,
		logger: NopLogger(),
		path:   filepath.Join(cfg.Dir, cfg.FileName),
		items:  list.New(),
		index:  map[int64]*list.Element{},
		acked:  map[int64]struct{}{},
	}
}
