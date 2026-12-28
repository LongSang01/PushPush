package stats

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pushpush/internal/model"
	"pushpush/internal/store"
)

type deltaKey struct {
	Seq      int64
	DeviceID int64
}

type statsDelta struct {
	Flags       int
	Via         int
	ArrivedAt   int64
	DisplayedAt int64
	ClickedAt   int64
	DismissedAt int64
}

type latBucket struct {
	WindowStart int64
	Samples     []int64
}

// StatsEngine 负责：内存增量实时合并（查询零延迟）+ 2 秒批量幂等落盘。
type StatsEngine struct {
	st           *store.Store
	onlineCount  func() int
	mu           sync.RWMutex
	max          int
	data         map[deltaKey]statsDelta
	lastAckByDev map[int64]int64

	maxSeq atomic.Int64
	minSeq atomic.Int64

	latMu      sync.Mutex
	buckets    [288]latBucket // 5 分钟一格，覆盖最近 24 小时
	latSeen    map[deltaKey]int
	latRing    [32768]deltaKey
	latRingPos int

	overflowRetryAt time.Time // 内存溢出落盘失败后的冷却截止时间（受 e.mu 保护）
	flushCh         chan struct{}
}

func NewStatsEngine(st *store.Store, onlineCount func() int) *StatsEngine {
	if onlineCount == nil {
		onlineCount = func() int { return 0 }
	}
	e := &StatsEngine{
		st:           st,
		onlineCount:  onlineCount,
		max:          20000,
		data:         make(map[deltaKey]statsDelta),
		lastAckByDev: make(map[int64]int64),
		latSeen:      make(map[deltaKey]int, 32768),
		flushCh:      make(chan struct{}, 1),
	}
	rows, err := st.DB.Query(`SELECT id, last_ack_seq FROM devices`)
	if err == nil {
		for rows.Next() {
			var id, seq int64
			if rows.Scan(&id, &seq) == nil {
				e.lastAckByDev[id] = seq
			}
		}
		rows.Close()
	}
	var maxSeq, minSeq int64
	_ = st.DB.QueryRow(`SELECT COALESCE(MAX(seq),0), COALESCE(MIN(seq),0) FROM messages`).Scan(&maxSeq, &minSeq)
	e.maxSeq.Store(maxSeq)
	if minSeq > 0 {
		e.minSeq.Store(minSeq - 1)
	}
	return e
}

// MaxSeq 返回当前已知最大消息 seq。
func (e *StatsEngine) MaxSeq() int64 { return e.maxSeq.Load() }

// AdvanceMaxSeq 以 CAS 方式推进最大消息 seq（只增不减）。
func (e *StatsEngine) AdvanceMaxSeq(seq int64) {
	for {
		cur := e.maxSeq.Load()
		if seq <= cur || e.maxSeq.CompareAndSwap(cur, seq) {
			return
		}
	}
}

func mergeDelta(a, b statsDelta) statsDelta {
	out := a
	out.Flags |= b.Flags
	if b.Via != 0 {
		out.Via = b.Via
	}
	out.ArrivedAt = minNonZero(out.ArrivedAt, b.ArrivedAt)
	out.DisplayedAt = minNonZero(out.DisplayedAt, b.DisplayedAt)
	out.ClickedAt = minNonZero(out.ClickedAt, b.ClickedAt)
	out.DismissedAt = minNonZero(out.DismissedAt, b.DismissedAt)
	return out
}

func minNonZero(a, b int64) int64 {
	if a == 0 {
		return b
	}
	if b == 0 || a < b {
		return a
	}
	return b
}

