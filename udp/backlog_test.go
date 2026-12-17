package udp

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recordingLogger 记录 Warnf 调用，用于断言"损坏记录只告警、不打印业务数据"。
type recordingLogger struct {
	mu    sync.Mutex
	warns []string
}

func (l *recordingLogger) Debugf(string, ...interface{}) {}
func (l *recordingLogger) Infof(string, ...interface{})  {}
func (l *recordingLogger) Errorf(string, ...interface{}) {}

func (l *recordingLogger) Warnf(format string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, fmt.Sprintf(format, args...))
}

func (l *recordingLogger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.warns)
}

func (l *recordingLogger) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.warns))
	copy(out, l.warns)
	return out
}

// testBacklogRecord 按契约格式构造一条磁盘记录：uint32 length + uint32 crc32(JSON) + JSON，小端。
func testBacklogRecord(t *testing.T, id int64, label string, body []byte) []byte {
	t.Helper()
	payload, err := json.Marshal(backlogRecord{ID: id, Label: label, Body: body})
	if err != nil {
		t.Fatalf("marshal test record: %v", err)
	}
	buf := make([]byte, backlogRecordHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[4:8], crc32.ChecksumIEEE(payload))
	copy(buf[backlogRecordHeaderSize:], payload)
	return buf
}

func testWriteFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func testNewBacklog(t *testing.T, cfg backlogConfig, logger Logger) *backlog {
	t.Helper()
	b, err := newBacklog(cfg, logger)
	if err != nil {
		t.Fatalf("newBacklog(%+v): %v", cfg, err)
	}
	return b
}

func testBacklogIDs(items []backlogItem) []int64 {
	out := make([]int64, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func testWantIDs(t *testing.T, ctx string, got []backlogItem, want []int64) {
	t.Helper()
	ids := testBacklogIDs(got)
	if len(ids) != len(want) {
		t.Fatalf("%s: pending ids = %v, want %v", ctx, ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("%s: pending ids = %v, want %v (FIFO order)", ctx, ids, want)
		}
	}
}

func TestNewBacklogValidation(t *testing.T) {
	dir := t.TempDir()
	bad := []struct {
		name string
		cfg  backlogConfig
	}{
		{"empty file name", backlogConfig{Dir: dir, MemMax: 1, BatchSize: 1}},
		{"slash in file name", backlogConfig{Dir: dir, FileName: "sub/x.udb", MemMax: 1, BatchSize: 1}},
		{"backslash in file name", backlogConfig{Dir: dir, FileName: `sub\x.udb`, MemMax: 1, BatchSize: 1}},
		{"zero mem max", backlogConfig{Dir: dir, FileName: "a.udb", BatchSize: 1}},
		{"negative mem max", backlogConfig{Dir: dir, FileName: "a.udb", MemMax: -1, BatchSize: 1}},
		{"zero batch size", backlogConfig{Dir: dir, FileName: "a.udb", MemMax: 1}},
		{"negative batch size", backlogConfig{Dir: dir, FileName: "a.udb", MemMax: 1, BatchSize: -3}},
	}
	for _, tc := range bad {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			b, err := newBacklog(tc.cfg, NopLogger())
			if b != nil {
				t.Fatalf("newBacklog returned non-nil backlog on invalid config")
			}
			if err == nil {
				t.Fatalf("newBacklog(%+v) succeeded, want error", tc.cfg)
			}
			if !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("newBacklog(%+v) error = %v, want ErrInvalidArgument", tc.cfg, err)
			}
		})
	}

	t.Run("creates nested dir with empty backlog", func(t *testing.T) {
		nested := filepath.Join(dir, "nested", "logs")
		b := testNewBacklog(t, backlogConfig{Dir: nested, FileName: "cpu.udb", MemMax: 2, BatchSize: 2}, NopLogger())
		info, err := os.Stat(nested)
		if err != nil {
			t.Fatalf("stat nested dir: %v", err)
		}
		if !info.IsDir() {
			t.Fatalf("%s is not a directory", nested)
		}
		if b.len() != 0 {
			t.Fatalf("len() = %d, want 0", b.len())
		}
		if got := b.pending(0); len(got) != 0 {
			t.Fatalf("pending() = %v, want empty", got)
		}
		if err := b.close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	})
}

