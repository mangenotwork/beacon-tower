package udp

// 已知缺陷的「可执行记录」。
//
// 这些用例默认跳过，避免 v0.0.3 的缺陷把 CI 变红；设置环境变量
// BT_KNOWN_BUGS=1 可以复现，用于确认缺陷仍然存在 / 修复后转为正式断言：
//
//	cd udp && BT_KNOWN_BUGS=1 go test -run TestKnownBug -v .
//
// 注意：-race 下这些用例是单 goroutine 调用，不会触发库内并发竞态。

import (
	"math/rand"
	"net"
	"os"
	"testing"
)

// requireKnownBugsOrSkip 默认跳过「已知缺陷复现」用例，BT_KNOWN_BUGS=1 时执行。
func requireKnownBugsOrSkip(t *testing.T, issue string) {
	t.Helper()
	if os.Getenv("BT_KNOWN_BUGS") != "1" {
		t.Skipf("已知缺陷 %s：默认跳过；设置 BT_KNOWN_BUGS=1 复现（修复后应转为正式断言）", issue)
	}
}

// TestKnownBug_PacketEncoderOversizeNotRejected 对应 PLAN.md REL-03：
// 超 MTU 的负载当前只打日志、不返回错误，包照样被发出去。
func TestKnownBug_PacketEncoderOversizeNotRejected(t *testing.T) {
	requireKnownBugsOrSkip(t, "REL-03 超 MTU 静默发送")

	payload := make([]byte, 4000)
	rnd := rand.New(rand.NewSource(42))
	if _, err := rnd.Read(payload); err != nil {
		t.Fatalf("生成随机负载失败: %v", err)
	}

	wire, err := PacketEncoder(CommandPut, "node1", "abcdefg", DefaultSecretKey, payload)
	if err != nil {
		t.Logf("修复后行为：超长负载已返回错误 %v（此用例应改为正式断言）", err)
		return
	}
	if len(wire) > 540 {
		t.Errorf("BUG: 4000B 随机负载编码成功且未返回错误，wire=%d > 540；"+
			"对端读缓冲只有 1500/1024，包会被截断或丢弃", len(wire))
	}
}

// TestKnownBug_ID64BurstCollisions 对应 PLAN.md REL-04：
// 每次调用新建 worker + 平台时钟粒度粗（Windows 约 15.6ms 一跳），
// 同一时钟 tick 内生成的 ID 全部相同。实测 10 万次并发调用只有 11 个唯一值。
func TestKnownBug_ID64BurstCollisions(t *testing.T) {
	requireKnownBugsOrSkip(t, "REL-04 ID 生成器不唯一")

	const n = 500
	seen := make(map[int64]int, n)
	for i := 0; i < n; i++ {
		id, err := ID64()
		if err != nil {
			t.Fatalf("ID64() 返回错误: %v", err)
		}
		seen[id]++
	}
	dups := 0
	for _, c := range seen {
		if c > 1 {
			dups += c - 1
		}
	}
	if dups > 0 {
		t.Errorf("BUG: 连续 %d 次 ID64() 出现 %d 个重复，唯一值仅 %d 个；"+
			"GetDataMap/NoticeDataMap/backlog 都以 ID 为主键，会导致串包与丢数据", n, dups, len(seen))
	}
}

// TestKnownBug_OnLineTableCollapsesSameNameSameIP 对应 PLAN.md REL-11：
// 在线表以 name@ip 为键，同机同名多节点只能留下一条。
func TestKnownBug_OnLineTableCollapsesSameNameSameIP(t *testing.T) {
	requireKnownBugsOrSkip(t, "REL-11 在线表 name@ip 键冲突")

	s, err := NewServers("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	defer func() { _ = s.Conn.Close() }()

	ip := "127.0.0.1"
	s.clientJoin("node1", ip, &net.UDPAddr{IP: net.ParseIP(ip), Port: 10001})
	s.clientJoin("node1", ip, &net.UDPAddr{IP: net.ParseIP(ip), Port: 10002})

	if got := len(s.OnLineTable()); got != 2 {
		t.Errorf("BUG: 同名同 IP 的两个节点在线表只有 %d 条（修复后应按 name@addr 建键得到 2 条）", got)
	}
}

// TestKnownBug_ClientDiscardRemovesAllNodes 对应 PLAN.md REL-11：
// 一个节点超时，ClientDiscard 会把同名节点的连接全部删掉。
func TestKnownBug_ClientDiscardRemovesAllNodes(t *testing.T) {
	requireKnownBugsOrSkip(t, "REL-11 超时剔除误删同名节点")

	s, err := NewServers("127.0.0.1", 0)
	if err != nil {
		t.Fatalf("NewServers: %v", err)
	}
	defer func() { _ = s.Conn.Close() }()

	ip := "127.0.0.1"
	s.clientJoin("node1", ip, &net.UDPAddr{IP: net.ParseIP(ip), Port: 10001})
	s.clientJoin("node1", ip, &net.UDPAddr{IP: net.ParseIP(ip), Port: 10002})

	s.ClientDiscard("node1", ip)

	conns, ok := s.GetClientConn("node1")
	if !ok {
		t.Errorf("BUG: 一次超时剔除后，同名节点 %q 的连接全部消失（修复后应至少保留另一个 addr）", "node1")
		return
	}
	if len(conns) == 0 {
		t.Errorf("BUG: 一次超时剔除后，同名节点 %q 的连接全部消失", "node1")
	}
}
