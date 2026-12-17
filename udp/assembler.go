package udp

import (
	"container/list"
	"fmt"
	"sync"
	"time"
)

// assemblyConfig 控制分片重组器的资源上限与超时策略。
//
// 契约要求 Timeout 之外的字段 >= 1；newAssembler 会对非正配置做防御性收敛，
// 避免调用方传入零值配置时出现无法容纳任何状态之类的异常行为。
type assemblyConfig struct {
	Timeout      time.Duration // 未完成组装超过该时长视为失败并在 prune/add 时回收
	MaxStates    int           // 同时进行的组装上限（>=1）
	MaxBytes     int64         // 所有进行中组装的总负载字节上限（>=1）
	MaxFragments int           // 单条消息最大分片数（>=1）
}

// 配置非正时使用的保守默认值（仅在调用方违反 >=1 契约时生效）。
const (
	defaultAssemblyMaxStates    = 16
	defaultAssemblyMaxBytes     = 1 << 20
	defaultAssemblyMaxFragments = 64
	maxAssemblyFragmentTotal    = 65535 // fragTotal 为 uint16，65535 是硬上限
)

// assembler 按 msgID 把分片重组成完整负载。
//
// 每个实例自包含（无包级全局可变状态）；所有方法并发安全。
// 超时判定只使用调用方传入的 now，内部不读时钟，保证测试确定性。
type assembler struct {
	mu         sync.Mutex
	cfg        assemblyConfig
	pending    map[uint64]*assemblyState // msgID -> 未完成组装
	order      *list.List                // 按创建序号排列，用于稳定淘汰
	seq        uint64                    // 单调递增的创建序号（同一时刻创建时的 FIFO 依据）
	totalBytes int64                     // 所有 pending 状态的负载字节总和
}

// assemblyState 是一条未完成组装的内部状态。
type assemblyState struct {
	msgID    uint64
	total    uint16
	created  time.Time
	seq      uint64
	frags    map[uint16][]byte // 按分片下标存放（存深拷贝）
	received uint16
	size     int64
	removed  bool          // 防止状态被重复回收（防御性）
	el       *list.Element // order 中的节点
}

// newAssembler 创建分片重组器。
func newAssembler(cfg assemblyConfig) *assembler {
	if cfg.MaxStates <= 0 {
		cfg.MaxStates = defaultAssemblyMaxStates
	}
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = defaultAssemblyMaxBytes
	}
	if cfg.MaxFragments <= 0 {
		cfg.MaxFragments = defaultAssemblyMaxFragments
	}
	if cfg.MaxFragments > maxAssemblyFragmentTotal {
		cfg.MaxFragments = maxAssemblyFragmentTotal
	}
	return &assembler{
		cfg:     cfg,
		pending: make(map[uint64]*assemblyState),
		order:   list.New(),
	}
}

// add 追加一个分片。complete=true 时 data 为按 index 顺序拼接的完整负载（深拷贝返回）。
//
// 重复分片（同 msgID+index，含内容不同）按「忽略重复」处理：complete=false, data=nil, err=nil。
// 参数非法/分片数超限/状态内存超限且无法通过淘汰满足 → 包装 ErrMalformedPacket 返回错误。
func (a *assembler) add(msgID uint64, fragIndex, fragTotal uint16, chunk []byte, now time.Time) (complete bool, data []byte, err error) {
	if a == nil {
		return false, nil, fmt.Errorf("assembler: %w: nil receiver", ErrMalformedPacket)
	}
	chunkSize := int64(len(chunk))

	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()

	if fragTotal == 0 {
		return false, nil, fmt.Errorf("assembler: %w: msg %d fragment total is 0", ErrMalformedPacket, msgID)
	}
	if int(fragTotal) > a.cfg.MaxFragments {
		return false, nil, fmt.Errorf("assembler: %w: msg %d fragment total %d exceeds limit %d", ErrMalformedPacket, msgID, fragTotal, a.cfg.MaxFragments)
	}
	if fragIndex >= fragTotal {
		return false, nil, fmt.Errorf("assembler: %w: msg %d fragment index %d out of range for total %d", ErrMalformedPacket, msgID, fragIndex, fragTotal)
	}
	if chunkSize > a.cfg.MaxBytes {
		return false, nil, fmt.Errorf("assembler: %w: msg %d fragment size %d exceeds limit %d", ErrMalformedPacket, msgID, chunkSize, a.cfg.MaxBytes)
	}

	// 任何 add 都先回收超时组装，保证后续分片从新状态重新开始。
	a.pruneLocked(now)

	if fragTotal == 1 {
		// 单分片消息无需缓存状态，深拷贝后立即完成。
		return true, cloneBytes(chunk), nil
	}

	if st := a.pending[msgID]; st != nil {
		if st.total != fragTotal {
			// 同一 msgID 的总片数必须一致；不一致则丢弃该状态（当前分片也不缓存）。
			a.removeStateLocked(st)
			return false, nil, fmt.Errorf("assembler: %w: msg %d fragment total changed from %d to %d", ErrMalformedPacket, msgID, st.total, fragTotal)
		}
		if _, dup := st.frags[fragIndex]; dup {
			// 重复分片（即使内容不同）忽略：不改变任何状态。
			return false, nil, nil
		}
		if chunkSize > 0 {
			// 已有状态继续增长时也要维持总字节上限：淘汰其它最旧状态。
			for a.totalBytes+chunkSize > a.cfg.MaxBytes {
				if !a.evictOldestLocked(st) {
					return false, nil, fmt.Errorf("assembler: %w: msg %d fragment exceeds byte limit %d", ErrMalformedPacket, msgID, a.cfg.MaxBytes)
				}
			}
		}
		a.storeFragmentLocked(st, fragIndex, chunk, chunkSize)
		if st.received == st.total {
			data = st.payload()
			a.removeStateLocked(st)
			return true, data, nil
		}
		return false, nil, nil
	}

	// 新组装状态：先按 MaxStates / MaxBytes 淘汰最旧的未完成组装，直到能容纳。
	for len(a.pending) >= a.cfg.MaxStates {
		if !a.evictOldestLocked(nil) {
			return false, nil, fmt.Errorf("assembler: %w: in-flight assemblies exceed limit %d", ErrMalformedPacket, a.cfg.MaxStates)
		}
	}
	for a.totalBytes+chunkSize > a.cfg.MaxBytes {
		if !a.evictOldestLocked(nil) {
			return false, nil, fmt.Errorf("assembler: %w: assembly bytes exceed limit %d", ErrMalformedPacket, a.cfg.MaxBytes)
		}
	}
	a.seq++
	st := &assemblyState{
		msgID:   msgID,
		total:   fragTotal,
		created: now,
		seq:     a.seq,
		frags:   make(map[uint16][]byte),
	}
	a.storeFragmentLocked(st, fragIndex, chunk, chunkSize)
	a.pending[msgID] = st
	st.el = a.order.PushBack(st)
	return false, nil, nil
}