func TestBacklogMemoryAddDelPending(t *testing.T) {
	// Dir 为空：纯内存积压。
	b := testNewBacklog(t, backlogConfig{FileName: "mem.udb", MemMax: 4, BatchSize: 2}, NopLogger())

	for _, id := range []int64{3, 1, 2} {
		if err := b.add(backlogItem{ID: id, Label: fmt.Sprintf("label-%d", id), Body: []byte{byte(id)}}); err != nil {
			t.Fatalf("add(%d): %v", id, err)
		}
	}
	if got := b.len(); got != 3 {
		t.Fatalf("len() = %d, want 3", got)
	}
	testWantIDs(t, "pending(0)", b.pending(0), []int64{3, 1, 2})
	testWantIDs(t, "pending(-1)", b.pending(-1), []int64{3, 1, 2})
	testWantIDs(t, "pending(1)", b.pending(1), []int64{3})
	testWantIDs(t, "pending(2)", b.pending(2), []int64{3, 1})
	testWantIDs(t, "pending(99)", b.pending(99), []int64{3, 1, 2})

	// 快照必须是深拷贝，修改返回值不能影响内部状态。
	snapshot := b.pending(1)
	snapshot[0].Body[0] = 0xFF
	snapshot[0].Label = "mutated"
	if got := b.pending(1); got[0].Body[0] != 3 || got[0].Label != "label-3" {
		t.Fatalf("pending snapshot leaked internal state: %+v", got[0])
	}

	// 删除内存记录；未知 ID 是安全空操作。
	b.del(1)
	b.del(424242)
	if got := b.len(); got != 2 {
		t.Fatalf("len() after del = %d, want 2", got)
	}
	testWantIDs(t, "pending after del", b.pending(0), []int64{3, 2})

	// 重复 ID 原位更新，不增长、不改变 FIFO 位置。
	if err := b.add(backlogItem{ID: 3, Label: "updated", Body: []byte("new-body")}); err != nil {
		t.Fatalf("add duplicate id: %v", err)
	}
	if got := b.len(); got != 2 {
		t.Fatalf("len() after duplicate add = %d, want 2", got)
	}
	got := b.pending(0)
	testWantIDs(t, "pending after duplicate add", got, []int64{3, 2})
	if got[0].Label != "updated" || !bytes.Equal(got[0].Body, []byte("new-body")) {
		t.Fatalf("duplicate add did not update item: %+v", got[0])
	}

	// 填满到 MemMax，再加一条必须返回 ErrBacklogFull（Dir 为空时无落盘可退）。
	if err := b.add(backlogItem{ID: 10, Label: "l10", Body: []byte("x")}); err != nil {
		t.Fatalf("add(10): %v", err)
	}
	if err := b.add(backlogItem{ID: 11, Label: "l11", Body: []byte("x")}); err != nil {
		t.Fatalf("add(11): %v", err)
	}
	if got := b.len(); got != 4 {
		t.Fatalf("len() = %d, want 4", got)
	}
	err := b.add(backlogItem{ID: 12, Label: "l12", Body: []byte("x")})
	if !errors.Is(err, ErrBacklogFull) {
		t.Fatalf("add on full memory backlog error = %v, want ErrBacklogFull", err)
	}
	if got := b.len(); got != 4 {
		t.Fatalf("len() after failed add = %d, want 4", got)
	}
}

func TestBacklogFlushLoadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "roundtrip.udb", MemMax: 10, BatchSize: 2}
	b := testNewBacklog(t, cfg, &recordingLogger{})

	items := []backlogItem{
		{ID: 1, Label: "alpha", Body: []byte("a1")},
		{ID: 2, Label: "beta", Body: []byte("b2")},
		{ID: 3, Label: "gamma", Body: []byte("c3")},
	}
	for _, it := range items {
		if err := b.add(it); err != nil {
			t.Fatalf("add(%d): %v", it.ID, err)
		}
	}
	if err := b.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if got := b.len(); got != 0 {
		t.Fatalf("len() after flush = %d, want 0", got)
	}
	// 空内存 flush 是安全空操作。
	if err := b.flush(); err != nil {
		t.Fatalf("flush empty: %v", err)
	}

	path := filepath.Join(dir, cfg.FileName)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read backlog file: %v", err)
	}
	var want []byte
	for _, it := range items {
		want = append(want, testBacklogRecord(t, it.ID, it.Label, it.Body)...)
	}
	if !bytes.Equal(data, want) {
		t.Fatalf("on-disk record format mismatch:\n got %q\nwant %q", data, want)
	}

	b2 := testNewBacklog(t, cfg, &recordingLogger{})
	n, err := b2.load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n != len(items) {
		t.Fatalf("load count = %d, want %d", n, len(items))
	}
	loaded := b2.pending(0)
	testWantIDs(t, "loaded pending", loaded, []int64{1, 2, 3})
	for i, it := range items {
		if loaded[i].Label != it.Label || !bytes.Equal(loaded[i].Body, it.Body) {
			t.Fatalf("loaded[%d] = %+v, want %+v", i, loaded[i], it)
		}
	}
	// 再次 load 不重复入队。
	n2, err := b2.load()
	if err != nil {
		t.Fatalf("second load: %v", err)
	}
	if n2 != 0 || b2.len() != len(items) {
		t.Fatalf("second load count = %d, len = %d, want 0, %d", n2, b2.len(), len(items))
	}
}

