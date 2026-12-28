package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"pushpush/internal/security"
)

var dummyPasswordHash, _ = security.HashPassword("dummy-password-for-constant-time")

func (s *Server) writeArgonBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeErr(w, http.StatusTooManyRequests, "auth_busy", "认证服务繁忙，请稍后重试")
}

func isUniqueConstraintErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func validUsername(s string) bool {
	if len(s) < 3 || len(s) > 32 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return false
		}
	}
	return true
}

func (s *Server) handleAdminSetupStatus(w http.ResponseWriter, r *http.Request) {
	s.adminSecurityHeaders(w, r)
	writeJSON(w, http.StatusOK, map[string]any{"needs_setup": s.needsSetup()})
}

func (s *Server) handleAdminSetup(w http.ResponseWriter, r *http.Request) {
	s.adminSecurityHeaders(w, r)
	s.setupMu.Lock()
	defer s.setupMu.Unlock()
	if !s.needsSetup() {
		writeErr(w, http.StatusForbidden, "already_initialized", "系统已完成初始化")
		return
	}
	ip := reqIP(r)
	if !s.adminAuthLimit.Allow("setup:"+ip, 10, 10*time.Minute, 10*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "尝试次数过多，请稍后再试")
		return
	}
	var body struct {
		SetupCode string `json:"setup_code"`
		Username  string `json:"username"`
		Password  string `json:"password"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	if s.setupCodeHash == "" || !security.HashEqual(security.HashSecret(strings.TrimSpace(body.SetupCode)), s.setupCodeHash) {
		s.adminAuthLimit.RecordFail("setup:"+ip, 10, 10*time.Minute, 10*time.Minute)
		writeErr(w, http.StatusForbidden, "invalid_setup_code", "初始化码不正确（请查看服务器 journalctl 日志或 initial_setup_code 文件）")
		return
	}
	username := strings.TrimSpace(body.Username)
	if !validUsername(username) {
		writeErr(w, http.StatusBadRequest, "invalid_username", "用户名需为 3~32 位字母、数字或 _- . 字符")
		return
	}
	if len(body.Password) < 12 || len(body.Password) > 128 {
		writeErr(w, http.StatusBadRequest, "weak_password", "密码长度需为 12~128 字节")
		return
	}
	ph, err := security.HashPassword(body.Password)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash_error", "密码加密失败")
		return
	}
	uid := s.st.NextID()
	s.st.WriteMu.Lock()
	_, err = s.st.DB.Exec(`INSERT INTO admin_users(id,username,password_hash,created_at) VALUES(?,?,?,?)`, uid, username, ph, time.Now().UnixMilli())
	s.st.WriteMu.Unlock()
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeErr(w, http.StatusConflict, "user_exists", "管理员已存在")
		} else {
			writeErr(w, http.StatusInternalServerError, "db_error", "创建管理员失败")
		}
		return
	}
	s.setupCodeHash = ""
	_ = os.Remove(filepath.Join(s.cfg.DataDir, "initial_setup_code"))
	s.st.Audit("admin_setup", ip, "完成初始管理员创建: "+username)

	token, sess := s.auth.createSession(uid, username)
	setAdminCookie(w, r, token, s.getSettings().SessionMaxHours*3600)
	writeJSON(w, http.StatusCreated, map[string]any{"csrf_token": sess.CSRF, "username": username})
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	s.adminSecurityHeaders(w, r)
	ip := reqIP(r)
	limitKey := "login:" + ip
	if !s.adminAuthLimit.Allow(limitKey, 5, time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "login_locked", "登录失败次数过多，请 5 分钟后再试")
		return
	}
	var body struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTPCode string `json:"totp_code"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	username := strings.TrimSpace(body.Username)
	var id int64
	var hash, totp string
	err := s.st.DB.QueryRow(`SELECT id,password_hash,totp_secret FROM admin_users WHERE username=?`, username).Scan(&id, &hash, &totp)
	if err != nil {
		_, acquired := security.TryVerifyPassword(dummyPasswordHash, body.Password)
		if !acquired {
			s.writeArgonBusy(w)
			return
		}
		s.adminAuthLimit.RecordFail(limitKey, 5, time.Minute, 5*time.Minute)
		s.st.Audit("admin_login_fail", ip, "账号不存在或密码错误")
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
		return
	}
	pwOK, acquired := security.TryVerifyPassword(hash, body.Password)
	if !acquired {
		s.writeArgonBusy(w)
		return
	}
	if !pwOK {
		s.adminAuthLimit.RecordFail(limitKey, 5, time.Minute, 5*time.Minute)
		s.st.Audit("admin_login_fail", ip, "密码错误: "+username)
		writeErr(w, http.StatusUnauthorized, "invalid_credentials", "用户名或密码错误")
		return
	}
	if totp != "" {
		step, totpOK := security.VerifyTOTPStep(totp, body.TOTPCode, time.Now())
		if !totpOK {
			s.adminAuthLimit.RecordFail(limitKey, 5, time.Minute, 5*time.Minute)
			s.st.Audit("admin_login_fail", ip, "TOTP 验证码错误: "+username)
			writeErr(w, http.StatusUnauthorized, "totp_required", "两步验证码缺失或错误")
			return
		}
		if !s.consumeTOTPStep(id, step) {
			s.adminAuthLimit.RecordFail(limitKey, 5, time.Minute, 5*time.Minute)
			s.st.Audit("admin_login_fail", ip, "TOTP 验证码重放被拦截: "+username)
			writeErr(w, http.StatusUnauthorized, "totp_replayed", "该两步验证码已使用过，请等待下一个周期的新验证码")
			return
		}
	}
	s.adminAuthLimit.Reset(limitKey)
	token, sess := s.auth.createSession(id, username)
	setAdminCookie(w, r, token, s.getSettings().SessionMaxHours*3600)
	s.st.Audit("admin_login_ok", ip, "登录成功: "+username)
	writeJSON(w, http.StatusOK, map[string]any{"csrf_token": sess.CSRF, "username": username})
}

