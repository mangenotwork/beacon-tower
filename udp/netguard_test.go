package udp

import (
	"errors"
	"fmt"
	"math"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// netguardTestNow 是所有限速测试共用的确定性时间基准，测试不依赖真实时钟/sleep。
var netguardTestNow = time.Unix(1700000000, 0)

func mustNewACL(t *testing.T, allow, deny []string) *aclRules {
	t.Helper()
	rules, err := newACLRules(allow, deny)
	if err != nil {
		t.Fatalf("newACLRules(allow=%v, deny=%v) unexpected error: %v", allow, deny, err)
	}
	if rules == nil {
		t.Fatalf("newACLRules(allow=%v, deny=%v) returned nil rules", allow, deny)
	}
	return rules
}

func mustNewLimiter(t *testing.T, cfg rateLimiterConfig) *rateLimiter {
	t.Helper()
	limiter, err := newRateLimiter(cfg)
	if err != nil {
		t.Fatalf("newRateLimiter(%+v) unexpected error: %v", cfg, err)
	}
	if limiter == nil {
		t.Fatalf("newRateLimiter(%+v) returned nil limiter", cfg)
	}
	return limiter
}

func checkACL(t *testing.T, rules *aclRules, ipText string, want bool) {
	t.Helper()
	ip := net.ParseIP(ipText)
	if ip == nil {
		t.Fatalf("test bug: %q is not a valid IP", ipText)
	}
	if got := rules.allowIP(ip); got != want {
		t.Errorf("allowIP(%q) = %v, want %v", ipText, got, want)
	}
}

// -----------------------------------------------------------------------------
// ACL 测试
// -----------------------------------------------------------------------------

func TestACLExactIPMatch(t *testing.T) {
	rules := mustNewACL(t, []string{"10.0.0.1", "192.168.1.1", "2001:db8::1"}, nil)

	cases := []struct {
		ip   string
		want bool
	}{
		{"10.0.0.1", true},
		{"10.0.0.2", false},
		{"192.168.1.1", true},
		{"192.168.1.2", false},
		{"2001:db8::1", true},
		{"2001:db8::2", false},
		// v4-mapped 形式必须与精确 IPv4 条目等价。
		{"::ffff:10.0.0.1", true},
	}
	for _, tc := range cases {
		checkACL(t, rules, tc.ip, tc.want)
	}
}

func TestACLCIDRMatch(t *testing.T) {
	rules := mustNewACL(t, []string{"192.168.0.0/16", "10.0.0.0/8", "2001:db8::/32"}, nil)

	cases := []struct {
		ip   string
		want bool
	}{
		{"192.168.0.1", true},
		{"192.168.255.254", true},
		{"192.169.0.1", false},
		{"10.1.2.3", true},
		{"11.0.0.1", false},
		{"2001:db8::1", true},
		{"2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", true},
		{"2001:db9::1", false},
		{"192.168.1.1", true},
		{"2001:db8::1", true},
	}
	for _, tc := range cases {
		checkACL(t, rules, tc.ip, tc.want)
	}

	// v4 网段不得误匹配 IPv6，v6 网段不得误匹配 IPv4。
	v4Only := mustNewACL(t, []string{"172.16.0.0/12"}, nil)
	checkACL(t, v4Only, "172.16.1.1", true)
	checkACL(t, v4Only, "172.32.0.1", false)
	checkACL(t, v4Only, "2001:db8::1", false)

	v6Only := mustNewACL(t, []string{"2001:db8::/32"}, nil)
	checkACL(t, v6Only, "2001:db8::1", true)
	checkACL(t, v6Only, "10.0.0.1", false)

	// v4-mapped CIDR（128 位掩码，120 位前缀）归一化后等价于 IPv4 /24。
	mapped := mustNewACL(t, []string{"::ffff:10.0.0.0/120"}, nil)
	checkACL(t, mapped, "10.0.0.9", true)
	checkACL(t, mapped, "10.0.1.9", false)
	checkACL(t, mapped, "::ffff:10.0.0.9", true)
}

func TestACLDenyPrecedence(t *testing.T) {
	rules := mustNewACL(t, []string{"10.0.0.0/8"}, []string{"10.1.2.3", "10.2.0.0/16", "2001:db8::/32"})

	cases := []struct {
		ip   string
		want bool
	}{
		{"10.1.2.3", false},    // 精确 deny 命中，即使 allow 命中
		{"10.2.3.4", false},    // CIDR deny 命中
		{"10.3.4.5", true},     // allow 命中且 deny 未命中
		{"2001:db8::5", false}, // deny 命中；allow 未命中
		{"192.0.2.1", false},   // allow 未命中
	}
	for _, tc := range cases {
		checkACL(t, rules, tc.ip, tc.want)
	}

	// allow 为空但 deny 非空：deny 依然生效。
	denyOnly := mustNewACL(t, nil, []string{"203.0.113.0/24", "2001:db8::/32"})
	checkACL(t, denyOnly, "203.0.113.7", false)
	checkACL(t, denyOnly, "203.0.114.7", true)
	checkACL(t, denyOnly, "2001:db8::9", false)
	checkACL(t, denyOnly, "2001:db9::9", true)
}

func TestACLAllowEmptyIsUnrestricted(t *testing.T) {
	rules := mustNewACL(t, nil, nil)
	for _, ip := range []string{"10.0.0.1", "192.168.1.1", "2001:db8::1", "::1"} {
		checkACL(t, rules, ip, true)
	}
}

func TestACLInvalidEntries(t *testing.T) {
	entries := []string{
		"",
		"not-an-ip",
		"10.0.0.256",
		"10.0.0.0/33",
		"10.0.0.0/-1",
		"2001:db8::/129",
		"1.2.3.4/",
		" 10.0.0.1",
		"10.0.0.1 ",
		"10.0.0.0/8/8",
	}

	for _, entry := range entries {
		_, err := newACLRules([]string{entry}, nil)
		if err == nil {
			t.Fatalf("newACLRules(allow=%q) = nil error, want ErrInvalidArgument", entry)
		}
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("newACLRules(allow=%q) error %v is not ErrInvalidArgument", entry, err)
		}
		if entry != "" && !strings.Contains(err.Error(), entry) {
			t.Errorf("error %v does not contain bad entry %q", err, entry)
		}

		_, err = newACLRules(nil, []string{entry})
		if err == nil {
			t.Fatalf("newACLRules(deny=%q) = nil error, want ErrInvalidArgument", entry)
		}
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("newACLRules(deny=%q) error %v is not ErrInvalidArgument", entry, err)
		}
	}

	// 合法 + 非法混合时也必须整体拒绝。
	if _, err := newACLRules([]string{"10.0.0.0/8", "bogus"}, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("mixed valid/invalid allow: err = %v, want ErrInvalidArgument", err)
	}
	if _, err := newACLRules([]string{"10.0.0.0/8"}, []string{"192.168.0.0/16", "bogus"}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("mixed valid/invalid deny: err = %v, want ErrInvalidArgument", err)
	}
}