func TestBacklogLoadCorruption(t *testing.T) {
	dir := t.TempDir()
	r1 := testBacklogRecord(t, 1, "alpha", []byte("first-body"))
	r2 := testBacklogRecord(t, 2, "beta", []byte("second-body"))
	r3 := testBacklogRecord(t, 3, "gamma", []byte("third-body"))
	valid := append(append(append([]byte{}, r1...), r2...), r3...)

	cases := []struct {
		name     string
		file     func() []byte
		wantIDs  []int64
		wantWarn bool
	}{
		{
			name: "crc tampered",
			file: func() []byte {
				out := append([]byte{}, valid...)
				out[len(r1)+4] ^= 0xFF // 第二条记录的 CRC 字段
				return out
			},
			wantIDs:  []int64{1, 3},
			wantWarn: true,
		},
		{
			name: "garbage tail",
			file: func() []byte {
				out := append([]byte{}, valid...)
				return append(out, 0xDE, 0xAD, 0xBE)
			},
			wantIDs:  []int64{1, 2, 3},
			wantWarn: true,
		},
		{
			name: "truncated tail",
			file: func() []byte {
				out := append([]byte{}, valid[:len(valid)-3]...)
				return out
			},
			wantIDs:  []int64{1, 2},
			wantWarn: true,
		},
		{
			name: "huge declared length",
			file: func() []byte {
				hdr := make([]byte, backlogRecordHeaderSize)
				binary.LittleEndian.PutUint32(hdr[0:4], 0xFFFFFF00)
				out := append([]byte{}, r1...)
				return append(out, hdr...)
			},
			wantIDs:  []int64{1},
			wantWarn: true,
		},
		{
			name: "malformed json",
			file: func() []byte {
				payload := []byte("this is not json")
				hdr := make([]byte, backlogRecordHeaderSize)
				binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(payload)))
				binary.LittleEndian.PutUint32(hdr[4:8], crc32.ChecksumIEEE(payload))
				out := append([]byte{}, r1...)
				out = append(out, hdr...)
				return append(out, payload...)
			},
			wantIDs:  []int64{1},
			wantWarn: true,
		},
		{
			name: "zero length record",
			file: func() []byte {
				hdr := make([]byte, backlogRecordHeaderSize)
				out := append([]byte{}, r1...)
				return append(out, hdr...)
			},
			wantIDs:  []int64{1},
			wantWarn: true,
		},
		{
			name: "duplicate id",
			file: func() []byte {
				out := append([]byte{}, r1...)
				return append(out, r1...)
			},
			wantIDs:  []int64{1},
			wantWarn: false,
		},
	}
	for i, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			name := fmt.Sprintf("corrupt-%d.udb", i)
			testWriteFile(t, dir, name, tc.file())
			logger := &recordingLogger{}
			b := testNewBacklog(t, backlogConfig{Dir: dir, FileName: name, MemMax: 100, BatchSize: 4}, logger)
			n, err := b.load()
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if n != len(tc.wantIDs) {
				t.Fatalf("load count = %d, want %d", n, len(tc.wantIDs))
			}
			testWantIDs(t, "load pending", b.pending(0), tc.wantIDs)
			if tc.wantWarn && logger.count() == 0 {
				t.Fatalf("corrupted record produced no warning")
			}
			if !tc.wantWarn && logger.count() != 0 {
				t.Fatalf("unexpected warning(s): %v", logger.all())
			}
		})
	}

	t.Run("warn does not leak record body", func(t *testing.T) {
		const secretBody = "super-secret-body-payload"
		leakRecord := testBacklogRecord(t, 7, "secret-label", []byte(secretBody))
		leakRecord[4] ^= 0xFF // CRC 损坏
		name := "privacy.udb"
		testWriteFile(t, dir, name, leakRecord)

		logger := &recordingLogger{}
		b := testNewBacklog(t, backlogConfig{Dir: dir, FileName: name, MemMax: 10, BatchSize: 2}, logger)
		n, err := b.load()
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if n != 0 {
			t.Fatalf("load count = %d, want 0 (only record is corrupted)", n)
		}
		if logger.count() == 0 {
			t.Fatalf("corrupted record produced no warning")
		}
		for _, warn := range logger.all() {
			if strings.Contains(warn, secretBody) || strings.Contains(warn, "secret-label") {
				t.Fatalf("warning leaked business data: %q", warn)
			}
		}
	})

	t.Run("missing and empty files", func(t *testing.T) {
		missing := testNewBacklog(t, backlogConfig{Dir: dir, FileName: "missing.udb", MemMax: 4, BatchSize: 2}, NopLogger())
		n, err := missing.load()
		if err != nil || n != 0 {
			t.Fatalf("load missing file = (%d, %v), want (0, nil)", n, err)
		}

		name := "empty.udb"
		testWriteFile(t, dir, name, nil)
		empty := testNewBacklog(t, backlogConfig{Dir: dir, FileName: name, MemMax: 4, BatchSize: 2}, &recordingLogger{})
		n, err = empty.load()
		if err != nil || n != 0 {
			t.Fatalf("load empty file = (%d, %v), want (0, nil)", n, err)
		}
	})
}

