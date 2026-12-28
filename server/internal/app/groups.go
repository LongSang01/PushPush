package app

import (
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxGroupsCount = 200

var errGroupDB = errors.New("group database error")

func (s *Server) defaultGroupID() int64 {
	var id int64
	if err := s.st.DB.QueryRow(`SELECT id FROM device_groups WHERE is_default=1 ORDER BY id LIMIT 1`).Scan(&id); err != nil {
		return 0
	}
	return id
}

func (s *Server) groupExists(id int64) bool {
	var one int
	return s.st.DB.QueryRow(`SELECT 1 FROM device_groups WHERE id=?`, id).Scan(&one) == nil
}

// validateGroupIDs 校验目标分组非空、去重且全部存在，杜绝空分组回退成全员广播。
func (s *Server) validateGroupIDs(ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, errors.New("必须至少选择一个目标分组")
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, errors.New("分组 ID 无效")
		}
		if _, ok := seen[id]; ok {
			continue
		}
		var one int
		err := s.st.DB.QueryRow(`SELECT 1 FROM device_groups WHERE id=?`, id).Scan(&one)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("分组 #%d 不存在", id)
			}
			return nil, fmt.Errorf("%w: %v", errGroupDB, err)
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil, errors.New("必须至少选择一个目标分组")
	}
	return out, nil
}

func (s *Server) messageTargetGroupSet(seq int64) map[int64]struct{} {
	out := make(map[int64]struct{})
	rows, err := s.st.DB.Query(`SELECT group_id FROM message_groups WHERE message_seq=?`, seq)
	if err == nil {
		for rows.Next() {
			var gid int64
			if rows.Scan(&gid) == nil {
				out[gid] = struct{}{}
			}
		}
		rows.Close()
	}
	return out
}

func (s *Server) messageTargetsGroup(seq, groupID int64) bool {
	var one int
	return s.st.DB.QueryRow(`SELECT 1 FROM message_groups WHERE message_seq=? AND group_id=?`, seq, groupID).Scan(&one) == nil
}