func (s *Server) handleAdminLogout(w http.ResponseWriter, r *http.Request) {
	if h, ok := r.Context().Value(ctxSessionHash).(string); ok {
		s.auth.deleteSession(h)
	}
	setAdminCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminSession(w http.ResponseWriter, r *http.Request) {
	sess := r.Context().Value(ctxAdmin).(*AdminSession)
	var totp string
	_ = s.st.DB.QueryRow(`SELECT totp_secret FROM admin_users WHERE id=?`, sess.UserID).Scan(&totp)
	writeJSON(w, http.StatusOK, map[string]any{
		"username": sess.Username, "csrf_token": sess.CSRF, "totp_enabled": totp != "",
	})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.DB.Query(`SELECT ` + msgSelectCols + ` FROM messages m LEFT JOIN api_keys k ON k.id=m.api_key_id ORDER BY m.seq DESC LIMIT 10`)
	var msgs []*Message
	if err == nil {
		msgs = s.scanMessages(rows)
		rows.Close()
	}
	if msgs == nil {
		msgs = []*Message{}
	}
	recentStats := s.computeMsgCounts(msgs)

	var dbSize int64
	if fi, err := os.Stat(filepath.Join(s.cfg.DataDir, "push.db")); err == nil {
		dbSize = fi.Size()
	}
	var mstat runtimeMemStats
	readMemStats(&mstat)

	mode := "nginx"
	if s.cfg.IsTLS() {
		mode = "standalone_ssl"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"overview": s.stats.Overview(),
		"recent":   recentStats,
		"system": map[string]any{
			"mode":       mode,
			"listen":     s.cfg.Listen,
			"public_url": s.publicBaseURL(r),
			"uptime_sec": int64(time.Since(s.startTime).Seconds()),
			"rss_mb":     mstat.RSSMB,
			"go_heap_mb": mstat.HeapMB,
			"db_size_mb": float64(dbSize) / 1024.0 / 1024.0,
			"latest_seq": s.stats.MaxSeq(),
		},
	})
}

type MsgWithCounts struct {
	*Message
	ArrivedCount   int      `json:"arrived_count"`
	DisplayedCount int      `json:"displayed_count"`
	ClickedCount   int      `json:"clicked_count"`
	GroupIDs       []int64  `json:"group_ids"`
	GroupNames     []string `json:"group_names"`
}