func TestBacklogCompact(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "compact.udb", MemMax: 10, BatchSize: 2}
	b := testNewBacklog(t, cfg, NopLogger())
	path := filepath.Join(dir, cfg.FileName)

	// 1) 运行期 flush 到磁盘、尚未确认的记录：compact 必须保留，不能静默丢数据。
	if err := b.add(backlogItem{ID: 1, Label: "old-1", Body: []byte("a")}); err != nil {
		t.Fatalf("add(1): %v", err)
	}
	if err := b.add(backlogItem{ID: 2, Label: "old-2", Body: []byte("b")}); err != nil {
		t.Fatalf("add(2): %v", err)
	}
	if err := b.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := b.compact(); err != nil {
		t.Fatalf("compact unacked disk records: %v", err)
	}
	if ids := testCountBacklogFile(t, path); len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("file records after compact = %v, want [1 2] (unacked disk records must survive)", ids)
	}
	if got := b.len(); got != 0 {
		t.Fatalf("len() after compact = %d, want 0", got)
	}

	b2 := testNewBacklog(t, cfg, NopLogger())
	n, err := b2.load()
	if err != nil || n != 2 {
		t.Fatalf("load after first compact = (%d, %v), want (2, nil)", n, err)
	}
	testWantIDs(t, "load after first compact", b2.pending(0), []int64{1, 2})

	// 2) 已确认（ACK）的磁盘记录在 compact 时被回收。
	b.del(1)
	b.del(2)
	if err := b.compact(); err != nil {
		t.Fatalf("compact acked disk records: %v", err)
	}
	if ids := testCountBacklogFile(t, path); len(ids) != 0 {
		t.Fatalf("file records after ack+compact = %v, want none", ids)
	}

	// 3) 内存 pending 与已删除混合：文件只保留内存 pending。
	if err := b.add(backlogItem{ID: 3, Label: "new-3", Body: []byte("c")}); err != nil {
		t.Fatalf("add(3): %v", err)
	}
	if err := b.add(backlogItem{ID: 4, Label: "new-4", Body: []byte("d")}); err != nil {
		t.Fatalf("add(4): %v", err)
	}
	b.del(3)
	if err := b.compact(); err != nil {
		t.Fatalf("compact memory pending: %v", err)
	}
	if ids := testCountBacklogFile(t, path); len(ids) != 1 || ids[0] != 4 {
		t.Fatalf("file records after compact = %v, want [4]", ids)
	}
	if got := b.len(); got != 1 {
		t.Fatalf("len() after compact = %d, want 1 (compact must not clear memory)", got)
	}

	b3 := testNewBacklog(t, cfg, NopLogger())
	n, err = b3.load()
	if err != nil || n != 1 {
		t.Fatalf("load after second compact = (%d, %v), want (1, nil)", n, err)
	}
	testWantIDs(t, "load after second compact", b3.pending(0), []int64{4})

	b.del(4)
	if err := b.compact(); err != nil {
		t.Fatalf("compact empty: %v", err)
	}
	if ids := testCountBacklogFile(t, path); len(ids) != 0 {
		t.Fatalf("file records after empty compact = %v, want none", ids)
	}
	b4 := testNewBacklog(t, cfg, NopLogger())
	if n, err := b4.load(); err != nil || n != 0 {
		t.Fatalf("load after empty compact = (%d, %v), want (0, nil)", n, err)
	}
}
func TestBacklogFileIsolation(t *testing.T) {
	dir := t.TempDir()
	cfgA := backlogConfig{Dir: dir, FileName: "client-a.udb", MemMax: 4, BatchSize: 2}
	cfgB := backlogConfig{Dir: dir, FileName: "client-b.udb", MemMax: 4, BatchSize: 2}

	a := testNewBacklog(t, cfgA, NopLogger())
	if err := a.add(backlogItem{ID: 100, Label: "a", Body: []byte("only-a")}); err != nil {
		t.Fatalf("add to a: %v", err)
	}
	if err := a.flush(); err != nil {
		t.Fatalf("flush a: %v", err)
	}

	bb := testNewBacklog(t, cfgB, NopLogger())
	if err := bb.add(backlogItem{ID: 200, Label: "b", Body: []byte("only-b")}); err != nil {
		t.Fatalf("add to b: %v", err)
	}
	if err := bb.flush(); err != nil {
		t.Fatalf("flush b: %v", err)
	}

	aLoad := testNewBacklog(t, cfgA, NopLogger())
	n, err := aLoad.load()
	if err != nil || n != 1 {
		t.Fatalf("a load = (%d, %v), want (1, nil)", n, err)
	}
	testWantIDs(t, "a pending", aLoad.pending(0), []int64{100})

	bLoad := testNewBacklog(t, cfgB, NopLogger())
	n, err = bLoad.load()
	if err != nil || n != 1 {
		t.Fatalf("b load = (%d, %v), want (1, nil)", n, err)
	}
	testWantIDs(t, "b pending", bLoad.pending(0), []int64{200})

	// 不同目录同名文件也互不干扰。
	dir2 := t.TempDir()
	other := testNewBacklog(t, backlogConfig{Dir: dir2, FileName: "client-a.udb", MemMax: 4, BatchSize: 2}, NopLogger())
	if err := other.add(backlogItem{ID: 300, Label: "other", Body: []byte("dir2")}); err != nil {
		t.Fatalf("add other: %v", err)
	}
	if err := other.flush(); err != nil {
		t.Fatalf("flush other: %v", err)
	}
	otherLoad := testNewBacklog(t, backlogConfig{Dir: dir2, FileName: "client-a.udb", MemMax: 4, BatchSize: 2}, NopLogger())
	n, err = otherLoad.load()
	if err != nil || n != 1 {
		t.Fatalf("other load = (%d, %v), want (1, nil)", n, err)
	}
	testWantIDs(t, "other pending", otherLoad.pending(0), []int64{300})
}