func (s *Server) messageSeqsForGroup(seqs []int64, groupID int64) map[int64]bool {
	out := make(map[int64]bool)
	seen := make(map[int64]bool, len(seqs))
	uniq := make([]int64, 0, len(seqs))
	for _, seq := range seqs {
		if seq <= 0 || seen[seq] {
			continue
		}
		seen[seq] = true
		uniq = append(uniq, seq)
	}
	for start := 0; start < len(uniq); start += 300 {
		part := uniq[start:min(start+300, len(uniq))]
		ph := make([]string, len(part))
		args := make([]any, 0, len(part)+1)
		args = append(args, groupID)
		for i, seq := range part {
			ph[i] = "?"
			args = append(args, seq)
		}
		rows, err := s.st.DB.Query(`SELECT message_seq FROM message_groups WHERE group_id=? AND message_seq IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var ms int64
			if rows.Scan(&ms) == nil {
				out[ms] = true
			}
		}
		rows.Close()
	}
	return out
}

func (s *Server) targetDevicesCount(groupIDs []int64) int64 {
	clean, err := s.validateGroupIDs(groupIDs)
	if err != nil {
		return 0
	}
	ph := make([]string, len(clean))
	args := make([]any, len(clean))
	for i, g := range clean {
		ph[i] = "?"
		args[i] = g
	}
	var n int64
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM devices WHERE enabled=1 AND group_id IN (`+strings.Join(ph, ",")+`)`, args...).Scan(&n)
	return n
}

func (s *Server) attachKeyGroups(keys []APIKeyRecord) {
	for i := range keys {
		keys[i].GroupIDs = []int64{}
	}
	if len(keys) == 0 {
		return
	}
	byID := make(map[int64]int, len(keys))
	ph := make([]string, len(keys))
	args := make([]any, len(keys))
	for i, k := range keys {
		byID[k.ID] = i
		ph[i] = "?"
		args[i] = k.ID
	}
	rows, err := s.st.DB.Query(`SELECT api_key_id, group_id FROM api_key_groups WHERE api_key_id IN (`+strings.Join(ph, ",")+`) ORDER BY group_id`, args...)
	if err == nil {
		for rows.Next() {
			var kid, gid int64
			if rows.Scan(&kid, &gid) == nil {
				if i, ok := byID[kid]; ok {
					keys[i].GroupIDs = append(keys[i].GroupIDs, gid)
				}
			}
		}
		rows.Close()
	}
}

// messageGroupMap 返回每个消息 seq 的目标分组 ID 列表与分组名称列表。
func (s *Server) messageGroupMap(seqs []int64) (map[int64][]int64, map[int64][]string) {
	idMap := make(map[int64][]int64, len(seqs))
	nameMap := make(map[int64][]string, len(seqs))
	if len(seqs) == 0 {
		return idMap, nameMap
	}
	ph := make([]string, len(seqs))
	args := make([]any, len(seqs))
	for i, seq := range seqs {
		ph[i] = "?"
		args[i] = seq
	}
	rows, err := s.st.DB.Query(`SELECT mg.message_seq, mg.group_id, COALESCE(g.name,'已删除分组')
		FROM message_groups mg LEFT JOIN device_groups g ON g.id=mg.group_id
		WHERE mg.message_seq IN (`+strings.Join(ph, ",")+`) ORDER BY mg.group_id`, args...)
	if err == nil {
		for rows.Next() {
			var seq, gid int64
			var name string
			if rows.Scan(&seq, &gid, &name) == nil {
				idMap[seq] = append(idMap[seq], gid)
				nameMap[seq] = append(nameMap[seq], name)
			}
		}
		rows.Close()
	}
	return idMap, nameMap
}

func validGroupName(name string) bool {
	return utf8.ValidString(name) && len(name) >= 1 && len(name) <= 64 && utf8.RuneCountInString(name) <= 32
}

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	var total int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM device_groups`).Scan(&total)
	rows, err := s.st.DB.Query(`SELECT id, name, is_default, created_at FROM device_groups ORDER BY is_default DESC, id ASC LIMIT ? OFFSET ?`, pq.Limit, pq.Offset)
	groups := []DeviceGroup{}
	if err == nil {
		for rows.Next() {
			var g DeviceGroup
			var def int
			if rows.Scan(&g.ID, &g.Name, &def, &g.CreatedAt) == nil {
				g.IsDefault = def == 1
				groups = append(groups, g)
			}
		}
		rows.Close()
	}
	counts := make(map[int64]int64)
	online := make(map[int64]int64)
	devRows, err := s.st.DB.Query(`SELECT id, group_id FROM devices`)
	if err == nil {
		for devRows.Next() {
			var did, gid int64
			if devRows.Scan(&did, &gid) == nil {
				counts[gid]++
				if s.hub.IsOnline(did) {
					online[gid]++
				}
			}
		}
		devRows.Close()
	}
	keyCounts := make(map[int64]int64)
	kRows, err := s.st.DB.Query(`SELECT group_id, COUNT(DISTINCT api_key_id) FROM api_key_groups GROUP BY group_id`)
	if err == nil {
		for kRows.Next() {
			var gid, n int64
			if kRows.Scan(&gid, &n) == nil {
				keyCounts[gid] = n
			}
		}
		kRows.Close()
	}
	for i := range groups {
		gid := groups[i].ID
		groups[i].DeviceCount = counts[gid]
		groups[i].OnlineCount = online[gid]
		groups[i].KeyCount = keyCounts[gid]
	}
	writeJSON(w, http.StatusOK, pq.resp(groups, total))
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if !validGroupName(name) {
		writeErr(w, http.StatusBadRequest, "invalid_name", "分组名称需为 1~32 个字符（且不超过 64 字节）")
		return
	}
	var cnt int
	_ = s.st.DB.QueryRow(`SELECT COUNT(*) FROM device_groups`).Scan(&cnt)
	if cnt >= maxGroupsCount {
		writeErr(w, http.StatusBadRequest, "too_many_groups", "分组数量已达上限（200）")
		return
	}
	now := time.Now().UnixMilli()
	id := s.st.NextID()
	s.st.WriteMu.Lock()
	_, err := s.st.DB.Exec(`INSERT INTO device_groups(id, name, is_default, created_at) VALUES(?, ?, 0, ?)`, id, name, now)
	s.st.WriteMu.Unlock()
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeErr(w, http.StatusConflict, "group_exists", "分组名称已存在")
		} else {
			writeErr(w, http.StatusInternalServerError, "db_error", "创建分组失败")
		}
		return
	}
	s.st.Audit("group_create", reqIP(r), fmt.Sprintf("创建分组 #%d (%s)", id, name))
	s.sse.Broadcast("device", map[string]any{"event": "group"})
	writeJSON(w, http.StatusCreated, map[string]any{"id": id, "name": name, "is_default": false, "created_at": now})
}

func (s *Server) handleUpdateGroup(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found", "分组不存在")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	name := strings.TrimSpace(body.Name)
	if !validGroupName(name) {
		writeErr(w, http.StatusBadRequest, "invalid_name", "分组名称需为 1~32 个字符（且不超过 64 字节）")
		return
	}
	s.st.WriteMu.Lock()
	res, err := s.st.DB.Exec(`UPDATE device_groups SET name=? WHERE id=?`, name, id)
	s.st.WriteMu.Unlock()
	if err != nil {
		if isUniqueConstraintErr(err) {
			writeErr(w, http.StatusConflict, "group_exists", "分组名称已存在")
		} else {
			writeErr(w, http.StatusInternalServerError, "db_error", "更新分组失败")
		}
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeErr(w, http.StatusNotFound, "not_found", "分组不存在")
		return
	}
	s.st.Audit("group_rename", reqIP(r), fmt.Sprintf("重命名分组 #%d 为 %s", id, name))
	s.sse.Broadcast("device", map[string]any{"event": "group"})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found", "分组不存在")
		return
	}
	var body struct {
		MoveToGroupID int64 `json:"move_to_group_id"`
	}
	if !decodeJSONBody(w, r, &body) {
		return
	}
	var isDef int
	if err := s.st.DB.QueryRow(`SELECT is_default FROM device_groups WHERE id=?`, id).Scan(&isDef); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "not_found", "分组不存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "db_error", "查询分组失败")
		return
	}
	if isDef == 1 {
		writeErr(w, http.StatusBadRequest, "default_group", "默认分组不可删除")
		return
	}
	moveTo := body.MoveToGroupID
	if moveTo == 0 {
		moveTo = s.defaultGroupID()
	}
	if moveTo == id || !s.groupExists(moveTo) {
		writeErr(w, http.StatusBadRequest, "invalid_move_target", "目标迁移分组无效")
		return
	}

	s.st.WriteMu.Lock()
	tx, err := s.st.DB.Begin()
	if err != nil {
		s.st.WriteMu.Unlock()
		writeErr(w, http.StatusInternalServerError, "db_error", "删除分组失败")
		return
	}
	locked := true
	defer func() {
		_ = tx.Rollback()
		if locked {
			s.st.WriteMu.Unlock()
		}
	}()

	var movedDevIDs []int64
	devRows, err := tx.Query(`SELECT id FROM devices WHERE group_id=?`, id)
	if err == nil {
		for devRows.Next() {
			var did int64
			if devRows.Scan(&did) == nil {
				movedDevIDs = append(movedDevIDs, did)
			}
		}
		devRows.Close()
	}

	// 检查是否有 Key 仅绑定了待删除分组（删后会变成 0 分组，禁止产生孤儿 Key）
	var orphanLabel string
	err = tx.QueryRow(`SELECT k.label FROM api_keys k
		WHERE EXISTS (SELECT 1 FROM api_key_groups a WHERE a.api_key_id=k.id AND a.group_id=?)
		AND (SELECT COUNT(*) FROM api_key_groups b WHERE b.api_key_id=k.id) = 1 LIMIT 1`, id).Scan(&orphanLabel)
	if err == nil {
		writeErr(w, http.StatusConflict, "key_only_group", fmt.Sprintf("API Key「%s」仅绑定了此分组，请先为它添加其它分组后再删除", orphanLabel))
		return
	}
	if _, err := tx.Exec(`UPDATE devices SET group_id=? WHERE group_id=?`, moveTo, id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "迁移设备分组失败")
		return
	}
	_, _ = tx.Exec(`DELETE FROM api_key_groups WHERE group_id=?`, id)
	_, _ = tx.Exec(`DELETE FROM message_groups WHERE group_id=?`, id)
	if _, err := tx.Exec(`DELETE FROM device_groups WHERE id=?`, id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "删除分组失败")
		return
	}
	if err := tx.Commit(); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "提交分组删除失败")
		return
	}
	s.st.WriteMu.Unlock()
	locked = false // Audit 内部会再次获取 WriteMu，必须先释放
	for _, did := range movedDevIDs {
		s.hub.KickDevice(did) // 迁移分组后断开旧 WS，客户端重连时按新分组鉴权同步
	}
	s.st.Audit("group_delete", reqIP(r), fmt.Sprintf("删除分组 #%d，组内设备已移至 #%d", id, moveTo))
	s.sse.Broadcast("device", map[string]any{"event": "group"})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