func (s *Server) computeMsgCounts(msgs []*Message) []MsgWithCounts {
	out := make([]MsgWithCounts, len(msgs))
	seqs := make([]int64, len(msgs))
	for i, m := range msgs {
		out[i] = MsgWithCounts{Message: m, GroupIDs: []int64{}, GroupNames: []string{}}
		seqs[i] = m.Seq
	}
	gidMap, gnameMap := s.messageGroupMap(seqs)
	for i, m := range msgs {
		if ids, ok := gidMap[m.Seq]; ok {
			out[i].GroupIDs = ids
		}
		if names, ok := gnameMap[m.Seq]; ok {
			out[i].GroupNames = names
		}
	}
	if len(seqs) == 0 {
		return out
	}
	placeholders := make([]string, len(seqs))
	args := make([]any, len(seqs))
	seqSet := make(map[int64]struct{}, len(seqs))
	for i, v := range seqs {
		placeholders[i] = "?"
		args[i] = v
		seqSet[v] = struct{}{}
	}
	q := `SELECT message_seq,device_id,flags,via,COALESCE(arrived_at,0),COALESCE(displayed_at,0),COALESCE(clicked_at,0),COALESCE(dismissed_at,0)
		FROM message_delivery WHERE message_seq IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := s.st.DB.Query(q, args...)
	var drows []DeliveryRow
	if err == nil {
		for rows.Next() {
			var r DeliveryRow
			if rows.Scan(&r.MessageSeq, &r.DeviceID, &r.Flags, &r.Via, &r.ArrivedAt, &r.DisplayedAt, &r.ClickedAt, &r.DismissedAt) == nil {
				drows = append(drows, r)
			}
		}
		rows.Close()
	}
	drows = s.stats.OverlayRows(drows, seqSet)
	posBySeq := make(map[int64]int, len(out))
	for i, m := range msgs {
		posBySeq[m.Seq] = i
	}
	for _, d := range drows {
		if i, ok := posBySeq[d.MessageSeq]; ok {
			if d.Flags&FlagArrived != 0 {
				out[i].ArrivedCount++
			}
			if d.Flags&FlagDisplayed != 0 {
				out[i].DisplayedCount++
			}
			if d.Flags&FlagClicked != 0 {
				out[i].ClickedCount++
			}
		}
	}
	return out
}

type pageQuery struct {
	Page     int
	PageSize int
	Limit    int
	Offset   int
}

func parsePageQuery(r *http.Request, defaultSize, maxSize int) pageQuery {
	q := r.URL.Query()
	size := security.ParseIntDefault(q.Get("page_size"), 0)
	if size <= 0 {
		size = security.ParseIntDefault(q.Get("limit"), 0)
	}
	if size <= 0 {
		size = defaultSize
	}
	if size > maxSize {
		size = maxSize
	}
	page := security.ParseIntDefault(q.Get("page"), 0)
	if page < 1 {
		off := security.ParseIntDefault(q.Get("offset"), 0)
		if off > 0 {
			page = off/size + 1
		} else {
			page = 1
		}
	}
	maxPage := int(^uint(0)>>1)/size - 1
	if page > maxPage {
		page = maxPage
	}
	return pageQuery{Page: page, PageSize: size, Limit: size, Offset: (page - 1) * size}
}

func (pq pageQuery) resp(items any, total int) map[string]any {
	return map[string]any{"items": items, "total": total, "page": pq.Page, "page_size": pq.PageSize}
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pq := parsePageQuery(r, 20, 100)
	limit, offset := pq.Limit, pq.Offset
	tag := strings.TrimSpace(q.Get("tag"))
	groupID := security.ParseIntDefault(q.Get("group_id"), 0)

	where := " WHERE 1=1"
	args := []any{}
	if tag != "" {
		where += " AND m.tag=?"
		args = append(args, tag)
	}
	if groupID > 0 {
		where += " AND EXISTS (SELECT 1 FROM message_groups mg WHERE mg.message_seq=m.seq AND mg.group_id=?)"
		args = append(args, groupID)
	}
	var total int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM messages m`+where, args...).Scan(&total)
	qargs := append(append([]any{}, args...), limit, offset)
	r2, err := s.st.DB.Query(`SELECT `+msgSelectCols+` FROM messages m LEFT JOIN api_keys k ON k.id=m.api_key_id`+where+` ORDER BY m.seq DESC LIMIT ? OFFSET ?`, qargs...)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "查询失败")
		return
	}
	msgs := s.scanMessages(r2)
	r2.Close()
	writeJSON(w, http.StatusOK, pq.resp(s.computeMsgCounts(msgs), total))
}

type DeviceDeliveryView struct {
	DeviceID    int64  `json:"device_id"`
	Name        string `json:"name"`
	GroupID     int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
	Enabled     bool   `json:"enabled"`
	Online      bool   `json:"online"`
	Via         int    `json:"via"`
	Flags       int    `json:"flags"`
	ArrivedAt   int64  `json:"arrived_at"`
	DisplayedAt int64  `json:"displayed_at"`
	ClickedAt   int64  `json:"clicked_at"`
	DismissedAt int64  `json:"dismissed_at"`
	LatencyMs   int64  `json:"latency_ms"`
}