func TestBacklogFileMaxBytes(t *testing.T) {
	t.Run("flush over limit returns ErrPersistence and keeps memory", func(t *testing.T) {
		dir := t.TempDir()
		one := testBacklogRecord(t, 1, "label", []byte("body"))
		cfg := backlogConfig{Dir: dir, FileName: "limit.udb", MemMax: 5, BatchSize: 2, FileMaxBytes: int64(len(one)) - 1}
		b := testNewBacklog(t, cfg, NopLogger())
		if err := b.add(backlogItem{ID: 1, Label: "label", Body: []byte("body")}); err != nil {
			t.Fatalf("add: %v", err)
		}
		err := b.flush()
		if !errors.Is(err, ErrPersistence) {
			t.Fatalf("flush error = %v, want ErrPersistence", err)
		}
		if got := b.len(); got != 1 {
			t.Fatalf("len() after failed flush = %d, want 1 (memory retained)", got)
		}
	})

	t.Run("exact limit accepted, next append rejected", func(t *testing.T) {
		dir := t.TempDir()
		one := testBacklogRecord(t, 1, "label", []byte("body"))
		cfg := backlogConfig{Dir: dir, FileName: "limit.udb", MemMax: 5, BatchSize: 1, FileMaxBytes: int64(len(one))}
		b := testNewBacklog(t, cfg, NopLogger())
		if err := b.add(backlogItem{ID: 1, Label: "label", Body: []byte("body")}); err != nil {
			t.Fatalf("add: %v", err)
		}
		if err := b.flush(); err != nil {
			t.Fatalf("flush at exact limit: %v", err)
		}
		info, err := os.Stat(filepath.Join(dir, cfg.FileName))
		if err != nil {
			t.Fatalf("stat backlog file: %v", err)
		}
		if info.Size() != int64(len(one)) {
			t.Fatalf("file size = %d, want %d", info.Size(), len(one))
		}
		if err := b.add(backlogItem{ID: 2, Label: "label", Body: []byte("body")}); err != nil {
			t.Fatalf("add(2): %v", err)
		}
		if err := b.flush(); !errors.Is(err, ErrPersistence) {
			t.Fatalf("flush over limit error = %v, want ErrPersistence", err)
		}
	})

	t.Run("add triggers flush and propagates persistence error", func(t *testing.T) {
		dir := t.TempDir()
		one := testBacklogRecord(t, 1, "label", []byte("body"))
		cfg := backlogConfig{Dir: dir, FileName: "limit.udb", MemMax: 1, BatchSize: 1, FileMaxBytes: int64(len(one)) - 1}
		b := testNewBacklog(t, cfg, NopLogger())
		if err := b.add(backlogItem{ID: 1, Label: "label", Body: []byte("body")}); err != nil {
			t.Fatalf("add(1): %v", err)
		}
		err := b.add(backlogItem{ID: 2, Label: "label", Body: []byte("body")})
		if !errors.Is(err, ErrPersistence) {
			t.Fatalf("add over limit error = %v, want ErrPersistence", err)
		}
		if got := b.len(); got != 1 {
			t.Fatalf("len() = %d, want 1", got)
		}
	})
}

