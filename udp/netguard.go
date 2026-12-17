package udp

// NetGuard：按 IP / 网段做黑白名单（aclRules），并按 key（通常是 IP）
// 做令牌桶限速（rateLimiter）。
//
// 设计约束（PLAN.md）：
//   - 只依赖标准库；
//   - aclRules 构造后只读，可被任意多 goroutine 并发调用；
//   - rateLimiter 的所有时间来自调用方传入的 now（方便确定性测试，不依赖 sleep）；
//   - 任意输入只返回北向错误，不泄漏密钥/凭据。

import (
	"fmt"
	"math"
	"net"
	"sort"
	"sync"
	"time"
)

// -----------------------------------------------------------------------------
// ACL：IP / CIDR 黑白名单
// -----------------------------------------------------------------------------

// aclRules 是一个构造后只读的 IP 过滤器：
//   - deny 优先于 allow，命中 deny 一律拒绝；
//   - allow 为空表示不施加白名单限制（deny 仍生效）；
//   - 支持精确 IPv4/IPv6 地址与 CIDR 网段。
//
// 只读意味着 allowIP 天然并发安全（不修改任何字段）。
type aclRules struct {
	allowExact []net.IP
	allowNets  []*net.IPNet
	denyExact  []net.IP
	denyNets   []*net.IPNet
}

// newACLRules 解析 allow/deny 条目。任一条目非法时返回 ErrInvalidArgument
// （错误信息包含条目文本，但不含任何凭据）。
func newACLRules(allow, deny []string) (*aclRules, error) {
	rules := &aclRules{}

	for _, entry := range allow {
		exact, network, err := parseACLEntry(entry)
		if err != nil {
			return nil, err
		}
		if exact != nil {
			rules.allowExact = append(rules.allowExact, exact)
		} else if network != nil {
			rules.allowNets = append(rules.allowNets, network)
		}
	}
	for _, entry := range deny {
		exact, network, err := parseACLEntry(entry)
		if err != nil {
			return nil, err
		}
		if exact != nil {
			rules.denyExact = append(rules.denyExact, exact)
		} else if network != nil {
			rules.denyNets = append(rules.denyNets, network)
		}
	}

	return rules, nil
}

// allowIP 判断一个 IP 是否允许通过。nil / 空 / 非 4 或 16 字节的 IP 一律拒绝。
func (a *aclRules) allowIP(ip net.IP) bool {
	if a == nil || len(ip) != net.IPv4len && len(ip) != net.IPv6len {
		return false
	}
	if aclMatches(ip, a.denyExact, a.denyNets) {
		return false
	}
	if len(a.allowExact) == 0 && len(a.allowNets) == 0 {
		return true
	}
	return aclMatches(ip, a.allowExact, a.allowNets)
}

