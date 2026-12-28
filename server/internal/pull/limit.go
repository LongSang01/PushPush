package pull

import (
	"sync"
	"time"

	"pushpush/internal/store"
)

// groupLimiter 管理单个拉取分组共享的令牌桶（每分钟）、滑动窗口（每小时）、冷却时间和并发槽。
type groupLimiter struct {
	mu         sync.Mutex
	groupID    int64
	tokens     float64
	lastRefill time.Time
	reqTimes   []int64 // 最近一小时内已发出的请求时间（UnixMilli），进程重启时由 DB 恢复
	cooldownMS int64
	active     int
}

func newGroupLimiter(groupID int64, cooldownMS int64, perMinute int, pastRequests []int64, now time.Time) *groupLimiter {
	tokens := float64(perMinute)
	if tokens < 0 {
		tokens = 0
	}
	gl := &groupLimiter{
		groupID:    groupID,
		tokens:     tokens,
		lastRefill: now,
		cooldownMS: cooldownMS,
	}
	gl.reqTimes = append(gl.reqTimes, pastRequests...)
	return gl
}

func (gl *groupLimiter) updateCooldown(cooldownMS int64) {
	gl.mu.Lock()
	defer gl.mu.Unlock()
	if cooldownMS > gl.cooldownMS {
		gl.cooldownMS = cooldownMS
	}
}

// checkAndConsume 非阻塞尝试占用一次请求预算；失败时返回预计可重试的时间。
// 并发槽需另外调用 acquireSlot / releaseSlot。
func (gl *groupLimiter) checkAndConsume(g *store.PullRateGroup, now time.Time) (bool, time.Time, string) {
	gl.mu.Lock()
	defer gl.mu.Unlock()

	nowMS := now.UnixMilli()

	// 1. 组级限流冷却（由 YAML rate_limit 规则触发）
	if gl.cooldownMS > nowMS {
		return false, time.UnixMilli(gl.cooldownMS).Add(5 * time.Second), "拉取分组正处于限流冷却期"
	}

	// 2. 每分钟令牌桶
	if g.PerMinute > 0 {
		ratePerSec := float64(g.PerMinute) / 60.0
		elapsed := now.Sub(gl.lastRefill).Seconds()
		if elapsed > 0 {
			gl.tokens += elapsed * ratePerSec
		}
		capTokens := float64(g.PerMinute)
		if gl.tokens > capTokens {
			gl.tokens = capTokens
		}
		if gl.tokens < 1 {
			waitSec := (1 - gl.tokens) / ratePerSec
			return false, now.Add(time.Duration(waitSec*float64(time.Second)) + time.Second), "已达分组每分钟请求上限"
		}
	}

	// 3. 每小时滑动窗口（清除 1h 前的记录）
	cutoff := nowMS - 3600_000
	kept := gl.reqTimes[:0]
	for _, ts := range gl.reqTimes {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	gl.reqTimes = kept
	if g.PerHour > 0 && len(gl.reqTimes) >= g.PerHour {
		oldest := gl.reqTimes[len(gl.reqTimes)-g.PerHour]
		return false, time.UnixMilli(oldest + 3600_000 + 1000), "已达分组每小时请求上限"
	}

	// 允许本次请求：扣除令牌并登记
	if g.PerMinute > 0 {
		gl.tokens -= 1
	}
	gl.lastRefill = now
	gl.reqTimes = append(gl.reqTimes, nowMS)
	return true, time.Time{}, ""
}

func (gl *groupLimiter) acquireSlot(conc int) bool {
	if conc < 1 {
		conc = 1
	}
	gl.mu.Lock()
	defer gl.mu.Unlock()
	if gl.active >= conc {
		return false
	}
	gl.active++
	return true
}

func (gl *groupLimiter) releaseSlot() {
	gl.mu.Lock()
	defer gl.mu.Unlock()
	if gl.active > 0 {
		gl.active--
	}
}
