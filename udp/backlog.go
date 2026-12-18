package udp

// 客户端积压队列（实例级，PLAN.md C11/C6/C10）。
//
// 设计要点：
//   - 积压属于具体客户端实例，不存在任何包级全局状态；
//   - 磁盘只追加（append-only），每条记录带长度与 CRC，崩溃后最多丢失/跳过尾部；
//   - 启动只扫描调用方给定的 Dir + FileName，绝不猜测 "*.udb"；
//   - 未确认数据在内存（container/list 保持 FIFO），flush 追加落盘后清空内存；
//   - del 只删内存：已经 flush 的旧记录留在磁盘上，等 compact 原子重写文件回收；
//   - 所有导出方法（以及所有方法）都通过内部 mutex 串行化，可并发调用。

import (
	"container/list"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// backlogRecordHeaderSize 是磁盘单条记录的前缀长度：
	// uint32 负载长度 + uint32 crc32(JSON 负载)，均小端（PLAN.md 记录格式）。
	backlogRecordHeaderSize = 8
	// backlogFileMode 是积压文件的权限位。
	backlogFileMode = 0o644
	// backlogWarnBudget 限制单个文件解析过程中的告警条数，避免损坏文件刷爆日志。
	// 超出预算后静默跳过剩余损坏记录（不影响有效记录读取）。
	backlogWarnBudget = 16
)

// backlogItem 是一条待确认的积压数据（内存表示）。
type backlogItem struct {
	ID    int64
	Label string
	Body  []byte
}

// backlogConfig 是积压队列的构造配置。
type backlogConfig struct {
	// Dir 是落盘目录；为空表示纯内存积压（不落盘）。
	Dir string
	// FileName 是积压文件名（固定，不含路径分隔符；Dir 为空时也要求非空以便校验）。
	FileName string
	// MemMax 是内存积压上限（>=1）。
	MemMax int
	// BatchSize 是 flush/compact 每次落盘的记录批大小（>=1）。
	BatchSize int
	// FileMaxBytes >0 时限制积压文件的最大字节数，追加前会预检并返回 ErrPersistence。
	FileMaxBytes int64
	// DisableSync 关闭每批 fsync（默认 false 表示开启）。关闭后吞吐更高，
	// 但崩溃时可能丢失最后一批尚未刷盘的数据（PERF-05）。
	DisableSync bool
}

// backlogRecord 是磁盘记录的 JSON 结构（字段名固定，便于向后兼容）。
type backlogRecord struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
	Body  []byte `json:"body"`
}

// backlog 是单个客户端实例的积压队列。
type backlog struct {
	cfg    backlogConfig
	logger Logger
	path   string // Dir+FileName 解析后的绝对路径；Dir 为空时为空串

	mu         sync.Mutex
	items      *list.List              // 元素类型为 *backlogItem，FIFO
	index      map[int64]*list.Element // ID -> 元素，用于去重与快速删除
	acked      map[int64]struct{}      // 已确认 ID（可能仍在磁盘记录里，compact 时回收）
	ackedOrder []int64
	closed     bool
}

// backlogAckedMax 限制内存中「已确认 ID」集合大小；溢出时淘汰最旧记录。
// 被淘汰的已确认 ID 若仍在磁盘上，会在重启后被重放，由服务端 msgID 去重兜底（at-least-once）。
const backlogAckedMax = 8192