// parseACLEntry 解析单个条目：先按精确 IP，再按 CIDR。
func parseACLEntry(entry string) (net.IP, *net.IPNet, error) {
	if ip := net.ParseIP(entry); ip != nil {
		if normalized := normalizeIP(ip); normalized != nil {
			return normalized, nil, nil
		}
		return nil, nil, fmt.Errorf("%w: acl entry %q is not a valid IP or CIDR", ErrInvalidArgument, entry)
	}
	if _, network, err := net.ParseCIDR(entry); err == nil {
		if normalized := normalizeIPNet(network); normalized != nil {
			return nil, normalized, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: acl entry %q is not a valid IP or CIDR", ErrInvalidArgument, entry)
}

// normalizeIP 统一表示：IPv4 一律用 4 字节，纯 IPv6 用 16 字节。
// 这样后续 net.IP.Equal 与 IPNet.Contains 都不会踩 32/128 位混用的坑。
func normalizeIP(ip net.IP) net.IP {
	if ip4 := ip.To4(); ip4 != nil {
		return ip4
	}
	return ip.To16()
}

// normalizeIPNet 把网段归一化到「IP 与其掩码位数一致」的表示：
// IPv4 用 32 位掩码，IPv6 用 128 位掩码，避免 v4-mapped CIDR 出现
// 4 字节 IP 配 16 字节掩码（或反之）导致 Contains 失效。
func normalizeIPNet(network *net.IPNet) *net.IPNet {
	if network == nil {
		return nil
	}
	ones, bits := network.Mask.Size()
	if ip4 := network.IP.To4(); ip4 != nil {
		if bits == 128 {
			// 例如 ::ffff:10.0.0.0/120 等价于 10.0.0.0/24。
			ones -= 96
		}
		if ones < 0 {
			ones = 0
		}
		if ones > 32 {
			ones = 32
		}
		mask := net.CIDRMask(ones, 32)
		return &net.IPNet{IP: ip4.Mask(mask), Mask: mask}
	}
	ip16 := network.IP.To16()
	if ip16 == nil {
		return nil
	}
	if bits != 128 {
		if ones < 0 {
			ones = 0
		}
		if ones > 128 {
			ones = 128
		}
		mask := net.CIDRMask(ones, 128)
		return &net.IPNet{IP: ip16.Mask(mask), Mask: mask}
	}
	return &net.IPNet{IP: ip16.Mask(network.Mask), Mask: network.Mask}
}

// aclMatches 判断 ip 是否命中某个精确 IP 集合或网段集合。
func aclMatches(ip net.IP, exact []net.IP, networks []*net.IPNet) bool {
	for _, candidate := range exact {
		if candidate.Equal(ip) {
			return true
		}
	}
	for _, network := range networks {
		if network != nil && network.Contains(ip) {
			return true
		}
	}
	return false
}

// -----------------------------------------------------------------------------
// 限速：每 key 令牌桶
// -----------------------------------------------------------------------------

const (
	// rateLimiterLazyPruneEvery 每 N 次 allow 触发一次惰性清理。
	rateLimiterLazyPruneEvery = 256
	// rateLimiterMaxKeys 并发 key 数上限。超过后先 prune，仍超过则淘汰最久未访问的
	// key，保证即使调用方从不主动 prune，内存也有界。
	rateLimiterMaxKeys = 4096
)

// rateLimiterConfig 是限速器参数。
type rateLimiterConfig struct {
	PerSecond float64       // >0 每秒补充令牌数
	Burst     int           // >=1 桶容量
	IdleTTL   time.Duration // >0 空闲回收阈值
}

type tokenBucket struct {
	tokens float64   // 当前令牌数，范围 [0, Burst]
	last   time.Time // 最近一次被访问（allow）的时间，用于补充与空闲回收
}

// rateLimiter 是并发安全的每 key 令牌桶限速器。
//
// 所有时间来自入参 now：补充量 = (now - last) * PerSecond，因此测试无需 sleep。
// now 回退（早于 last）时不补充、不报错，也不回拨 last。
type rateLimiter struct {
	cfg              rateLimiterConfig
	mu               sync.Mutex
	buckets          map[string]*tokenBucket
	allowsSincePrune int
}

// newRateLimiter 校验参数并创建限速器。PerSecond<=0、Burst<1、IdleTTL<=0
// 返回 ErrInvalidArgument；NaN/Inf 无法构成有意义的速率，同样拒绝。
func newRateLimiter(cfg rateLimiterConfig) (*rateLimiter, error) {
	if math.IsNaN(cfg.PerSecond) || math.IsInf(cfg.PerSecond, 0) || cfg.PerSecond <= 0 {
		return nil, fmt.Errorf("%w: rate limiter PerSecond must be > 0, got %v", ErrInvalidArgument, cfg.PerSecond)
	}
	if cfg.Burst < 1 {
		return nil, fmt.Errorf("%w: rate limiter Burst must be >= 1, got %d", ErrInvalidArgument, cfg.Burst)
	}
	if cfg.IdleTTL <= 0 {
		return nil, fmt.Errorf("%w: rate limiter IdleTTL must be > 0, got %v", ErrInvalidArgument, cfg.IdleTTL)
	}
	return &rateLimiter{
		cfg:     cfg,
		buckets: make(map[string]*tokenBucket),
	}, nil
}

// allow 尝试为 key 消耗一个令牌：成功返回 true（消耗 1 个），无令牌返回 false。
// key 首次出现时桶是满的（Burst 个令牌）。
func (r *rateLimiter) allow(key string, now time.Time) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	bucket := r.buckets[key]
	if bucket == nil {
		bucket = &tokenBucket{tokens: float64(r.cfg.Burst), last: now}
		r.buckets[key] = bucket
		// 内存有界：key 表超过上限时先清理空闲 key，仍超限则淘汰最久未访问的 key。
		if len(r.buckets) > rateLimiterMaxKeys {
			r.pruneLocked(now)
			if len(r.buckets) > rateLimiterMaxKeys {
				r.evictOldestLocked(rateLimiterMaxKeys/2, key)
			}
		}
	} else {
		r.refill(bucket, now)
	}

	allowed := bucket.tokens >= 1
	if allowed {
		bucket.tokens--
	}
	r.touch(bucket, now)

	// 惰性清理：即使调用方从不调用 prune，key 表也不会无界增长。
	r.allowsSincePrune++
	if r.allowsSincePrune >= rateLimiterLazyPruneEvery {
		r.allowsSincePrune = 0
		r.pruneLocked(now)
	}
	return allowed
}

// prune 回收超过 IdleTTL 未被访问的 key，返回回收数量。
// 刚刚被访问（含本次 now）的 key 不会被回收。
func (r *rateLimiter) prune(now time.Time) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pruneLocked(now)
}