func (s *Server) handleMessageDetail(w http.ResponseWriter, r *http.Request) {
	seq, err := strconv.ParseInt(r.PathValue("seq"), 10, 64)
	if err != nil || seq <= 0 {
		writeErr(w, http.StatusNotFound, "not_found", "消息不存在")
		return
	}
	m, ok := s.loadMessageBySeq(seq)
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "消息不存在")
		return
	}
	drows, err := s.st.DB.Query(`SELECT message_seq,device_id,flags,via,COALESCE(arrived_at,0),COALESCE(displayed_at,0),COALESCE(clicked_at,0),COALESCE(dismissed_at,0) FROM message_delivery WHERE message_seq=?`, seq)
	var dlist []DeliveryRow
	if err == nil {
		for drows.Next() {
			var d DeliveryRow
			if drows.Scan(&d.MessageSeq, &d.DeviceID, &d.Flags, &d.Via, &d.ArrivedAt, &d.DisplayedAt, &d.ClickedAt, &d.DismissedAt) == nil {
				dlist = append(dlist, d)
			}
		}
		drows.Close()
	}
	dlist = s.stats.OverlayRows(dlist, map[int64]struct{}{seq: {}})
	byDev := make(map[int64]DeliveryRow, len(dlist))
	for _, d := range dlist {
		if d.MessageSeq != seq {
			continue
		}
		byDev[d.DeviceID] = d
	}

	tset := s.messageTargetGroupSet(seq)
	devRows, err := s.st.DB.Query(`SELECT d.id,d.name,d.group_id,COALESCE(g.name,''),d.enabled FROM devices d LEFT JOIN device_groups g ON g.id=d.group_id ORDER BY d.id ASC`)
	var views []DeviceDeliveryView
	if err == nil {
		for devRows.Next() {
			var v DeviceDeliveryView
			var en int
			if devRows.Scan(&v.DeviceID, &v.Name, &v.GroupID, &v.GroupName, &en) == nil {
				_, inTarget := tset[v.GroupID]
				_, hasDelivery := byDev[v.DeviceID]
				if len(tset) > 0 && !inTarget && !hasDelivery {
					continue
				}
				v.Enabled = en == 1
				v.Online = s.hub.IsOnline(v.DeviceID)
				if d, ok := byDev[v.DeviceID]; ok {
					v.Via, v.Flags = d.Via, d.Flags
					v.ArrivedAt, v.DisplayedAt, v.ClickedAt, v.DismissedAt = d.ArrivedAt, d.DisplayedAt, d.ClickedAt, d.DismissedAt
					if v.ArrivedAt > m.CreatedAt {
						v.LatencyMs = v.ArrivedAt - m.CreatedAt
					}
				}
				views = append(views, v)
			}
		}
		devRows.Close()
	}
	if views == nil {
		views = []DeviceDeliveryView{}
	}
	sort.Slice(views, func(i, j int) bool { return views[i].DeviceID < views[j].DeviceID })
	_, targetNames := s.messageGroupMap([]int64{seq})
	returnedNames := targetNames[seq]
	if returnedNames == nil {
		returnedNames = []string{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": m, "devices": views, "total_devices": len(views), "target_groups": returnedNames})
}

func (s *Server) handleTestSend(w http.ResponseWriter, r *http.Request) {
	var in PublishInput
	if !decodeJSONBody(w, r, &in) {
		return
	}
	m, _, err := s.publish(0, in.GroupIDs, in, "")
	if err != nil {
		if errors.Is(err, errInvalidInput) {
			msg := strings.TrimPrefix(err.Error(), errInvalidInput.Error()+": ")
			writeErr(w, http.StatusBadRequest, "invalid_message", msg)
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal_error", "消息发送失败，请稍后重试")
		return
	}
	m.KeyLabel = "管理后台测试"
	_, names := s.messageGroupMap([]int64{m.Seq})
	tn := names[m.Seq]
	if tn == nil {
		tn = []string{}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id": m.ID, "seq": m.Seq, "status": "queued",
		"group_ids": mGroupIDsOf(in.GroupIDs), "target_groups": tn,
		"target_devices": s.targetDevicesCount(in.GroupIDs),
	})
}

func mGroupIDsOf(ids []int64) []int64 {
	if ids == nil {
		return []int64{}
	}
	return ids
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	var total int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM api_keys`).Scan(&total)
	rows, err := s.st.DB.Query(`SELECT id,prefix,label,enabled,rate_limit,burst,daily_limit,ip_allowlist,last_used_at,created_at FROM api_keys ORDER BY id DESC LIMIT ? OFFSET ?`, pq.Limit, pq.Offset)
	out := []APIKeyRecord{}
	if err == nil {
		for rows.Next() {
			var k APIKeyRecord
			var en int
			if rows.Scan(&k.ID, &k.Prefix, &k.Label, &en, &k.RateLimit, &k.Burst, &k.DailyLimit, &k.IPAllowlist, &k.LastUsedAt, &k.CreatedAt) == nil {
				k.Enabled = en == 1
				out = append(out, k)
			}
		}
		rows.Close()
	}
	s.attachKeyGroups(out)
	writeJSON(w, http.StatusOK, pq.resp(out, total))
}

func validateKeyParams(k *APIKeyRecord) error {
	k.Label = strings.TrimSpace(k.Label)
	if k.Label == "" {
		return fmt.Errorf("标签不能为空")
	}
	if utf8.RuneCountInString(k.Label) > 64 {
		return fmt.Errorf("标签不能超过 64 字符")
	}
	if k.RateLimit < 0 || k.RateLimit > 1000 || k.Burst < 0 || k.Burst > 10000 || k.DailyLimit < 0 || k.DailyLimit > 10000000 {
		return fmt.Errorf("限流参数超出合理范围（0 表示使用全局默认）")
	}
	if len(k.IPAllowlist) > 512 {
		return fmt.Errorf("IP 白名单过长")
	}
	if strings.TrimSpace(k.IPAllowlist) != "" {
		for _, item := range strings.Split(k.IPAllowlist, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				return fmt.Errorf("IP 白名单包含空项，应为逗号分隔的 IP 或 CIDR")
			}
			if strings.Contains(item, "/") {
				if _, _, err := net.ParseCIDR(item); err != nil {
					return fmt.Errorf("无效的 IP 白名单网段 %q，应为合法 IP 或 CIDR", item)
				}
			} else if net.ParseIP(item) == nil {
				return fmt.Errorf("无效的 IP 白名单地址 %q，应为合法 IP 或 CIDR", item)
			}
		}
	}
	return nil
}

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	var k APIKeyRecord
	if !decodeJSONBody(w, r, &k) {
		return
	}
	if err := validateKeyParams(&k); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_param", err.Error())
		return
	}
	groups, gerr := s.validateGroupIDs(k.GroupIDs)
	if gerr != nil {
		writeErr(w, http.StatusBadRequest, "invalid_group", gerr.Error())
		return
	}
	k.GroupIDs = groups
	full, prefix, hash := security.GenerateToken("sk_live")
	now := time.Now().UnixMilli()
	enabled := 1

	s.st.WriteMu.Lock()
	tx, txErr := s.st.DB.Begin()
	if txErr != nil {
		s.st.WriteMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "db_error", "创建失败")
		return
	}
	k.ID = s.st.NextID()
	_, err := tx.Exec(`INSERT INTO api_keys(id,prefix,secret_hash,label,enabled,rate_limit,burst,daily_limit,ip_allowlist,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		k.ID, prefix, hash, k.Label, enabled, k.RateLimit, k.Burst, k.DailyLimit, k.IPAllowlist, now)
	if err == nil {
		for _, gid := range groups {
			if _, err = tx.Exec(`INSERT INTO api_key_groups(api_key_id, group_id) VALUES(?,?)`, k.ID, gid); err != nil {
				break
			}
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	_ = tx.Rollback()
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "创建失败")
		return
	}
	k.Prefix, k.Enabled, k.CreatedAt = prefix, true, now
	s.st.Audit("api_key_create", reqIP(r), "创建 Key: "+k.Label+" ("+prefix+")")
	// 完整 token 仅在此返回一次
	writeJSON(w, http.StatusCreated, map[string]any{"key": k, "token": full})
}

func (s *Server) handleUpdateKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "Key 不存在")
		return
	}
	var body struct {
		Label       string  `json:"label"`
		Enabled     bool    `json:"enabled"`
		RateLimit   int     `json:"rate_limit"`
		Burst       int     `json:"burst"`
		DailyLimit  int     `json:"daily_limit"`
		IPAllowlist string  `json:"ip_allowlist"`
		GroupIDs    []int64 `json:"group_ids"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	rec := &APIKeyRecord{Label: body.Label, RateLimit: body.RateLimit, Burst: body.Burst, DailyLimit: body.DailyLimit, IPAllowlist: body.IPAllowlist}
	if err := validateKeyParams(rec); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_param", err.Error())
		return
	}
	var groups []int64
	if body.GroupIDs != nil {
		g, gerr := s.validateGroupIDs(body.GroupIDs)
		if gerr != nil {
			writeErr(w, http.StatusBadRequest, "invalid_group", gerr.Error())
			return
		}
		groups = g
	}
	en := 0
	if body.Enabled {
		en = 1
	}

	s.st.WriteMu.Lock()
	tx, txErr := s.st.DB.Begin()
	if txErr != nil {
		s.st.WriteMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "db_error", "更新失败")
		return
	}
	res, err := tx.Exec(`UPDATE api_keys SET label=?,enabled=?,rate_limit=?,burst=?,daily_limit=?,ip_allowlist=? WHERE id=?`,
		rec.Label, en, rec.RateLimit, rec.Burst, rec.DailyLimit, rec.IPAllowlist, id)
	if err == nil && groups != nil {
		_, err = tx.Exec(`DELETE FROM api_key_groups WHERE api_key_id=?`, id)
		for _, gid := range groups {
			if err != nil {
				break
			}
			_, err = tx.Exec(`INSERT INTO api_key_groups(api_key_id, group_id) VALUES(?,?)`, id, gid)
		}
	}
	if err == nil {
		err = tx.Commit()
	}
	_ = tx.Rollback()
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "更新失败")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "Key 不存在")
		return
	}
	if en == 0 {
		s.auth.mu.Lock()
		delete(s.auth.keyBuckets, id)
		s.auth.mu.Unlock()
	}
	s.st.Audit("api_key_update", reqIP(r), fmt.Sprintf("更新 Key #%d (%s, enabled=%v)", id, rec.Label, body.Enabled))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "Key 不存在")
		return
	}
	s.st.WriteMu.Lock()
	_, _ = s.st.DB.Exec(`DELETE FROM api_key_groups WHERE api_key_id=?`, id)
	_, err = s.st.DB.Exec(`DELETE FROM api_keys WHERE id=?`, id)
	s.st.WriteMu.Unlock()
	s.auth.mu.Lock()
	delete(s.auth.keyBuckets, id)
	s.auth.mu.Unlock()
	s.st.Audit("api_key_delete", reqIP(r), fmt.Sprintf("删除 Key #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	filterGroup := security.ParseIntDefault(r.URL.Query().Get("group_id"), 0)
	where := ` FROM devices d LEFT JOIN device_groups g ON g.id=d.group_id`
	var qargs []any
	if filterGroup > 0 {
		where += ` WHERE d.group_id=?`
		qargs = append(qargs, filterGroup)
	}
	var total int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*)`+where, qargs...).Scan(&total)
	query := `SELECT d.id,d.name,d.group_id,COALESCE(g.name,''),d.enabled,d.last_ack_seq,d.last_seen_at,d.created_at` +
		where + ` ORDER BY d.id ASC LIMIT ? OFFSET ?`
	qargs = append(qargs, pq.Limit, pq.Offset)
	rows, err := s.st.DB.Query(query, qargs...)
	out := []DeviceRecord{}
	if err == nil {
		for rows.Next() {
			var d DeviceRecord
			var en int
			if rows.Scan(&d.ID, &d.Name, &d.GroupID, &d.GroupName, &en, &d.LastAckSeq, &d.LastSeenAt, &d.CreatedAt) == nil {
				d.Enabled = en == 1
				d.Online = s.hub.IsOnline(d.ID)
				d.LastAckSeq = s.stats.DeviceLastAck(d.ID, d.LastAckSeq)
				_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM messages m WHERE m.seq > ?
					AND EXISTS (SELECT 1 FROM message_groups mg WHERE mg.message_seq=m.seq AND mg.group_id=?)`,
					d.LastAckSeq, d.GroupID).Scan(&d.Backlog)
				out = append(out, d)
			}
		}
		rows.Close()
	}
	resp := pq.resp(out, total)
	resp["latest_seq"] = s.stats.MaxSeq()
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleNewPairing(w http.ResponseWriter, r *http.Request) {
	base := s.publicBaseURL(r)
	if base == "" {
		writeErr(w, http.StatusBadRequest, "public_url_required", "未配置公网访问地址 public_url，且当前访问地址不是 IP/localhost 直连。为防止 Host 头污染，请先在「系统设置」中配置公网访问地址")
		return
	}
	code := s.auth.newPairCode()
	qrPayload := toJSON(map[string]string{"server": base, "code": code})
	s.st.Audit("pair_code_create", reqIP(r), "生成设备配对二维码")
	writeJSON(w, http.StatusCreated, map[string]any{
		"code":       code,
		"qr_payload": qrPayload,
		"server":     base,
		"expires_in": 300,
	})
}

func (s *Server) handleUpdateDevice(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "设备不存在")
		return
	}
	var body struct {
		Name    string `json:"name"`
		Enabled bool   `json:"enabled"`
		GroupID int64  `json:"group_id"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || len(name) > 128 {
		writeErr(w, http.StatusBadRequest, "invalid_name", "设备名称长度需为 1~128 字节")
		return
	}
	var curGroup int64
	if err := s.st.DB.QueryRow(`SELECT group_id FROM devices WHERE id=?`, id).Scan(&curGroup); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "设备不存在")
		return
	}
	newGroup := curGroup
	if body.GroupID > 0 {
		if !s.groupExists(body.GroupID) {
			writeErr(w, http.StatusBadRequest, "invalid_group", "目标分组不存在")
			return
		}
		newGroup = body.GroupID
	}
	en := 0
	if body.Enabled {
		en = 1
	}
	s.st.WriteMu.Lock()
	res, err := s.st.DB.Exec(`UPDATE devices SET name=?, enabled=?, group_id=? WHERE id=?`, name, en, newGroup, id)
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "更新失败")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "设备不存在")
		return
	}
	if en == 0 || newGroup != curGroup {
		s.hub.KickDevice(id) // 改组后断开旧 WS 连接，客户端重连后按新分组同步
	}
	s.st.Audit("device_update", reqIP(r), fmt.Sprintf("更新设备 #%d (%s, enabled=%v, group=%d)", id, name, body.Enabled, newGroup))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "设备不存在")
		return
	}
	s.st.WriteMu.Lock()
	_, err1 := s.st.DB.Exec(`DELETE FROM devices WHERE id=?`, id)
	_, err2 := s.st.DB.Exec(`DELETE FROM message_delivery WHERE device_id=?`, id)
	s.st.WriteMu.Unlock()
	if err1 != nil || err2 != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "解绑失败")
		return
	}
	s.hub.KickDevice(id)
	s.st.Audit("device_delete", reqIP(r), fmt.Sprintf("解绑设备 #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":        s.getSettings(),
		"public_url_now":  s.publicBaseURL(r),
		"listen":          s.cfg.Listen,
		"tls_enabled":     s.cfg.IsTLS(),
		"trusted_proxies": s.cfg.TrustedProxies,
	})
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	var cfg AppSettings
	if !decodeJSONBody(w, r, &cfg) {
		return
	}
	if err := s.updateSettings(cfg); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_settings", err.Error())
		return
	}
	s.st.Audit("settings_update", reqIP(r), "修改系统设置（心跳/限流/保留天数等）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": s.getSettings()})
}