// newBacklog 构造一个积压队列。
//
// 校验：FileName 非空且不含路径分隔符；MemMax>=1；BatchSize>=1。
// Dir 非空时创建目录（0755），之后只使用 Dir/FileName，不扫描其它文件。
func newBacklog(cfg backlogConfig, logger Logger) (*backlog, error) {
	if cfg.FileName == "" {
		return nil, fmt.Errorf("%w: backlog file name is empty", ErrInvalidArgument)
	}
	if strings.ContainsAny(cfg.FileName, `/\`) {
		return nil, fmt.Errorf("%w: backlog file name contains a path separator", ErrInvalidArgument)
	}
	if cfg.MemMax < 1 {
		return nil, fmt.Errorf("%w: backlog memory limit must be >= 1", ErrInvalidArgument)
	}
	if cfg.BatchSize < 1 {
		return nil, fmt.Errorf("%w: backlog batch size must be >= 1", ErrInvalidArgument)
	}
	if logger == nil {
		// 未注入 Logger 时静默，避免库在未配置日志时向 stderr 输出。
		logger = nopLogger{}
	}
	b := &backlog{
		cfg:    cfg,
		logger: logger,
		items:  list.New(),
		index:  make(map[int64]*list.Element),
		acked:  make(map[int64]struct{}),
	}
	if cfg.Dir != "" {
		if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
			return nil, fmt.Errorf("%w: create backlog dir: %v", ErrPersistence, err)
		}
		b.path = filepath.Join(cfg.Dir, cfg.FileName)
	}
	return b, nil
}

// add 入队一条积压数据（Body 会被拷贝，调用方可复用切片）。
//
// 内存已满时：Dir 为空返回 ErrBacklogFull；否则先 flush 再入队，
// flush 失败时原样返回其错误（errors.Is(err, ErrPersistence) 可判定），且不丢内存数据。
// 若 ID 已在内存中，则原位更新（保持 FIFO 位置），不重复入队。
func (b *backlog) add(item backlogItem) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrBacklogClosed
	}
	if elem, ok := b.index[item.ID]; ok {
		existing := elem.Value.(*backlogItem)
		existing.Label = item.Label
		existing.Body = cloneBacklogBytes(item.Body)
		return nil
	}
	if b.items.Len() >= b.cfg.MemMax {
		if b.cfg.Dir == "" {
			return fmt.Errorf("%w: memory backlog reached %d items", ErrBacklogFull, b.cfg.MemMax)
		}
		if err := b.flushLocked(); err != nil {
			return err
		}
		if b.items.Len() >= b.cfg.MemMax {
			return fmt.Errorf("%w: memory backlog reached %d items after flush", ErrBacklogFull, b.cfg.MemMax)
		}
	}
	b.index[item.ID] = b.items.PushBack(&backlogItem{
		ID:    item.ID,
		Label: item.Label,
		Body:  cloneBacklogBytes(item.Body),
	})
	return nil
}

// del 从内存积压中删除指定 ID，并记录该 ID 已确认（用于 compact 回收磁盘上的历史记录）。
// 不存在的 ID 是安全的空操作。
func (b *backlog) del(id int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if elem, ok := b.index[id]; ok {
		b.items.Remove(elem)
		delete(b.index, id)
	}
	b.markAckedLocked(id)
}

func (b *backlog) markAckedLocked(id int64) {
	if _, ok := b.acked[id]; ok {
		return
	}
	b.acked[id] = struct{}{}
	b.ackedOrder = append(b.ackedOrder, id)
	if len(b.ackedOrder) > backlogAckedMax {
		oldest := b.ackedOrder[0]
		b.ackedOrder = b.ackedOrder[1:]
		delete(b.acked, oldest)
	}
}

// len 返回当前内存积压条数。
func (b *backlog) len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.items.Len()
}

// item 返回指定 ID 的积压项快照（用于 ACK 回调里拿到 label 等元数据）。
func (b *backlog) item(id int64) (backlogItem, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	elem, ok := b.index[id]
	if !ok {
		return backlogItem{}, false
	}
	it := elem.Value.(*backlogItem)
	return backlogItem{ID: it.ID, Label: it.Label, Body: cloneBacklogBytes(it.Body)}, true
}

// pending 返回内存积压的 FIFO 快照（不删除任何数据）。
// limit<=0 表示全部；Body 为深拷贝，调用方修改返回值不会影响内部状态。
func (b *backlog) pending(limit int) []backlogItem {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := b.items.Len()
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]backlogItem, 0, n)
	elem := b.items.Front()
	for i := 0; i < n && elem != nil; i++ {
		it := elem.Value.(*backlogItem)
		out = append(out, backlogItem{ID: it.ID, Label: it.Label, Body: cloneBacklogBytes(it.Body)})
		elem = elem.Next()
	}
	return out
}

// flush 把内存中的全部积压追加落盘，成功后才清空内存。
//
// Dir 为空（纯内存）或内存为空时是安全空操作。批大小由 BatchSize 决定，
// 每批写入后 fsync；若中途失败，已落盘的批次从内存移除，未落盘的保留在内存。
func (b *backlog) flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrBacklogClosed
	}
	return b.flushLocked()
}

// load 读取自己的积压文件并把全部记录载入内存，返回本次新增的条数。
//
// 文件不存在视为空的积压（0, nil）。重复 ID 跳过；CRC/长度/JSON 损坏的记录告警后跳过；
// 尾部截断立即停止（之前已解析的记录全部保留）。任何情况下都不会 panic。
func (b *backlog) load() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return 0, ErrBacklogClosed
	}
	if b.cfg.Dir == "" {
		return 0, nil
	}
	data, err := os.ReadFile(b.path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("%w: read backlog file: %v", ErrPersistence, err)
	}
	return b.decodeRecordsLocked(data), nil
}

// compact 原子重写积压文件：保留「未确认」数据（内存 pending + 磁盘上尚未确认的历史记录），
// 回收已确认（ACK）的记录，避免积压文件无限增长。Dir 为空时是安全空操作。
//
// 先写同目录临时文件并 fsync，再 rename 覆盖正式文件；Windows 上 rename 覆盖
// 已存在文件可能失败，此时回退为 remove + rename。
func (b *backlog) compact() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return ErrBacklogClosed
	}
	return b.compactLocked()
}

// close 关闭积压队列，幂等（重复调用返回 nil）。
//
// Dir 非空时把内存 pending 以 compact 方式落盘（重写文件），保证下次启动可回读。
func (b *backlog) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	if b.cfg.Dir == "" {
		return nil
	}
	return b.compactLocked()
}

// flushLocked 要求已持有 b.mu。
func (b *backlog) flushLocked() error {
	if b.cfg.Dir == "" || b.items.Len() == 0 {
		return nil
	}

	type encodedRecord struct {
		elem *list.Element
		id   int64
		raw  []byte
	}
	records := make([]encodedRecord, 0, b.items.Len())
	var total int64
	for elem := b.items.Front(); elem != nil; elem = elem.Next() {
		it := elem.Value.(*backlogItem)
		raw, err := encodeBacklogRecord(it)
		if err != nil {
			return fmt.Errorf("%w: encode backlog record: %v", ErrPersistence, err)
		}
		records = append(records, encodedRecord{elem: elem, id: it.ID, raw: raw})
		total += int64(len(raw))
	}

	existing, err := backlogFileSize(b.path)
	if err != nil {
		return err
	}
	if b.cfg.FileMaxBytes > 0 && existing+total > b.cfg.FileMaxBytes {
		return fmt.Errorf("%w: backlog file would exceed %d bytes", ErrPersistence, b.cfg.FileMaxBytes)
	}

	f, err := os.OpenFile(b.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, backlogFileMode)
	if err != nil {
		return fmt.Errorf("%w: open backlog file: %v", ErrPersistence, err)
	}

	batchSize := b.cfg.BatchSize
	if batchSize < 1 {
		batchSize = 1
	}
	var writeErr error
	for start := 0; start < len(records); start += batchSize {
		end := start + batchSize
		if end > len(records) {
			end = len(records)
		}
		buf := make([]byte, 0, 256)
		for i := start; i < end; i++ {
			buf = append(buf, records[i].raw...)
		}
		if _, werr := f.Write(buf); werr != nil {
			writeErr = fmt.Errorf("%w: append backlog records: %v", ErrPersistence, werr)
			break
		}
		if !b.cfg.DisableSync {
			if serr := f.Sync(); serr != nil {
				writeErr = fmt.Errorf("%w: sync backlog file: %v", ErrPersistence, serr)
				break
			}
		} // 已成功落盘的批次移出内存，避免重试时重复追加。
		for i := start; i < end; i++ {
			b.items.Remove(records[i].elem)
			delete(b.index, records[i].id)
		}
	}
	if cerr := f.Close(); cerr != nil && writeErr == nil {
		writeErr = fmt.Errorf("%w: close backlog file: %v", ErrPersistence, cerr)
	}
	return writeErr
}

// compactLocked 要求已持有 b.mu。
func (b *backlog) compactLocked() error {
	if b.cfg.Dir == "" {
		return nil
	}

	// 1) 保留磁盘上「未确认且不在内存」的历史记录（运行期 flush 落盘、尚未收到 ACK 的数据），
	//    同时回收已确认（b.acked）与已回到内存（b.index，会由内存版本重写）的记录。
	var buf []byte
	if data, rerr := os.ReadFile(b.path); rerr == nil {
		off := 0
		for off < len(data) {
			if len(data)-off < backlogRecordHeaderSize {
				break
			}
			length := int(binary.LittleEndian.Uint32(data[off : off+4]))
			wantCRC := binary.LittleEndian.Uint32(data[off+4 : off+8])
			recordEnd := uint64(off) + uint64(backlogRecordHeaderSize) + uint64(length)
			if length <= 0 || recordEnd > uint64(len(data)) {
				break
			}
			payload := data[off+backlogRecordHeaderSize : int(recordEnd)]
			if crc32.ChecksumIEEE(payload) != wantCRC {
				off = int(recordEnd)
				continue
			}
			var rec backlogRecord
			if jerr := json.Unmarshal(payload, &rec); jerr != nil {
				off = int(recordEnd)
				continue
			}
			off = int(recordEnd)
			if _, ok := b.index[rec.ID]; ok {
				continue
			}
			if _, ok := b.acked[rec.ID]; ok {
				continue
			}
			raw, encErr := encodeBacklogRecord(&backlogItem{ID: rec.ID, Label: rec.Label, Body: rec.Body})
			if encErr != nil {
				return fmt.Errorf("%w: encode backlog record: %v", ErrPersistence, encErr)
			}
			buf = append(buf, raw...)
		}
	} else if !os.IsNotExist(rerr) {
		return fmt.Errorf("%w: read backlog file: %v", ErrPersistence, rerr)
	}

	// 2) 追加当前内存 pending（更新的数据排在后面，保持 FIFO 大致顺序）。
	for elem := b.items.Front(); elem != nil; elem = elem.Next() {
		raw, err := encodeBacklogRecord(elem.Value.(*backlogItem))
		if err != nil {
			return fmt.Errorf("%w: encode backlog record: %v", ErrPersistence, err)
		}
		buf = append(buf, raw...)
	}

	tmp, err := os.CreateTemp(b.cfg.Dir, b.cfg.FileName+".compact-*")
	if err != nil {
		return fmt.Errorf("%w: create backlog temp file: %v", ErrPersistence, err)
	}
	tmpPath := tmp.Name()
	fail := func(cause error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("%w: rewrite backlog file: %v", ErrPersistence, cause)
	}
	if _, werr := tmp.Write(buf); werr != nil {
		return fail(werr)
	}
	if !b.cfg.DisableSync {
		if serr := tmp.Sync(); serr != nil {
			return fail(serr)
		}
	}
	_ = tmp.Chmod(backlogFileMode)
	if cerr := tmp.Close(); cerr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("%w: close backlog temp file: %v", ErrPersistence, cerr)
	}

	if rerr := os.Rename(tmpPath, b.path); rerr != nil {
		// Windows 上覆盖已存在文件可能失败（共享/权限/句柄），回退 remove+rename。
		if rmErr := os.Remove(b.path); rmErr != nil && !os.IsNotExist(rmErr) {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("%w: replace backlog file: %v", ErrPersistence, rerr)
		}
		if rerr2 := os.Rename(tmpPath, b.path); rerr2 != nil {
			_ = os.Remove(tmpPath)
			return fmt.Errorf("%w: rename backlog temp file: %v", ErrPersistence, rerr2)
		}
	}

	// 3) 已确认集合已经被落盘结果消化。
	b.acked = make(map[int64]struct{})
	b.ackedOrder = nil
	return nil
}

// decodeRecordsLocked 解析完整文件字节；要求已持有 b.mu。
func (b *backlog) decodeRecordsLocked(data []byte) int {
	loaded := 0
	warnings := backlogWarnBudget
	off := 0
	for off < len(data) {
		if len(data)-off < backlogRecordHeaderSize {
			b.warnBacklog(&warnings, "backlog: skip truncated tail at offset %d (%d bytes remaining)",
				off, len(data)-off)
			break
		}
		length := int(binary.LittleEndian.Uint32(data[off : off+4]))
		wantCRC := binary.LittleEndian.Uint32(data[off+4 : off+8])
		recordEnd := uint64(off) + uint64(backlogRecordHeaderSize) + uint64(length)
		if length <= 0 || recordEnd > uint64(len(data)) {
			b.warnBacklog(&warnings, "backlog: skip undecodable record at offset %d (declared length %d)",
				off, length)
			break
		}
		payload := data[off+backlogRecordHeaderSize : int(recordEnd)]
		if crc32.ChecksumIEEE(payload) != wantCRC {
			b.warnBacklog(&warnings, "backlog: skip record with crc mismatch at offset %d", off)
			off = int(recordEnd)
			continue
		}
		var rec backlogRecord
		if jerr := json.Unmarshal(payload, &rec); jerr != nil {
			b.warnBacklog(&warnings, "backlog: skip malformed record at offset %d", off)
			off = int(recordEnd)
			continue
		}
		off = int(recordEnd)
		if _, ok := b.index[rec.ID]; ok {
			continue
		}
		if _, ok := b.acked[rec.ID]; ok {
			// 之前已经确认过该消息：不再重放。
			continue
		}
		b.index[rec.ID] = b.items.PushBack(&backlogItem{
			ID:    rec.ID,
			Label: rec.Label,
			Body:  cloneBacklogBytes(rec.Body),
		})
		loaded++
	}
	return loaded
}

// warnBacklog 在预算内告警；告警只包含偏移/长度等结构信息，绝不包含业务 Body。
func (b *backlog) warnBacklog(budget *int, format string, args ...interface{}) {
	if b.logger == nil || *budget <= 0 {
		return
	}
	*budget--
	b.logger.Warnf(format, args...)
}

// encodeBacklogRecord 把一条内存记录编码为磁盘格式：
// uint32 length | uint32 crc32(JSON) | JSON，小端。
func encodeBacklogRecord(item *backlogItem) ([]byte, error) {
	payload, err := json.Marshal(backlogRecord{ID: item.ID, Label: item.Label, Body: item.Body})
	if err != nil {
		return nil, err
	}
	buf := make([]byte, backlogRecordHeaderSize+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[4:8], crc32.ChecksumIEEE(payload))
	copy(buf[backlogRecordHeaderSize:], payload)
	return buf, nil
}

// backlogFileSize 返回积压文件当前大小；文件不存在时返回 0。
func backlogFileSize(path string) (int64, error) {
	if path == "" {
		return 0, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, fmt.Errorf("%w: stat backlog file: %v", ErrPersistence, err)
	}
	return info.Size(), nil
}

// cloneBacklogBytes 深拷贝字节切片（nil/空切片统一为 nil，减少无意义分配）。
func cloneBacklogBytes(in []byte) []byte {
	if len(in) == 0 {
		return nil
	}
	out := make([]byte, len(in))
	copy(out, in)
	return out
}