func TestACLNilOrEmptyIPRejected(t *testing.T) {
	rules := mustNewACL(t, nil, nil) // 完全放行状态也必须拒绝 nil IP
	if rules.allowIP(nil) {
		t.Fatal("allowIP(nil) = true, want false")
	}
	if rules.allowIP(net.IP{}) {
		t.Fatal("allowIP(empty IP) = true, want false")
	}
	if rules.allowIP(net.IP{10, 0, 0}) {
		t.Fatal("allowIP(3-byte IP) = true, want false")
	}

	allowList := mustNewACL(t, []string{"10.0.0.0/8"}, nil)
	if allowList.allowIP(nil) {
		t.Fatal("allowIP(nil) with allow list = true, want false")
	}
}

func TestACLConcurrentAllowIP(t *testing.T) {
	rules := mustNewACL(t, []string{"10.0.0.0/8", "2001:db8::/32"}, []string{"10.9.9.9"})
	ips := []net.IP{
		net.ParseIP("10.1.2.3"),
		net.ParseIP("10.9.9.9"),
		net.ParseIP("192.0.2.1"),
		net.ParseIP("2001:db8::5"),
		net.ParseIP("2001:db9::5"),
	}
	wants := []bool{true, false, false, true, false}

	const goroutines = 8
	const iterations = 500
	var wg sync.WaitGroup
	errc := make(chan string, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				idx := (seed*7 + i) % len(ips)
				if got := rules.allowIP(ips[idx]); got != wants[idx] {
					errc <- fmt.Sprintf("allowIP(%v) = %v, want %v", ips[idx], got, wants[idx])
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errc)
	for msg := range errc {
		t.Error(msg)
	}
}

// -----------------------------------------------------------------------------
// 限速器测试
// -----------------------------------------------------------------------------

func TestRateLimiterBurstWindow(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 10,
		Burst:     5,
		IdleTTL:   time.Minute,
	})
	now := netguardTestNow

	for i := 0; i < 5; i++ {
		if !limiter.allow("10.0.0.1", now) {
			t.Fatalf("allow #%d within Burst = false, want true", i+1)
		}
	}
	for i := 0; i < 10; i++ {
		if limiter.allow("10.0.0.1", now) {
			t.Fatalf("allow #%d beyond Burst = true, want false", 6+i)
		}
	}
	if got := limiter.size(); got != 1 {
		t.Errorf("size() = %d, want 1", got)
	}
}