func (s *Server) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	sess := r.Context().Value(ctxAdmin).(*AdminSession)
	curHash, _ := r.Context().Value(ctxSessionHash).(string)
	var body struct {
		OldPassword string `json:"old_password"`
		NewPassword string `json:"new_password"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	limitKey := "changepw:" + strconv.FormatInt(sess.UserID, 10)
	if !s.adminVerifyLimit.Allow(limitKey, 5, 5*time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "失败次数过多，请 5 分钟后再试")
		return
	}
	if len(body.NewPassword) < 12 || len(body.NewPassword) > 128 {
		writeErr(w, http.StatusBadRequest, "weak_password", "新密码长度需为 12~128 字节")
		return
	}
	var oldHash string
	err := s.st.DB.QueryRow(`SELECT password_hash FROM admin_users WHERE id=?`, sess.UserID).Scan(&oldHash)
	if err != nil {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "wrong_password", "当前密码不正确")
		return
	}
	ok, acquired := security.TryVerifyPassword(oldHash, body.OldPassword)
	if !acquired {
		s.writeArgonBusy(w)
		return
	}
	if !ok {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "wrong_password", "当前密码不正确")
		return
	}
	nh, err := security.HashPassword(body.NewPassword)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "hash_error", "密码加密失败")
		return
	}
	s.st.WriteMu.Lock()
	_, err = s.st.DB.Exec(`UPDATE admin_users SET password_hash=? WHERE id=?`, nh, sess.UserID)
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "更新密码失败")
		return
	}
	s.adminVerifyLimit.Reset(limitKey)
	// 改密后注销除当前会话以外的所有会话
	s.auth.removeOtherSessions(sess.UserID, curHash)
	s.st.Audit("password_change", reqIP(r), "管理员修改密码并注销其他会话")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTOTPStart(w http.ResponseWriter, r *http.Request) {
	sess := r.Context().Value(ctxAdmin).(*AdminSession)
	sessHash := r.Context().Value(ctxSessionHash).(string)
	var body struct {
		Password string `json:"password"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	limitKey := "totpstart:" + strconv.FormatInt(sess.UserID, 10)
	if !s.adminVerifyLimit.Allow(limitKey, 5, 5*time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "失败次数过多，请 5 分钟后再试")
		return
	}
	var hash string
	if err := s.st.DB.QueryRow(`SELECT password_hash FROM admin_users WHERE id=?`, sess.UserID).Scan(&hash); err != nil {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "wrong_password", "当前密码不正确")
		return
	}
	ok, acquired := security.TryVerifyPassword(hash, body.Password)
	if !acquired {
		s.writeArgonBusy(w)
		return
	}
	if !ok {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "wrong_password", "当前密码不正确")
		return
	}
	s.adminVerifyLimit.Reset(limitKey)

	secret := security.GenerateTOTPSecret()
	s.auth.mu.Lock()
	s.auth.totpPending[sessHash] = secret
	s.auth.mu.Unlock()
	uri := fmt.Sprintf("otpauth://totp/PushPlatform:%s?secret=%s&issuer=PushPlatform&algorithm=SHA1&digits=6&period=30",
		url.PathEscape(sess.Username), secret)
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "uri": uri})
}