func TestBacklogCloseIdempotent(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "close.udb", MemMax: 10, BatchSize: 2}
	b := testNewBacklog(t, cfg, NopLogger())

	// 已 flush 的 A/B 在 ACK 后应被回收；内存 pending C 在 close 时落盘。
	if err := b.add(backlogItem{ID: 1, Label: "a", Body: []byte("a")}); err != nil {
		t.Fatalf("add(1): %v", err)
	}
	if err := b.add(backlogItem{ID: 2, Label: "b", Body: []byte("b")}); err != nil {
		t.Fatalf("add(2): %v", err)
	}
	if err := b.flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if err := b.add(backlogItem{ID: 3, Label: "c", Body: []byte("c")}); err != nil {
		t.Fatalf("add(3): %v", err)
	}
	b.del(1)
	b.del(2)
	if err := b.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := b.close(); err != nil {
		t.Fatalf("second close = %v, want nil (idempotent)", err)
	}
	if ids := testCountBacklogFile(t, filepath.Join(dir, cfg.FileName)); len(ids) != 1 || ids[0] != 3 {
		t.Fatalf("file records after close = %v, want [3]", ids)
	}

	// close 后带错误返回的方法都应报 ErrBacklogClosed。
	if err := b.add(backlogItem{ID: 4, Label: "d", Body: []byte("d")}); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("add after close error = %v, want ErrBacklogClosed", err)
	}
	if err := b.flush(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("flush after close error = %v, want ErrBacklogClosed", err)
	}
	if err := b.compact(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("compact after close error = %v, want ErrBacklogClosed", err)
	}
	if _, err := b.load(); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("load after close error = %v, want ErrBacklogClosed", err)
	}

	reloaded := testNewBacklog(t, cfg, NopLogger())
	n, err := reloaded.load()
	if err != nil || n != 1 {
		t.Fatalf("load after close = (%d, %v), want (1, nil)", n, err)
	}
	testWantIDs(t, "load after close", reloaded.pending(0), []int64{3})

	// 未确认的磁盘记录在 close 时不能被丢掉（这是运行期 flush + 停机的数据安全边界）。
	cfg2 := backlogConfig{Dir: dir, FileName: "close-unacked.udb", MemMax: 10, BatchSize: 2}
	b2 := testNewBacklog(t, cfg2, NopLogger())
	if err := b2.add(backlogItem{ID: 11, Label: "u1", Body: []byte("u1")}); err != nil {
		t.Fatalf("add(11): %v", err)
	}
	if err := b2.add(backlogItem{ID: 12, Label: "u2", Body: []byte("u2")}); err != nil {
		t.Fatalf("add(12): %v", err)
	}
	if err := b2.flush(); err != nil {
		t.Fatalf("flush unacked: %v", err)
	}
	if err := b2.close(); err != nil {
		t.Fatalf("close unacked: %v", err)
	}
	if ids := testCountBacklogFile(t, filepath.Join(dir, cfg2.FileName)); len(ids) != 2 {
		t.Fatalf("unacked records lost on close: got %v, want 2 records", ids)
	}
	reloaded2 := testNewBacklog(t, cfg2, NopLogger())
	if n, err := reloaded2.load(); err != nil || n != 2 {
		t.Fatalf("load unacked after close = (%d, %v), want (2, nil)", n, err)
	}

	// 纯内存实例的 close 同样幂等。
	mem := testNewBacklog(t, backlogConfig{FileName: "mem.udb", MemMax: 2, BatchSize: 1}, NopLogger())
	if err := mem.close(); err != nil {
		t.Fatalf("memory-only close: %v", err)
	}
	if err := mem.close(); err != nil {
		t.Fatalf("memory-only second close: %v", err)
	}
	if err := mem.add(backlogItem{ID: 1}); !errors.Is(err, ErrBacklogClosed) {
		t.Fatalf("memory-only add after close error = %v, want ErrBacklogClosed", err)
	}
}
func TestBacklogConcurrentAccessSmoke(t *testing.T) {
	dir := t.TempDir()
	cfg := backlogConfig{Dir: dir, FileName: "concurrent.udb", MemMax: 8, BatchSize: 3}
	b := testNewBacklog(t, cfg, NopLogger())

	const goroutines = 10
	const perGoroutine = 40

	var wg sync.WaitGroup
	var errMu sync.Mutex
	var errs []string
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		defer errMu.Unlock()
		errs = append(errs, err.Error())
	}

	for g := 0; g < goroutines; g++ {
		g := g
		wg.Add(1)
		go func() {
			defer wg.Done()
			base := int64(g * 1000)
			for i := 0; i < perGoroutine; i++ {
				id := base + int64(i)
				recordErr(b.add(backlogItem{
					ID:    id,
					Label: fmt.Sprintf("g%d", g),
					Body:  []byte{byte(i), byte(g)},
				}))
				if i%5 == 0 {
					b.del(base + int64(i-1)) // 重复删除/未知 ID 都必须安全
				}
				_ = b.len()
				_ = b.pending(3)
				if i%7 == 0 {
					recordErr(b.flush())
				}
			}
		}()
	}
	wg.Wait()

	if len(errs) != 0 {
		t.Fatalf("concurrent operations returned errors: %v", errs)
	}

	pendingBeforeClose := b.len()
	if err := b.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reloaded := testNewBacklog(t, cfg, NopLogger())
	n, err := reloaded.load()
	if err != nil {
		t.Fatalf("load after concurrent close: %v", err)
	}
	// 正确语义：close 不能丢任何未确认数据，因此磁盘上可能同时存在「内存 pending」与
	// 「运行期已 flush 且未 ACK」的记录，load 数量应 >= 关闭时的内存 pending。
	if n < pendingBeforeClose {
		t.Fatalf("load count after close = %d, want >= %d (close must not lose pending data)", n, pendingBeforeClose)
	}
	if got := reloaded.len(); got != n {
		t.Fatalf("len after load = %d, want %d", got, n)
	}
}

// testCountBacklogFile 解析积压文件中的记录 ID 序列，只用于断言文件内容。
func testCountBacklogFile(t *testing.T, path string) []int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var ids []int64
	for off := 0; off < len(data); {
		if len(data)-off < backlogRecordHeaderSize {
			t.Fatalf("truncated header at offset %d in %s", off, path)
		}
		length := int(binary.LittleEndian.Uint32(data[off : off+4]))
		end := off + backlogRecordHeaderSize + length
		if length <= 0 || end > len(data) {
			t.Fatalf("bad record length %d at offset %d in %s", length, off, path)
		}
		var rec backlogRecord
		if err := json.Unmarshal(data[off+backlogRecordHeaderSize:end], &rec); err != nil {
			t.Fatalf("unmarshal record at offset %d: %v", off, err)
		}
		ids = append(ids, rec.ID)
		off = end
	}
	return ids
}