func TestRateLimiterRefill(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 2,
		Burst:     3,
		IdleTTL:   time.Minute,
	})
	base := netguardTestNow

	for i := 0; i < 3; i++ {
		if !limiter.allow("k", base) {
			t.Fatalf("base allow #%d = false, want true", i+1)
		}
	}
	if limiter.allow("k", base) {
		t.Fatal("base 4th allow = true, want false")
	}

	// +500ms、每秒 2 个 => 恰好补 1 个令牌。
	mid := base.Add(500 * time.Millisecond)
	if !limiter.allow("k", mid) {
		t.Fatal("allow after 1 refilled token = false, want true")
	}
	if limiter.allow("k", mid) {
		t.Fatal("allow without new token = true, want false")
	}

	// 再过 1s：补 2 个（未超过 Burst）。
	later := base.Add(1500 * time.Millisecond)
	if !limiter.allow("k", later) {
		t.Fatal("allow #1 after 2 refilled tokens = false, want true")
	}
	if !limiter.allow("k", later) {
		t.Fatal("allow #2 after 2 refilled tokens = false, want true")
	}
	if limiter.allow("k", later) {
		t.Fatal("allow #3 with empty bucket = true, want false")
	}

	// 很久以后：补充被 Burst 封顶。
	veryLate := base.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if !limiter.allow("k", veryLate) {
			t.Fatalf("allow #%d after capped refill = false, want true", i+1)
		}
	}
	if limiter.allow("k", veryLate) {
		t.Fatal("allow #4 after capped refill = true, want false")
	}
}

func TestRateLimiterFractionalRefill(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 4,
		Burst:     2,
		IdleTTL:   time.Minute,
	})
	base := netguardTestNow
	if !limiter.allow("k", base) || !limiter.allow("k", base) {
		t.Fatal("first two allows = false, want true")
	}
	if limiter.allow("k", base) {
		t.Fatal("third allow at base = true, want false")
	}
	// 250ms * 4/s = 1 个令牌。
	mid := base.Add(250 * time.Millisecond)
	if !limiter.allow("k", mid) {
		t.Fatal("allow after 250ms = false, want true")
	}
	if limiter.allow("k", mid) {
		t.Fatal("allow after 250ms (no extra token) = true, want false")
	}
	// 又一个 250ms => 再补 1 个。
	later := base.Add(500 * time.Millisecond)
	if !limiter.allow("k", later) {
		t.Fatal("allow after 500ms = false, want true")
	}
}

func TestRateLimiterKeyIsolation(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     2,
		IdleTTL:   time.Minute,
	})
	now := netguardTestNow

	for i := 0; i < 2; i++ {
		if !limiter.allow("a", now) {
			t.Fatalf("key a allow #%d = false, want true", i+1)
		}
	}
	if limiter.allow("a", now) {
		t.Fatal("key a third allow = true, want false")
	}
	// 新 key 首次出现时桶满，不受 key a 耗尽影响。
	if !limiter.allow("b", now) {
		t.Fatal("key b first allow = false, want true")
	}
	if !limiter.allow("b", now) {
		t.Fatal("key b second allow = false, want true")
	}
	if limiter.allow("b", now) {
		t.Fatal("key b third allow = true, want false")
	}
	if got := limiter.size(); got != 2 {
		t.Errorf("size() = %d, want 2", got)
	}
}

func TestRateLimiterTimeBackwardIsSafe(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     2,
		IdleTTL:   time.Minute,
	})
	base := netguardTestNow

	if !limiter.allow("k", base) || !limiter.allow("k", base) {
		t.Fatal("first two allows = false, want true")
	}
	if limiter.allow("k", base) {
		t.Fatal("third allow at base = true, want false")
	}

	// now 回退：不补充、不报错（不 panic），last 也不回拨。
	earlier := base.Add(-time.Hour)
	if limiter.allow("k", earlier) {
		t.Fatal("allow with backward now = true, want false")
	}
	if limiter.allow("k", earlier) {
		t.Fatal("second allow with backward now = true, want false")
	}
	if got := limiter.size(); got != 1 {
		t.Errorf("size() after backward now = %d, want 1", got)
	}

	// 回到当前时间仍无令牌（说明回退没有把 last 回拨）。
	if limiter.allow("k", base) {
		t.Fatal("allow at base after backward now = true, want false")
	}
	// base+1s 才补到 1 个。
	after := base.Add(time.Second)
	if !limiter.allow("k", after) {
		t.Fatal("allow at base+1s = false, want true")
	}
	if limiter.allow("k", after) {
		t.Fatal("allow twice at base+1s = true, want false")
	}
}