// RecordBatch 批量记录设备 ACK：一次性查目标 seq 的 created_at，单锁合并增量与延迟采样。
func (e *StatsEngine) RecordBatch(deviceID int64, items []model.AckItem) (accepted int, maxArrivedSeq int64) {
	if len(items) == 0 {
		return 0, 0
	}
	type pending struct {
		seq    int64
		flags  int
		via    int
		d      statsDelta
		latVia bool
	}
	now := time.Now().UnixMilli()
	maxSeq := e.maxSeq.Load()
	minSeq := e.minSeq.Load()
	pend := make([]pending, 0, len(items))
	seen := make(map[int64]bool, len(items))
	latSeqs := make([]int64, 0, len(items))

	for _, it := range items {
		flags := it.Flags & 0xF
		if it.Seq <= 0 || it.Seq > maxSeq || it.Seq <= minSeq || flags == 0 || seen[it.Seq] {
			continue
		}
		seen[it.Seq] = true
		via := it.Via
		if via != 2 {
			via = 1
		}
		d := statsDelta{Flags: flags, Via: via}
		if flags&model.FlagArrived != 0 {
			d.ArrivedAt = now
		}
		if flags&model.FlagDisplayed != 0 {
			d.DisplayedAt = now
		}
		if flags&model.FlagClicked != 0 {
			d.ClickedAt = now
		}
		if flags&model.FlagDismissed != 0 {
			d.DismissedAt = now
		}
		latVia := flags&model.FlagArrived != 0 && via == 1
		if latVia {
			latSeqs = append(latSeqs, it.Seq)
		}
		pend = append(pend, pending{seq: it.Seq, flags: flags, via: via, d: d, latVia: latVia})
	}
	if len(pend) == 0 {
		return 0, 0
	}

	e.mu.Lock()
	if len(e.data) >= e.max && time.Now().After(e.overflowRetryAt) {
		e.overflowRetryAt = time.Now().Add(5 * time.Second)
		batch := e.drainLocked(2000)
		e.mu.Unlock()
		if err := e.writeBatch(batch); err != nil {
			e.mergeBack(batch)
		}
		e.mu.Lock()
	}
	for _, p := range pend {
		k := deltaKey{Seq: p.seq, DeviceID: deviceID}
		e.data[k] = mergeDelta(e.data[k], p.d)
		if (p.flags&model.FlagArrived) != 0 && p.seq > e.lastAckByDev[deviceID] {
			e.lastAckByDev[deviceID] = p.seq
		}
		if (p.flags&model.FlagArrived) != 0 && p.seq > maxArrivedSeq {
			maxArrivedSeq = p.seq
		}
	}
	dirty := len(e.data)
	e.mu.Unlock()

	accepted = len(pend)
	if len(latSeqs) > 0 {
		createdMap := e.messageCreatedAtMap(latSeqs)
		e.latMu.Lock()
		nowSec := time.Now().Unix()
		slot := nowSec / 300
		idx := int(slot % 288)
		if e.buckets[idx].WindowStart != slot*300 {
			e.buckets[idx] = latBucket{WindowStart: slot * 300}
		}
		if e.latSeen == nil {
			e.latSeen = make(map[deltaKey]int, 32768)
		}
		for seq, createdAt := range createdMap {
			lat := now - createdAt
			if createdAt == 0 || lat < 0 || lat > 24*3600*1000 {
				continue
			}
			key := deltaKey{Seq: seq, DeviceID: deviceID}
			if pos, ok := e.latSeen[key]; ok && e.latRing[pos] == key {
				continue
			}
			if old := e.latRing[e.latRingPos]; old.Seq != 0 {
				delete(e.latSeen, old)
			}
			e.latRing[e.latRingPos] = key
			e.latSeen[key] = e.latRingPos
			e.latRingPos = (e.latRingPos + 1) % len(e.latRing)
			if len(e.buckets[idx].Samples) < 1000 {
				e.buckets[idx].Samples = append(e.buckets[idx].Samples, lat)
			} else {
				pos := int(nowSec+deviceID) % 1000
				e.buckets[idx].Samples[pos] = lat
			}
		}
		e.latMu.Unlock()
	}
	if dirty >= 100 {
		select {
		case e.flushCh <- struct{}{}:
		default:
		}
	}
	return accepted, maxArrivedSeq
}

// Record 记录单条设备 ACK。
func (e *StatsEngine) Record(deviceID, seq int64, flags, via int) bool {
	accepted, _ := e.RecordBatch(deviceID, []model.AckItem{{Seq: seq, Flags: flags, Via: via}})
	return accepted > 0
}

