package app

import (
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pushpush/internal/security"
)

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type 必须为 application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10) // 16KB 硬上限，超出返回错误不截断
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "请求 JSON 格式错误或超出 16KB 大小限制")
		return false
	}
	return true
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	k := r.Context().Value(ctxAPIKey).(*APIKeyRecord)
	var in PublishInput
	if !decodeJSONBody(w, r, &in) {
		return
	}
	idemKey := r.Header.Get("Idempotency-Key")
	if idemKey == "" {
		idemKey = in.IdempotencyKey
	}
	m, dup, err := s.publish(k.ID, k.GroupIDs, in, idemKey)
	if err != nil {
		if errors.Is(err, errInvalidInput) {
			msg := strings.TrimPrefix(err.Error(), errInvalidInput.Error()+": ")
			writeErr(w, http.StatusBadRequest, "invalid_message", msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal_error", "消息发送失败，请稍后重试")
		return
	}
	status := http.StatusAccepted
	if dup {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"id": m.ID, "seq": m.Seq, "status": "queued",
		"duplicate": dup, "created_at": m.CreatedAt,
	})
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	dev := r.Context().Value(ctxDevice).(*DeviceRecord)
	q := r.URL.Query()
	since := int64(0)
	if raw := q.Get("since"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_since", "since 参数必须为 64 位整数")
			return
		}
		since = v
	}
	if since < 0 {
		since = 0
	}
	limit := security.ParseIntDefault(q.Get("limit"), 200)
	if limit < 1 || limit > 500 {
		limit = 200
	}
	groupID := dev.GroupID
	_ = s.st.DB.QueryRow(`SELECT group_id FROM devices WHERE id=?`, dev.ID).Scan(&groupID)
	rows, err := s.st.DB.Query(`SELECT `+msgSelectCols+` FROM messages m LEFT JOIN api_keys k ON k.id=m.api_key_id WHERE m.seq > ? AND EXISTS (SELECT 1 FROM message_groups mg WHERE mg.message_seq=m.seq AND mg.group_id=?) ORDER BY m.seq ASC LIMIT ?`, since, groupID, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "查询消息失败")
		return
	}
	list := s.scanMessages(rows)
	rows.Close()

	s.st.WriteMu.Lock()
	_, _ = s.st.DB.Exec(`UPDATE devices SET last_seen_at=MAX(last_seen_at,?) WHERE id=?`, time.Now().UnixMilli(), dev.ID)
	s.st.WriteMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"messages":    list,
		"latest_seq":  s.stats.MaxSeq(),
		"server_time": time.Now().UnixMilli(),
	})
}

func (s *Server) handleHTTPAck(w http.ResponseWriter, r *http.Request) {
	dev := r.Context().Value(ctxDevice).(*DeviceRecord)
	var body struct {
		Items []ackItem `json:"items"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	items := body.Items
	if len(items) > 500 {
		items = items[:500]
	}
	groupID := dev.GroupID
	_ = s.st.DB.QueryRow(`SELECT group_id FROM devices WHERE id=?`, dev.ID).Scan(&groupID)
	seqs := make([]int64, len(items))
	for i, it := range items {
		seqs[i] = it.Seq
	}
	targets := s.messageSeqsForGroup(seqs, groupID)
	filtered := make([]ackItem, 0, len(items))
	for _, it := range items {
		if !targets[it.Seq] {
			continue
		}
		it.Via = 2 // HTTP 补报标记为补拉
		filtered = append(filtered, it)
	}
	accepted, maxArrived := s.stats.RecordBatch(dev.ID, filtered)
	maxAckSeq := dev.LastAckSeq
	if maxArrived > maxAckSeq {
		maxAckSeq = maxArrived
	}
	if maxAckSeq > dev.LastAckSeq {
		s.st.WriteMu.Lock()
		_, _ = s.st.DB.Exec(`UPDATE devices SET last_ack_seq=MAX(last_ack_seq,?), last_seen_at=MAX(last_seen_at,?) WHERE id=?`, maxAckSeq, time.Now().UnixMilli(), dev.ID)
		s.st.WriteMu.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": accepted})
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	ip := reqIP(r)
	if !s.pairLimit.Allow("pair:"+ip, 20, time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "配对尝试过于频繁，请 5 分钟后再试")
		return
	}
	var body struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if !s.auth.consumePairCode(body.Code) {
		s.pairLimit.RecordFail("pair:"+ip, 20, time.Minute, 5*time.Minute)
		s.st.Audit("pair_failed", ip, "配对码错误或已过期")
		writeErr(w, http.StatusUnauthorized, "invalid_pair_code", "配对码无效或已过期")
		return
	}
	name := strings.TrimSpace(body.DeviceName)
	if len(name) == 0 {
		name = "Android-" + security.RandomHex(3)
	}
	if len(name) > 128 {
		name = security.TruncateUTF8Bytes(name, 128)
	}
	full, prefix, hash := security.GenerateToken("dt")
	now := time.Now().UnixMilli()

	groupID := s.defaultGroupID()
	if groupID == 0 {
		writeErr(w, http.StatusInternalServerError, "db_error", "默认分组不存在")
		return
	}
	id := s.st.NextID()
	s.st.WriteMu.Lock()
	_, err := s.st.DB.Exec(`INSERT INTO devices(id,name,group_id,token_prefix,token_hash,enabled,created_at) VALUES(?,?,?,?,?,1,?)`, id, name, groupID, prefix, hash, now)
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "保存设备失败")
		return
	}
	s.st.Audit("device_paired", ip, "新设备配对: "+name)
	s.sse.Broadcast("device", map[string]any{"event": "paired", "device_id": id})

	cfg := s.getSettings()
	writeJSON(w, http.StatusCreated, map[string]any{
		"device_id":         id,
		"device_token":      full,
		"name":              name,
		"ping_interval_sec": cfg.PingIntervalSec,
		"popup_per_min":     cfg.PopupPerMin,
	})
}

func (s *Server) publicBaseURL(r *http.Request) string {
	if pub := s.getSettings().PublicURL; pub != "" {
		if u, err := url.Parse(pub); err == nil {
			// 若 public_url 已显式包含子路径，则直接视为完整外部根地址
			if u.Path != "" && u.Path != "/" {
				return strings.TrimRight(pub, "/")
			}
			return strings.TrimRight(u.Scheme+"://"+u.Host, "/") + s.externalPrefix(r)
		}
	}
	// 未配置 public_url 时，仅允许从 IP 字面量或 localhost 的 Host 推导外部地址
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	hostname := strings.Trim(host, "[]")
	if h, _, err := net.SplitHostPort(host); err == nil {
		hostname = h
	}
	if net.ParseIP(hostname) == nil && !strings.EqualFold(hostname, "localhost") {
		return ""
	}
	scheme := "http"
	if isHTTPSRequest(r) {
		scheme = "https"
	}
	return scheme + "://" + host + s.externalPrefix(r)
}

func (s *Server) externalPrefix(r *http.Request) string {
	if p, ok := r.Context().Value(ctxBasePath).(string); ok {
		return p
	}
	return s.cfg.BasePath
}