// prune 回收超时未完成组装，返回回收数量。
func (a *assembler) prune(now time.Time) int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.initLocked()
	return a.pruneLocked(now)
}

// states 返回当前进行中组装数。
func (a *assembler) states() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.pending)
}

// bytes 返回当前进行中组装的总负载字节。
func (a *assembler) bytes() int64 {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.totalBytes
}

// reset 清空所有进行中组装（重连时由调用方使用）。
func (a *assembler) reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pending = make(map[uint64]*assemblyState)
	a.order = list.New()
	a.seq = 0
	a.totalBytes = 0
}

// initLocked 保证零值构造的 assembler 也可安全使用（防御性）。
func (a *assembler) initLocked() {
	if a.pending == nil {
		a.pending = make(map[uint64]*assemblyState)
	}
	if a.order == nil {
		a.order = list.New()
	}
}

// pruneLocked 回收超时状态；调用方必须持有 a.mu。
func (a *assembler) pruneLocked(now time.Time) int {
	reclaimed := 0
	var next *list.Element
	for e := a.order.Front(); e != nil; e = next {
		next = e.Next()
		st := e.Value.(*assemblyState)
		// 严格「超过」Timeout 才回收，边界时刻仍保留。
		if now.Sub(st.created) > a.cfg.Timeout {
			a.removeStateLocked(st)
			reclaimed++
		}
	}
	return reclaimed
}

// storeFragmentLocked 深拷贝并记录一个分片；调用方必须持有 a.mu。
func (a *assembler) storeFragmentLocked(st *assemblyState, index uint16, chunk []byte, size int64) {
	st.frags[index] = cloneBytes(chunk)
	st.received++
	st.size += size
	a.totalBytes += size
}

// removeStateLocked 删除一条状态并同步计数；调用方必须持有 a.mu。
func (a *assembler) removeStateLocked(st *assemblyState) {
	if st == nil || st.removed {
		return
	}
	st.removed = true
	delete(a.pending, st.msgID)
	if st.el != nil {
		a.order.Remove(st.el)
		st.el = nil
	}
	a.totalBytes -= st.size
	if a.totalBytes < 0 { // 防御性，正常路径不会发生
		a.totalBytes = 0
	}
}

// evictOldestLocked 淘汰最旧的未完成组装。
//
// 顺序：created 升序；created 相同则按创建序号 seq 升序（FIFO），保证稳定。
// except 可用于「正在追加分片的自身状态」不被淘汰。
func (a *assembler) evictOldestLocked(except *assemblyState) bool {
	var victim *assemblyState
	for e := a.order.Front(); e != nil; e = e.Next() {
		st := e.Value.(*assemblyState)
		if st == except {
			continue
		}
		if victim == nil || st.created.Before(victim.created) ||
			(st.created.Equal(victim.created) && st.seq < victim.seq) {
			victim = st
		}
	}
	if victim == nil {
		return false
	}
	a.removeStateLocked(victim)
	return true
}

// payload 按 index 顺序拼接已收到的分片，返回新分配的深拷贝。
func (st *assemblyState) payload() []byte {
	capacity := st.size
	if capacity < 0 {
		capacity = 0
	}
	data := make([]byte, 0, int(capacity))
	for i := uint16(0); i < st.total; i++ {
		// 全部到齐后才调用，理论上每个下标都存在。
		if chunk, ok := st.frags[i]; ok {
			data = append(data, chunk...)
		}
	}
	return data
}

// cloneBytes 返回 b 的深拷贝（长度 0 返回非 nil 空切片）。
func cloneBytes(b []byte) []byte {
	out := make([]byte, len(b))
	copy(out, b)
	return out
}
