package stats

import (
	"testing"
	"time"

	"pushpush/internal/model"
	"pushpush/internal/store"
)

func TestStatsOverflowFailureMergeAndCooldown(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	r1, err := st.DB.Exec(`INSERT INTO messages(id,api_key_id,title,body,priority,created_at) VALUES('s1',1,'s1','',3,?)`, now-100)
	if err != nil {
		t.Fatal(err)
	}
	m1Seq, _ := r1.LastInsertId()
	r2, err := st.DB.Exec(`INSERT INTO messages(id,api_key_id,title,body,priority,created_at) VALUES('s2',1,'s2','',3,?)`, now)
	if err != nil {
		t.Fatal(err)
	}
	m2Seq, _ := r2.LastInsertId()

	e := NewStatsEngine(st, func() int { return 0 })
	e.max = 2
	e.data[deltaKey{Seq: m1Seq, DeviceID: 1}] = statsDelta{Flags: model.FlagArrived}
	e.data[deltaKey{Seq: m1Seq, DeviceID: 2}] = statsDelta{Flags: model.FlagArrived}
	_ = st.Close() // 强制 writeBatch 失败

	if !e.Record(3, m2Seq, model.FlagArrived, 1) {
		t.Fatal("Record 应接收有效 ACK")
	}
	e.mu.RLock()
	_, ok1 := e.data[deltaKey{Seq: m1Seq, DeviceID: 1}]
	_, ok2 := e.data[deltaKey{Seq: m1Seq, DeviceID: 2}]
	_, okNew := e.data[deltaKey{Seq: m2Seq, DeviceID: 3}]
	retryAt := e.overflowRetryAt
	e.mu.RUnlock()
	if !ok1 || !ok2 || !okNew {
		t.Fatalf("溢出落盘失败后批次未 merge 回内存: %v %v %v", ok1, ok2, okNew)
	}
	if !retryAt.After(time.Now()) {
		t.Fatal("溢出落盘失败后应设置冷却时间")
	}
	e.Record(4, m2Seq, model.FlagArrived, 1)
	e.mu.RLock()
	sameRetry := e.overflowRetryAt.Equal(retryAt)
	e.mu.RUnlock()
	if !sameRetry {
		t.Fatal("冷却期内不应重复触发溢出落盘")
	}
}

func TestStatsLatencySampleDedup(t *testing.T) {
	st, err := store.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UnixMilli()
	r, err := st.DB.Exec(`INSERT INTO messages(id,api_key_id,title,body,priority,created_at) VALUES('lat1',1,'lat','',3,?)`, now-50)
	if err != nil {
		t.Fatal(err)
	}
	seq, _ := r.LastInsertId()
	e := NewStatsEngine(st, func() int { return 0 })

	countSamples := func() int {
		e.latMu.Lock()
		defer e.latMu.Unlock()
		n := 0
		for _, b := range e.buckets {
			n += len(b.Samples)
		}
		return n
	}

	// HTTP 补拉（via=2）不产生实时延迟样本
	if !e.Record(7, seq, model.FlagArrived, 2) {
		t.Fatal("Record 应接收有效 ACK")
	}
	if n := countSamples(); n != 0 {
		t.Fatalf("via=2 ACK 不应产生实时延迟样本，实际 %d", n)
	}

	// WS 实时（via=1）同一 (deviceID, seq) 只采样一次
	if !e.Record(7, seq, model.FlagArrived, 1) || !e.Record(7, seq, model.FlagArrived, 1) {
		t.Fatal("Record 应接收有效 ACK")
	}
	if n := countSamples(); n != 1 {
		t.Fatalf("同一设备同一消息实时延迟应只采样一次，实际 %d", n)
	}
}
