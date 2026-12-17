package udp

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// ID 生成器：标准雪花结构（毫秒时间戳 + 节点号 + 序列号）。
//
// 修复 PLAN.md C7：
//   - 不再每次调用新建 worker，实例内复用；
//   - 修正 workerId 校验（0..1023），不再出现「1000 绕过上限」；
//   - 时间戳按毫秒左移 22 位，不会像旧的「纳秒左移」那样溢出 int64；
//   - 同毫秒内用 12 位序列号，溢出后顺延到下一毫秒，保证单调且唯一。
type idGenerator struct {
	mu     sync.Mutex
	lastMs int64
	seq    int64
	node   int64
}

const (
	idEpochMs  = int64(1700000000000) // 2023-11-15 附近，避免 41 位时间戳过早耗尽
	idNodeBits = 10
	idSeqBits  = 12
	idSeqMask  = int64(1<<idSeqBits) - 1
	idMaxNode  = int64(1<<idNodeBits) - 1
)

var autoNodeSeq uint32

// newIDGenerator 创建 ID 生成器；node < 0 时自动分配进程内唯一节点号（0..1023）。
func newIDGenerator(node int64) (*idGenerator, error) {
	if node < 0 {
		node = int64(atomic.AddUint32(&autoNodeSeq, 1)-1) & idMaxNode
	}
	if node < 0 || node > idMaxNode {
		return nil, fmt.Errorf("%w: id node 必须在 [0,%d]", ErrInvalidArgument, idMaxNode)
	}
	return &idGenerator{node: node, lastMs: 0, seq: 0}, nil
}

// nextID 返回严格递增且同实例内唯一的正整数 ID。
func (g *idGenerator) nextID() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := time.Now().UnixMilli()
	if now < g.lastMs {
		// 时钟回拨：不产生重复 ID，继续在 lastMs 上递增序列。
		now = g.lastMs
	}
	if now == g.lastMs {
		g.seq = (g.seq + 1) & idSeqMask
		if g.seq == 0 {
			// 同毫秒序列耗尽：顺延到下一毫秒（不 sleep，保持调用方延迟可控）。
			now = g.lastMs + 1
		}
	} else {
		g.seq = 0
	}
	g.lastMs = now

	return ((now - idEpochMs) << (idNodeBits + idSeqBits)) |
		(g.node << idSeqBits) |
		g.seq
}