func (e *StatsEngine) messageCreatedAtMap(seqs []int64) map[int64]int64 {
	out := make(map[int64]int64, len(seqs))
	for start := 0; start < len(seqs); start += 300 {
		part := seqs[start:min(start+300, len(seqs))]
		ph := make([]string, len(part))
		args := make([]any, len(part))
		for i, seq := range part {
			ph[i] = "?"
			args[i] = seq
		}
		rows, err := e.st.DB.Query(`SELECT seq, created_at FROM messages WHERE seq IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var seq, ca int64
			if rows.Scan(&seq, &ca) == nil {
				out[seq] = ca
			}
		}
		rows.Close()
	}
	return out
}

func (e *StatsEngine) DeviceLastAck(deviceID, dbVal int64) int64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if v := e.lastAckByDev[deviceID]; v > dbVal {
		return v
	}
	return dbVal
}

func (e *StatsEngine) drainLocked(maxN int) map[deltaKey]statsDelta {
	out := make(map[deltaKey]statsDelta, len(e.data))
	i := 0
	for k, v := range e.data {
		out[k] = v
		delete(e.data, k)
		i++
		if i >= maxN {
			break
		}
	}
	return out
}

func (e *StatsEngine) Run(ctx context.Context) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			e.FlushNow()
			return
		case <-ticker.C:
			e.FlushNow()
		case <-e.flushCh:
			e.FlushNow()
		}
	}
}

func (e *StatsEngine) FlushNow() {
	for i := 0; i < 10; i++ {
		e.mu.Lock()
		if len(e.data) == 0 {
			e.mu.Unlock()
			return
		}
		batch := e.drainLocked(200)
		e.mu.Unlock()
		if err := e.writeBatch(batch); err != nil {
			// 写库失败则把数据放回增量缓存，下一轮重试，不丢数据
			e.mergeBack(batch)
			return
		}
	}
}

func (e *StatsEngine) mergeBack(batch map[deltaKey]statsDelta) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, v := range batch {
		if old, exists := e.data[k]; exists {
			e.data[k] = mergeDelta(old, v)
		} else {
			e.data[k] = v
		}
	}
}

func (e *StatsEngine) writeBatch(batch map[deltaKey]statsDelta) error {
	s := e.st
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.Prepare(`INSERT INTO message_delivery(message_seq,device_id,flags,via,arrived_at,displayed_at,clicked_at,dismissed_at)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(message_seq,device_id) DO UPDATE SET
			flags = message_delivery.flags | excluded.flags,
			via = excluded.via,
			arrived_at = CASE WHEN excluded.arrived_at IS NOT NULL AND (arrived_at IS NULL OR excluded.arrived_at < arrived_at) THEN excluded.arrived_at ELSE arrived_at END,
			displayed_at = CASE WHEN excluded.displayed_at IS NOT NULL AND (displayed_at IS NULL OR excluded.displayed_at < displayed_at) THEN excluded.displayed_at ELSE displayed_at END,
			clicked_at = CASE WHEN excluded.clicked_at IS NOT NULL AND (clicked_at IS NULL OR excluded.clicked_at < clicked_at) THEN excluded.clicked_at ELSE clicked_at END,
			dismissed_at = CASE WHEN excluded.dismissed_at IS NOT NULL AND (dismissed_at IS NULL OR excluded.dismissed_at < dismissed_at) THEN excluded.dismissed_at ELSE dismissed_at END`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	type devMax struct {
		seq int64
	}
	maxSeqByDev := make(map[int64]int64)
	now := time.Now().UnixMilli()
	for k, v := range batch {
		var ca int64
		// 仅保留仍存在消息的统计行
		err := tx.QueryRow(`SELECT created_at FROM messages WHERE seq=?`, k.Seq).Scan(&ca)
		if err != nil {
			continue
		}
		_, err = stmt.Exec(k.Seq, k.DeviceID, v.Flags, v.Via, nullInt64(v.ArrivedAt), nullInt64(v.DisplayedAt), nullInt64(v.ClickedAt), nullInt64(v.DismissedAt))
		if err != nil {
			return err
		}
		if v.ArrivedAt > 0 && k.Seq > maxSeqByDev[k.DeviceID] {
			maxSeqByDev[k.DeviceID] = k.Seq
		}
	}
	for devID, seq := range maxSeqByDev {
		if _, err := tx.Exec(`UPDATE devices SET last_ack_seq=MAX(last_ack_seq,?), last_seen_at=MAX(last_seen_at,?) WHERE id=?`, seq, now, devID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func nullInt64(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

type DeliveryRow struct {
	MessageSeq  int64 `json:"message_seq"`
	DeviceID    int64 `json:"device_id"`
	Flags       int   `json:"flags"`
	Via         int   `json:"via"`
	ArrivedAt   int64 `json:"arrived_at"`
	DisplayedAt int64 `json:"displayed_at"`
	ClickedAt   int64 `json:"clicked_at"`
	DismissedAt int64 `json:"dismissed_at"`
}

// OverlayRows 把数据库行与内存增量合并，返回最新的准实时结果。
// allowedSeq 非 nil 时仅合并/追加集合内的消息 seq。
func (e *StatsEngine) OverlayRows(rows []DeliveryRow, allowedSeq map[int64]struct{}) []DeliveryRow {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if len(e.data) == 0 {
		return rows
	}
	idx := make(map[deltaKey]int, len(rows))
	for i, r := range rows {
		idx[deltaKey{Seq: r.MessageSeq, DeviceID: r.DeviceID}] = i
	}
	for k, d := range e.data {
		if allowedSeq != nil {
			if _, ok := allowedSeq[k.Seq]; !ok {
				continue
			}
		}
		pos, ok := idx[k]
		if !ok {
			rows = append(rows, DeliveryRow{
				MessageSeq: k.Seq, DeviceID: k.DeviceID, Flags: d.Flags, Via: d.Via,
				ArrivedAt: d.ArrivedAt, DisplayedAt: d.DisplayedAt,
				ClickedAt: d.ClickedAt, DismissedAt: d.DismissedAt,
			})
			idx[k] = len(rows) - 1
			continue
		}
		r := &rows[pos]
		d0 := statsDelta{Flags: r.Flags, Via: r.Via, ArrivedAt: r.ArrivedAt, DisplayedAt: r.DisplayedAt, ClickedAt: r.ClickedAt, DismissedAt: r.DismissedAt}
		m := mergeDelta(d0, d)
		r.Flags, r.Via = m.Flags, m.Via
		r.ArrivedAt, r.DisplayedAt, r.ClickedAt, r.DismissedAt = m.ArrivedAt, m.DisplayedAt, m.ClickedAt, m.DismissedAt
	}
	return rows
}

type OverviewStats struct {
	OnlineDevices      int     `json:"online_devices"`
	TotalDevices       int     `json:"total_devices"`
	Sent24h            int64   `json:"sent_24h"`
	Arrived24h         int64   `json:"arrived_24h"`
	Displayed24h       int64   `json:"displayed_24h"`
	Clicked24h         int64   `json:"clicked_24h"`
	ExpectedDeliveries int64   `json:"expected_deliveries"`
	ArrivalRate        float64 `json:"arrival_rate"`
	AvgLatencyMs       int64   `json:"avg_latency_ms"`
	P95LatencyMs       int64   `json:"p95_latency_ms"`
}

func (e *StatsEngine) Overview() OverviewStats {
	var o OverviewStats
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM devices WHERE enabled=1`).Scan(&o.TotalDevices)
	o.OnlineDevices = e.onlineCount()

	since := time.Now().Add(-24 * time.Hour).UnixMilli()
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM messages WHERE created_at>=?`, since).Scan(&o.Sent24h)
	// 按每条消息的目标分组累加启用接收设备数
	_ = e.st.DB.QueryRow(`SELECT COUNT(*) FROM messages m
		JOIN message_groups mg ON mg.message_seq=m.seq
		JOIN devices d ON d.group_id=mg.group_id AND d.enabled=1
		WHERE m.created_at>=?`, since).Scan(&o.ExpectedDeliveries)

	rows, err := e.st.DB.Query(`SELECT d.message_seq, d.device_id, d.flags, COALESCE(d.arrived_at,0), m.created_at
		FROM message_delivery d JOIN messages m ON m.seq=d.message_seq WHERE m.created_at>=?`, since)
	type rec struct {
		seq, dev int64
		flags    int
		arr, crt int64
	}
	var list []rec
	if err == nil {
		for rows.Next() {
			var r rec
			if rows.Scan(&r.seq, &r.dev, &r.flags, &r.arr, &r.crt) == nil {
				list = append(list, r)
			}
		}
		rows.Close()
	}

	// 快照增量（不持锁做 DB 查询）
	e.mu.RLock()
	deltaCopy := make([]struct {
		k deltaKey
		v statsDelta
	}, 0, len(e.data))
	for k, v := range e.data {
		deltaCopy = append(deltaCopy, struct {
			k deltaKey
			v statsDelta
		}{k, v})
	}
	e.mu.RUnlock()

	if len(deltaCopy) > 0 {
		idx := make(map[string]int, len(list))
		for i, r := range list {
			idx[deltaMapKey(r.seq, r.dev)] = i
		}
		createdCache := make(map[int64]int64)
		for _, item := range deltaCopy {
			k, d := item.k, item.v
			created, cached := createdCache[k.Seq]
			if !cached {
				if c, ok := e.messageCreated(k.Seq); ok {
					created = c
					createdCache[k.Seq] = c
				}
			}
			if created == 0 || created < since {
				continue
			}
			key := deltaMapKey(k.Seq, k.DeviceID)
			if pos, found := idx[key]; found {
				r := list[pos]
				if d.ArrivedAt > 0 && (r.arr == 0 || d.ArrivedAt < r.arr) {
					r.arr = d.ArrivedAt
				}
				r.flags |= d.Flags
				list[pos] = r
			} else {
				list = append(list, rec{seq: k.Seq, dev: k.DeviceID, flags: d.Flags, arr: d.ArrivedAt, crt: created})
				idx[key] = len(list) - 1
			}
		}
	}

	for _, r := range list {
		if r.flags&model.FlagArrived != 0 {
			o.Arrived24h++
		}
		if r.flags&model.FlagDisplayed != 0 {
			o.Displayed24h++
		}
		if r.flags&model.FlagClicked != 0 {
			o.Clicked24h++
		}
	}
	if o.ExpectedDeliveries > 0 {
		o.ArrivalRate = float64(o.Arrived24h) / float64(o.ExpectedDeliveries) * 100
		if o.ArrivalRate > 100 {
			o.ArrivalRate = 100
		}
	}

	// 延迟统计（最近 24h 内存环形桶）
	cutoff := time.Now().Add(-24 * time.Hour).Unix()
	var samples []int64
	e.latMu.Lock()
	for _, b := range e.buckets {
		if b.WindowStart >= cutoff && len(b.Samples) > 0 {
			samples = append(samples, b.Samples...)
		}
	}
	e.latMu.Unlock()
	if len(samples) > 0 {
		var sum int64
		for _, v := range samples {
			sum += v
		}
		o.AvgLatencyMs = sum / int64(len(samples))
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		o.P95LatencyMs = samples[int(float64(len(samples)-1)*0.95)]
	}
	return o
}

func (e *StatsEngine) messageCreated(seq int64) (int64, bool) {
	var t int64
	if err := e.st.DB.QueryRow(`SELECT created_at FROM messages WHERE seq=?`, seq).Scan(&t); err != nil {
		return 0, false
	}
	return t, true
}

func deltaMapKey(seq, dev int64) string {
	return fmtInt(seq) + ":" + fmtInt(dev)
}

func fmtInt(v int64) string {
	return strconv.FormatInt(v, 10)
}