// size 返回当前跟踪的 key 数量（含尚未满一个时间窗的新 key）。
func (r *rateLimiter) size() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.buckets)
}

// refill 按 now 单调补充令牌，上限 Burst。调用方需持有锁。
func (r *rateLimiter) refill(bucket *tokenBucket, now time.Time) {
	if !now.After(bucket.last) {
		// now 回退：不补充。
		return
	}
	tokens := bucket.tokens + now.Sub(bucket.last).Seconds()*r.cfg.PerSecond
	if limit := float64(r.cfg.Burst); tokens > limit {
		tokens = limit
	}
	bucket.tokens = tokens
}

// touch 单调推进 last：now 回退时不回拨。调用方需持有锁。
func (r *rateLimiter) touch(bucket *tokenBucket, now time.Time) {
	if now.After(bucket.last) {
		bucket.last = now
	}
}

// pruneLocked 是 prune 的持锁版本。调用方需持有锁。
func (r *rateLimiter) pruneLocked(now time.Time) int {
	removed := 0
	for key, bucket := range r.buckets {
		if now.Sub(bucket.last) >= r.cfg.IdleTTL {
			delete(r.buckets, key)
			removed++
		}
	}
	return removed
}

// evictOldestLocked 在 key 表超过硬上限时淘汰最久未访问的 key，直到只剩 keep 个。
// except 是本次正在创建的 key，不允许被淘汰。调用方需持有锁。
func (r *rateLimiter) evictOldestLocked(keep int, except string) int {
	if len(r.buckets) <= keep {
		return 0
	}
	type entry struct {
		key  string
		last time.Time
	}
	entries := make([]entry, 0, len(r.buckets))
	for key, bucket := range r.buckets {
		if key == except {
			continue
		}
		entries = append(entries, entry{key: key, last: bucket.last})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].last.Equal(entries[j].last) {
			return entries[i].key < entries[j].key
		}
		return entries[i].last.Before(entries[j].last)
	})

	removed := 0
	for i := 0; i < len(entries) && len(r.buckets) > keep; i++ {
		if _, ok := r.buckets[entries[i].key]; !ok {
			continue
		}
		delete(r.buckets, entries[i].key)
		removed++
	}
	return removed
}
