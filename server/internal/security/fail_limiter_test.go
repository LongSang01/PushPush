package security

import (
	"fmt"
	"testing"
	"time"
)

func TestFailLimiterFullTableDoesNotLockOutNewIPs(t *testing.T) {
	f := NewFailLimiter()
	f.maxSize = 20
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("10.0.0.%d", i)
		for j := 0; j < 5; j++ {
			f.RecordFail(key, 5, time.Minute, time.Minute)
		}
	}
	for i := 0; i < 200; i++ {
		key := fmt.Sprintf("2001:db8::%x", i)
		if !f.Allow(key, 5, time.Minute, time.Minute) {
			t.Fatalf("表满时新 IP 不应被 fail-closed 拒绝: %s", key)
		}
		f.RecordFail(key, 5, time.Minute, time.Minute)
	}
	if len(f.entries) > f.maxSize {
		t.Fatalf("entries 超过 maxSize: %d > %d", len(f.entries), f.maxSize)
	}
}

func TestFailLimiterLockAndCleanup(t *testing.T) {
	f := NewFailLimiter()
	for i := 0; i < 5; i++ {
		f.RecordFail("locked-ip", 5, time.Minute, 50*time.Millisecond)
	}
	if f.Allow("locked-ip", 5, time.Minute, 50*time.Millisecond) {
		t.Fatal("已锁定 key 应被拒绝")
	}
	time.Sleep(60 * time.Millisecond)
	if !f.Allow("locked-ip", 5, time.Minute, 50*time.Millisecond) {
		t.Fatal("锁定到期后应放行")
	}

	for i := 0; i < 20; i++ {
		f.entries[fmt.Sprintf("stale-%d", i)] = &failEntry{windowAt: time.Now().Add(-time.Hour)}
	}
	f.lastClean = time.Now().Add(-time.Minute)
	f.Allow("fresh-key", 5, time.Minute, time.Minute)
	for k := range f.entries {
		if len(k) >= 6 && k[:6] == "stale-" {
			t.Fatalf("过期条目未清理: %s", k)
		}
	}
}