func (s *Server) handleTOTPEnable(w http.ResponseWriter, r *http.Request) {
	sessHash := r.Context().Value(ctxSessionHash).(string)
	sess := r.Context().Value(ctxAdmin).(*AdminSession)
	limitKey := "totpenable:" + strconv.FormatInt(sess.UserID, 10)
	if !s.adminVerifyLimit.Allow(limitKey, 5, 5*time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "失败次数过多，请 5 分钟后再试")
		return
	}
	var body struct {
		Code string `json:"code"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	s.auth.mu.Lock()
	secret := s.auth.totpPending[sessHash]
	s.auth.mu.Unlock()
	step, ok := security.VerifyTOTPStep(secret, body.Code, time.Now())
	if secret == "" || !ok {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusBadRequest, "invalid_totp", "验证码不正确，请确认验证器已绑定该密钥")
		return
	}
	s.st.WriteMu.Lock()
	_, err := s.st.DB.Exec(`UPDATE admin_users SET totp_secret=?, last_totp_step=? WHERE id=?`, secret, step, sess.UserID)
	s.st.WriteMu.Unlock()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "保存失败")
		return
	}
	s.adminVerifyLimit.Reset(limitKey)
	s.auth.mu.Lock()
	delete(s.auth.totpPending, sessHash)
	s.auth.mu.Unlock()
	s.st.Audit("totp_enable", reqIP(r), "开启两步验证")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTOTPDisable(w http.ResponseWriter, r *http.Request) {
	sess := r.Context().Value(ctxAdmin).(*AdminSession)
	limitKey := "totpdisable:" + strconv.FormatInt(sess.UserID, 10)
	if !s.adminVerifyLimit.Allow(limitKey, 5, 5*time.Minute, 5*time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "rate_limited", "失败次数过多，请 5 分钟后再试")
		return
	}
	var body struct {
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	var hash, totp string
	err := s.st.DB.QueryRow(`SELECT password_hash,totp_secret FROM admin_users WHERE id=?`, sess.UserID).Scan(&hash, &totp)
	if err != nil {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "verify_failed", "密码或两步验证码不正确")
		return
	}
	pwOK, acquired := security.TryVerifyPassword(hash, body.Password)
	if !acquired {
		s.writeArgonBusy(w)
		return
	}
	if !pwOK {
		s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
		writeErr(w, http.StatusForbidden, "verify_failed", "密码或两步验证码不正确")
		return
	}
	s.st.WriteMu.Lock()
	if totp != "" {
		step, totpOK := security.VerifyTOTPStep(totp, body.Code, time.Now())
		var n int64
		if totpOK {
			res, uerr := s.st.DB.Exec(`UPDATE admin_users SET totp_secret='', last_totp_step=? WHERE id=? AND last_totp_step < ?`, step, sess.UserID, step)
			if uerr == nil {
				n, _ = res.RowsAffected()
			}
		}
		if n != 1 {
			s.st.WriteMu.Unlock()
			s.adminVerifyLimit.RecordFail(limitKey, 5, 5*time.Minute, 5*time.Minute)
			writeErr(w, http.StatusForbidden, "verify_failed", "两步验证码不正确或已被使用")
			return
		}
	} else {
		_, _ = s.st.DB.Exec(`UPDATE admin_users SET totp_secret='' WHERE id=?`, sess.UserID)
	}
	s.st.WriteMu.Unlock()
	s.adminVerifyLimit.Reset(limitKey)
	s.st.Audit("totp_disable", reqIP(r), "关闭两步验证")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleRevokeAllSessions(w http.ResponseWriter, r *http.Request) {
	s.st.Audit("sessions_revoke_all", reqIP(r), "管理员注销全部管理会话")
	s.auth.clearAllSessions()
	setAdminCookie(w, r, "", -1)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCertInfo(w http.ResponseWriter, r *http.Request) {
	if s.certReloader == nil {
		writeJSON(w, http.StatusOK, CertInfo{Enabled: false})
		return
	}
	writeJSON(w, http.StatusOK, s.certReloader.Info())
}

func (s *Server) handleCertReload(w http.ResponseWriter, r *http.Request) {
	if s.certReloader == nil {
		writeErr(w, http.StatusBadRequest, "not_tls", "当前非独立 SSL 模式，证书由 Nginx 管理")
		return
	}
	if err := s.certReloader.Reload(); err != nil {
		writeErr(w, http.StatusBadRequest, "reload_failed", err.Error())
		return
	}
	s.st.Audit("cert_reload", reqIP(r), "手动重载 SSL 证书成功")
	writeJSON(w, http.StatusOK, s.certReloader.Info())
}

func (s *Server) handleAuditList(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	total := s.st.CountAudit()
	writeJSON(w, http.StatusOK, pq.resp(s.st.ListAuditPage(pq.Limit, pq.Offset), total))
}

func toJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