func TestRateLimiterPrune(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 4,
		Burst:     2,
		IdleTTL:   time.Second,
	})
	base := netguardTestNow

	if !limiter.allow("idle", base) {
		t.Fatal("allow idle = false, want true")
	}
	if !limiter.allow("active", base) {
		t.Fatal("allow active = false, want true")
	}
	mid := base.Add(300 * time.Millisecond)
	if !limiter.allow("active", mid) {
		t.Fatal("refresh active = false, want true")
	}

	// idle 已 1.2s 未访问 => 回收；active 仅 0.9s => 保留。
	pruneAt := base.Add(1200 * time.Millisecond)
	if got := limiter.prune(pruneAt); got != 1 {
		t.Errorf("prune(pruneAt) = %d, want 1", got)
	}
	if got := limiter.size(); got != 1 {
		t.Errorf("size() after prune = %d, want 1", got)
	}

	// 刚刚访问的 key 不被回收。
	if !limiter.allow("fresh", pruneAt) {
		t.Fatal("allow fresh = false, want true")
	}
	if got := limiter.prune(pruneAt); got != 0 {
		t.Errorf("prune immediately after access = %d, want 0", got)
	}
	if got := limiter.size(); got != 2 {
		t.Errorf("size() after fresh access = %d, want 2", got)
	}

	// 全部过期后一次回收两个。
	if got := limiter.prune(base.Add(10 * time.Second)); got != 2 {
		t.Errorf("prune after everything idle = %d, want 2", got)
	}
	if got := limiter.size(); got != 0 {
		t.Errorf("size() after full prune = %d, want 0", got)
	}
}

func TestRateLimiterPruneCount(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Minute,
	})
	base := netguardTestNow

	const keys = 100
	for i := 0; i < keys; i++ {
		if !limiter.allow(fmt.Sprintf("key-%d", i), base) {
			t.Fatalf("allow key-%d = false, want true", i)
		}
	}
	if got := limiter.size(); got != keys {
		t.Fatalf("size() = %d, want %d", got, keys)
	}
	// 同一时刻刚访问过：prune 不应回收任何 key。
	if got := limiter.prune(base); got != 0 {
		t.Errorf("prune(base) = %d, want 0", got)
	}
	// 超过 IdleTTL：一次性回收全部。
	if got := limiter.prune(base.Add(2 * time.Minute)); got != keys {
		t.Errorf("prune(base+2m) = %d, want %d", got, keys)
	}
	if got := limiter.size(); got != 0 {
		t.Errorf("size() after prune = %d, want 0", got)
	}
}

func TestRateLimiterPruneEmpty(t *testing.T) {
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Minute,
	})
	if got := limiter.size(); got != 0 {
		t.Errorf("size() on fresh limiter = %d, want 0", got)
	}
	if got := limiter.prune(netguardTestNow); got != 0 {
		t.Errorf("prune() on fresh limiter = %d, want 0", got)
	}
}

func TestRateLimiterConcurrentAllow(t *testing.T) {
	const burst = 100
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     burst,
		IdleTTL:   time.Hour,
	})
	now := netguardTestNow

	const goroutines = 8
	const attempts = 200
	var successes int64
	var wg sync.WaitGroup

	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < attempts; i++ {
				if limiter.allow("10.0.0.1", now) {
					atomic.AddInt64(&successes, 1)
				}
			}
		}()
	}
	// 与 allow 并发的 prune/size 调用也必须安全。
	for g := 0; g < 2; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				limiter.prune(now)
				_ = limiter.size()
			}
		}()
	}
	wg.Wait()

	// now 固定 => 没有补充，成功数恰好等于 Burst。
	if got := atomic.LoadInt64(&successes); got != burst {
		t.Errorf("concurrent successes = %d, want exactly %d (fixed now, no refill)", got, burst)
	}
	if total := int64(goroutines * attempts); total != 1600 {
		t.Fatalf("test bug: total attempts = %d, want 1600", total)
	}
	if got := limiter.size(); got != 1 {
		t.Errorf("size() = %d, want 1", got)
	}
}

func TestRateLimiterConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  rateLimiterConfig
	}{
		{"zero PerSecond", rateLimiterConfig{PerSecond: 0, Burst: 1, IdleTTL: time.Second}},
		{"negative PerSecond", rateLimiterConfig{PerSecond: -1, Burst: 1, IdleTTL: time.Second}},
		{"NaN PerSecond", rateLimiterConfig{PerSecond: math.NaN(), Burst: 1, IdleTTL: time.Second}},
		{"Inf PerSecond", rateLimiterConfig{PerSecond: math.Inf(1), Burst: 1, IdleTTL: time.Second}},
		{"zero Burst", rateLimiterConfig{PerSecond: 1, Burst: 0, IdleTTL: time.Second}},
		{"negative Burst", rateLimiterConfig{PerSecond: 1, Burst: -3, IdleTTL: time.Second}},
		{"zero IdleTTL", rateLimiterConfig{PerSecond: 1, Burst: 1, IdleTTL: 0}},
		{"negative IdleTTL", rateLimiterConfig{PerSecond: 1, Burst: 1, IdleTTL: -time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limiter, err := newRateLimiter(tc.cfg)
			if err == nil {
				t.Fatalf("newRateLimiter(%+v) = nil error, want ErrInvalidArgument", tc.cfg)
			}
			if !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("newRateLimiter(%+v) error %v is not ErrInvalidArgument", tc.cfg, err)
			}
			if limiter != nil {
				t.Errorf("newRateLimiter(%+v) returned non-nil limiter with error", tc.cfg)
			}
		})
	}

	valid := rateLimiterConfig{PerSecond: 0.5, Burst: 1, IdleTTL: time.Nanosecond}
	if _, err := newRateLimiter(valid); err != nil {
		t.Errorf("newRateLimiter(%+v) unexpected error: %v", valid, err)
	}
}

func TestRateLimiterLazyCleanupAgedKeys(t *testing.T) {
	const keys = 1000
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Minute,
	})

	base := netguardTestNow
	for i := 0; i < keys; i++ {
		if !limiter.allow(fmt.Sprintf("old-%d", i), base) {
			t.Fatalf("old key %d allow = false, want true", i)
		}
	}
	if got := limiter.size(); got != keys {
		t.Fatalf("size() after old wave = %d, want %d", got, keys)
	}

	// 推进到所有旧 key 都超过 IdleTTL，再灌入同样多的新 key。
	// 全程不调用 prune：惰性清理必须在 allow 过程中回收旧 key。
	later := base.Add(2 * time.Minute)
	for i := 0; i < keys; i++ {
		if !limiter.allow(fmt.Sprintf("new-%d", i), later) {
			t.Fatalf("new key %d allow = false, want true", i)
		}
	}
	if got := limiter.size(); got != keys {
		t.Fatalf("size() after new wave = %d, want %d (old keys must be lazily removed)", got, keys)
	}
	// 再等一个 IdleTTL，显式 prune 应回收全部新 key。
	if got := limiter.prune(later.Add(2 * time.Minute)); got != keys {
		t.Errorf("prune after new wave = %d, want %d", got, keys)
	}
	if got := limiter.size(); got != 0 {
		t.Errorf("size() after prune = %d, want 0", got)
	}
}

func TestRateLimiterMaxKeysBounded(t *testing.T) {
	const flood = 6000
	limiter := mustNewLimiter(t, rateLimiterConfig{
		PerSecond: 1,
		Burst:     1,
		IdleTTL:   time.Hour,
	})
	now := netguardTestNow

	// 大量「一次性 key」，且所有 key 在同一时刻被访问（prune 无法回收它们）。
	// 实现必须靠惰性清理 + 硬上限保证 size 有界。
	for i := 0; i < flood; i++ {
		if !limiter.allow(fmt.Sprintf("flood-%d", i), now) {
			t.Fatalf("flood key %d allow = false, want true", i)
		}
	}
	if got := limiter.size(); got > rateLimiterMaxKeys {
		t.Errorf("size() after %d one-off keys = %d, want <= %d", flood, got, rateLimiterMaxKeys)
	}
	if got := limiter.size(); got >= flood {
		t.Errorf("size() after %d one-off keys = %d, want strictly bounded", flood, got)
	}
	if got := limiter.size(); got <= 0 {
		t.Errorf("size() after %d one-off keys = %d, want > 0", flood, got)
	}

	// 上限之后新 key 仍可正常限速（首次出现桶满）。
	if !limiter.allow("post-flood", now) {
		t.Fatal("allow after flood = false, want true")
	}
	if got := limiter.size(); got > rateLimiterMaxKeys {
		t.Errorf("size() after post-flood allow = %d, want <= %d", got, rateLimiterMaxKeys)
	}
}
