package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"pushpush/internal/pull"
	"pushpush/internal/security"
	"pushpush/internal/store"
)

func decodePullBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeErr(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type 必须为 application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256<<10) // YAML 模板上限 128KB，留出 JSON 转义余量
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_json", "请求 JSON 格式错误、包含非整型数值或超出 256KB 大小限制")
		return false
	}
	return true
}

func pathInt64(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, http.StatusNotFound, "not_found", "资源不存在")
		return 0, false
	}
	return id, true
}

// ---------- 拉取限流分组 ----------

type pullRateGroupView struct {
	*store.PullRateGroup
	UsedHour    int   `json:"used_hour"`
	EffectiveCD int64 `json:"effective_cooldown_until"`
	TaskCount   int   `json:"task_count"`
}

func (s *Server) buildPullRateGroupViews() []*pullRateGroupView {
	groups, err := s.st.ListPullRateGroups()
	if err != nil {
		return []*pullRateGroupView{}
	}
	counts := map[int64]int{}
	rows, err := s.st.DB.Query(`SELECT rate_group_id, COUNT(*) FROM pull_tasks GROUP BY rate_group_id`)
	if err == nil {
		for rows.Next() {
			var gid int64
			var n int
			if rows.Scan(&gid, &n) == nil {
				counts[gid] = n
			}
		}
		rows.Close()
	}
	out := make([]*pullRateGroupView, 0, len(groups))
	for _, g := range groups {
		used, cd := s.pull.GroupUsage(g)
		if cd <= 0 {
			cd = g.CooldownUntil
		}
		if cd < time.Now().UnixMilli() {
			cd = 0
		}
		out = append(out, &pullRateGroupView{
			PullRateGroup: g, UsedHour: used, EffectiveCD: cd, TaskCount: counts[g.ID],
		})
	}
	return out
}

func (s *Server) handlePullListGroups(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	all := s.buildPullRateGroupViews()
	total := len(all)
	start := min(pq.Offset, total)
	end := min(start+pq.Limit, total)
	writeJSON(w, http.StatusOK, pq.resp(all[start:end], total))
}

type pullGroupBody struct {
	Name        string `json:"name"`
	PerMinute   int    `json:"per_minute"`
	PerHour     int    `json:"per_hour"`
	Concurrency int    `json:"concurrency"`
}

func (s *Server) handlePullCreateGroup(w http.ResponseWriter, r *http.Request) {
	var body pullGroupBody
	if !decodePullBody(w, r, &body) {
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(body.Name)) > 32 || strings.TrimSpace(body.Name) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_name", "拉取分组名称需为 1~32 个字符")
		return
	}
	if body.PerMinute < 0 || body.PerMinute > 10000 || body.PerHour < 0 || body.PerHour > 1000000 || body.Concurrency < 0 || body.Concurrency > 16 {
		writeErr(w, http.StatusBadRequest, "invalid_rate", "每分钟上限 0~10000（0 不限），每小时上限 0~1000000（0 不限），并发数 1~16")
		return
	}
	g := &store.PullRateGroup{Name: body.Name, PerMinute: body.PerMinute, PerHour: body.PerHour, Concurrency: body.Concurrency}
	if err := s.st.CreatePullRateGroup(g); err != nil {
		if isUniqueConstraintErr(err) {
			writeErr(w, http.StatusConflict, "group_exists", "拉取分组名称已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "db_error", "创建拉取分组失败")
		return
	}
	s.st.Audit("pull_group_create", reqIP(r), fmt.Sprintf("创建拉取分组 #%d (%s): rpm=%d rph=%d", g.ID, g.Name, g.PerMinute, g.PerHour))
	writeJSON(w, http.StatusCreated, g)
}

func (s *Server) handlePullUpdateGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	old, err := s.st.GetPullRateGroup(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "拉取分组不存在")
		return
	}
	var body pullGroupBody
	if !decodePullBody(w, r, &body) {
		return
	}
	if utf8.RuneCountInString(strings.TrimSpace(body.Name)) > 32 || strings.TrimSpace(body.Name) == "" {
		writeErr(w, http.StatusBadRequest, "invalid_name", "拉取分组名称需为 1~32 个字符")
		return
	}
	if body.PerMinute < 0 || body.PerMinute > 10000 || body.PerHour < 0 || body.PerHour > 1000000 || body.Concurrency < 0 || body.Concurrency > 16 {
		writeErr(w, http.StatusBadRequest, "invalid_rate", "每分钟上限 0~10000（0 不限），每小时上限 0~1000000（0 不限），并发数 1~16")
		return
	}
	g := &store.PullRateGroup{
		ID: id, Name: body.Name, PerMinute: body.PerMinute, PerHour: body.PerHour,
		Concurrency: body.Concurrency, CooldownUntil: old.CooldownUntil,
	}
	if err := s.st.UpdatePullRateGroup(g); err != nil {
		if isUniqueConstraintErr(err) {
			writeErr(w, http.StatusConflict, "group_exists", "拉取分组名称已存在")
			return
		}
		writeErr(w, http.StatusInternalServerError, "db_error", "更新拉取分组失败")
		return
	}
	s.st.Audit("pull_group_update", reqIP(r), fmt.Sprintf("更新拉取分组 #%d (%s): rpm=%d rph=%d", id, g.Name, g.PerMinute, g.PerHour))
	writeJSON(w, http.StatusOK, g)
}

func (s *Server) handlePullClearGroupCooldown(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	if _, err := s.st.GetPullRateGroup(id); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "拉取分组不存在")
		return
	}
	_ = s.st.SetPullGroupCooldown(id, 0)
	s.pull.ClearGroupCooldown(id)
	s.st.Audit("pull_group_cooldown_clear", reqIP(r), fmt.Sprintf("手动清除拉取分组 #%d 冷却", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePullDeleteGroup(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	if err := s.st.DeletePullRateGroup(id); err != nil {
		writeErr(w, http.StatusBadRequest, "group_in_use", err.Error())
		return
	}
	s.st.Audit("pull_group_delete", reqIP(r), fmt.Sprintf("删除拉取分组 #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- 源模板 ----------

var (
	pullParamRefRe = regexp.MustCompile(`params\.([A-Za-z_][A-Za-z0-9_]*)`)
	pullYAMLLitRe  = regexp.MustCompile(`^(?:script|code):\s*[|>][+-]?\s*(?:#.*)?$`)
)

// stripYAMLLiteralBlocks 去掉 script: | / code: | 等块标量内的脚本正文，避免把脚本内部变量当参数提示。
func stripYAMLLiteralBlocks(raw string) string {
	lines := strings.Split(raw, "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	blockIndent := 0
	for _, ln := range lines {
		indent := len(ln) - len(strings.TrimLeft(ln, " "))
		trimmed := strings.TrimSpace(ln)
		if inBlock {
			if trimmed == "" || indent > blockIndent {
				continue
			}
			inBlock = false
		}
		if pullYAMLLitRe.MatchString(trimmed) {
			inBlock = true
			blockIndent = indent
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

type pullSourceView struct {
	*store.PullSource
	ParamsHint   []string `json:"params_hint"`
	TemplateName string   `json:"template_name"`
}

func makePullSourceView(src *store.PullSource) *pullSourceView {
	hint := []string{}
	seen := map[string]bool{}
	for _, idx := range pullParamRefRe.FindAllStringSubmatchIndex(stripYAMLLiteralBlocks(src.YAML), -1) {
		// 忽略 JS 代码里的 ctx.params.foo 等对象属性访问，只统计独立的 params.foo 参数声明
		if idx[0] > 0 {
			prev := src.YAML[idx[0]-1]
			if prev == '.' || prev == '_' || (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
				continue
			}
		}
		name := src.YAML[idx[2]:idx[3]]
		if !seen[name] {
			seen[name] = true
			hint = append(hint, name)
		}
	}
	name := src.Name
	if t, err := pull.ParseTemplate(src.YAML); err == nil && name == "" {
		name = t.Name
	}
	return &pullSourceView{PullSource: src, ParamsHint: hint, TemplateName: name}
}

func (s *Server) handlePullListSources(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	total, err := s.st.CountPullSources()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取源模板失败")
		return
	}
	sources, err := s.st.ListPullSourcesPage(pq.Limit, pq.Offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取源模板失败")
		return
	}
	out := make([]*pullSourceView, 0, len(sources))
	for _, src := range sources {
		out = append(out, makePullSourceView(src))
	}
	writeJSON(w, http.StatusOK, pq.resp(out, total))
}

func (s *Server) handlePullCreateSource(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
		YAML string `json:"yaml"`
	}
	if !decodePullBody(w, r, &body) {
		return
	}
	t, err := pull.ParseTemplate(body.YAML)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_template", err.Error())
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = t.Name
	}
	if utf8.RuneCountInString(name) > 64 {
		writeErr(w, http.StatusBadRequest, "invalid_name", "源模板名称不能超过 64 字符")
		return
	}
	src := &store.PullSource{Slug: "custom_" + security.RandomHex(6), Name: name, YAML: strings.TrimSpace(body.YAML)}
	if err := s.st.CreatePullSource(src); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "创建源模板失败")
		return
	}
	s.st.Audit("pull_source_create", reqIP(r), fmt.Sprintf("创建拉取源模板 #%d (%s)", src.ID, src.Name))
	writeJSON(w, http.StatusCreated, makePullSourceView(src))
}

func (s *Server) handlePullUpdateSource(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	existing, err := s.st.GetPullSource(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "源模板不存在")
		return
	}
	if existing.IsBuiltin {
		writeErr(w, http.StatusBadRequest, "builtin_readonly", "内置源模板不可直接修改，请点击「另存为副本」后编辑")
		return
	}
	var body struct {
		Name string `json:"name"`
		YAML string `json:"yaml"`
	}
	if !decodePullBody(w, r, &body) {
		return
	}
	t, err := pull.ParseTemplate(body.YAML)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_template", err.Error())
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = t.Name
	}
	if utf8.RuneCountInString(name) > 64 {
		writeErr(w, http.StatusBadRequest, "invalid_name", "源模板名称不能超过 64 字符")
		return
	}
	src := &store.PullSource{ID: id, Name: name, YAML: strings.TrimSpace(body.YAML)}
	if err := s.st.UpdatePullSource(src); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "更新源模板失败")
		return
	}
	s.st.Audit("pull_source_update", reqIP(r), fmt.Sprintf("更新拉取源模板 #%d (%s)", id, src.Name))
	src.Slug = existing.Slug
	src.CreatedAt = existing.CreatedAt
	src.IsBuiltin = false
	writeJSON(w, http.StatusOK, makePullSourceView(src))
}

func (s *Server) handlePullDeleteSource(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	if err := s.st.DeletePullSource(id); err != nil {
		writeErr(w, http.StatusBadRequest, "source_delete_failed", err.Error())
		return
	}
	s.st.Audit("pull_source_delete", reqIP(r), fmt.Sprintf("删除拉取源模板 #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- 订阅任务 ----------

type pullTaskView struct {
	*store.PullTask
	HasToken   bool              `json:"has_token"`
	GroupIDs   []int64           `json:"group_ids"`
	Params     map[string]string `json:"params"`
	SourceName string            `json:"source_name"`
	Running    bool              `json:"running"`
}

func (s *Server) makePullTaskView(t *store.PullTask, sourceNames map[int64]string) *pullTaskView {
	ids := []int64{}
	_ = json.Unmarshal([]byte(t.GroupIDsJSON), &ids)
	params := map[string]string{}
	_ = json.Unmarshal([]byte(t.ParamsJSON), &params)
	return &pullTaskView{
		PullTask:   t,
		HasToken:   t.AuthToken != "",
		GroupIDs:   ids,
		Params:     params,
		SourceName: sourceNames[t.SourceID],
		Running:    s.pull.IsRunning(t.ID),
	}
}

func (s *Server) sourceNameMap() map[int64]string {
	m := map[int64]string{}
	if sources, err := s.st.ListPullSources(); err == nil {
		for _, src := range sources {
			m[src.ID] = src.Name
		}
	}
	return m
}

func (s *Server) handlePullListTasks(w http.ResponseWriter, r *http.Request) {
	pq := parsePageQuery(r, 20, 500)
	total, err := s.st.CountPullTasks()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取订阅任务失败")
		return
	}
	tasks, err := s.st.ListPullTasksPage(pq.Limit, pq.Offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取订阅任务失败")
		return
	}
	names := s.sourceNameMap()
	out := make([]*pullTaskView, 0, len(tasks))
	for _, t := range tasks {
		out = append(out, s.makePullTaskView(t, names))
	}
	writeJSON(w, http.StatusOK, pq.resp(out, total))
}

type pullTaskBody struct {
	SourceID         int64          `json:"source_id"`
	Name             string         `json:"name"`
	Params           map[string]any `json:"params"`
	AuthToken        string         `json:"auth_token"`
	ClearToken       bool           `json:"clear_token"`
	Cron             string         `json:"cron"`
	Timezone         string         `json:"timezone"`
	RateGroupID      int64          `json:"rate_group_id"`
	GroupIDs         []int64        `json:"group_ids"`
	NotifyOnFirstRun bool           `json:"notify_on_first_run"`
	Enabled          *bool          `json:"enabled"`
}

var pullParamKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (s *Server) buildPullTaskFromBody(body *pullTaskBody, existing *store.PullTask) (*store.PullTask, error) {
	src, err := s.st.GetPullSource(body.SourceID)
	if err != nil {
		return nil, errors.New("所选源模板不存在")
	}
	t, err := pull.ParseTemplate(src.YAML)
	if err != nil {
		return nil, fmt.Errorf("源模板 YAML 无效: %w", err)
	}
	paramsJSON, strParams, err := pull.ParamsFromAny(body.Params)
	if err != nil {
		return nil, err
	}
	if len(strParams) > 32 {
		return nil, errors.New("模板参数数量不能超过 32 个")
	}
	for k, v := range strParams {
		if !pullParamKeyRe.MatchString(k) {
			return nil, fmt.Errorf("参数名 %q 不合法（仅限字母、数字、下划线）", k)
		}
		if len(v) > 2048 {
			return nil, fmt.Errorf("参数 %s 的值过长（上限 2048 字节）", k)
		}
	}

	cronExpr := strings.Join(strings.Fields(strings.TrimSpace(body.Cron)), " ")
	if cronExpr == "" {
		cronExpr = "0 9 * * *"
	}
	tz := strings.TrimSpace(body.Timezone)
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	if _, _, _, err := pull.ValidateSchedule(cronExpr, tz); err != nil {
		return nil, err
	}
	nextRun, err := pull.NextRunMillis(cronExpr, tz)
	if err != nil {
		return nil, err
	}

	cleanGroups, err := s.validateGroupIDs(body.GroupIDs)
	if err != nil {
		return nil, err
	}
	gidsJSON, _ := json.Marshal(cleanGroups)

	rateGroupID := body.RateGroupID
	if rateGroupID <= 0 {
		rg, err := s.pull.EnsureTemplateGroup(t)
		if err != nil {
			return nil, err
		}
		rateGroupID = rg.ID
	} else if _, err := s.st.GetPullRateGroup(rateGroupID); err != nil {
		return nil, errors.New("所选拉取限流分组不存在")
	}

	name := strings.TrimSpace(body.Name)
	if name == "" {
		return nil, errors.New("订阅任务名称不能为空")
	}
	if utf8.RuneCountInString(name) > 64 || len(name) > 200 {
		return nil, errors.New("订阅任务名称过长（最多 64 字符）")
	}

	token := strings.TrimSpace(body.AuthToken)
	if len(token) > 512 {
		return nil, errors.New("auth_token 长度不能超过 512 字符")
	}
	enabled := true
	task := &store.PullTask{
		SourceID: body.SourceID, Name: name, ParamsJSON: paramsJSON, AuthToken: token,
		Cron: cronExpr, Timezone: tz, RateGroupID: rateGroupID, GroupIDsJSON: string(gidsJSON),
		NotifyOnFirstRun: body.NotifyOnFirstRun, Enabled: enabled, NextRunAt: nextRun,
	}
	if existing != nil {
		task.ID = existing.ID
		task.AuthToken = existing.AuthToken
		if token != "" {
			task.AuthToken = token
		}
		if body.ClearToken {
			task.AuthToken = ""
		}
		if body.Enabled != nil {
			task.Enabled = *body.Enabled
		} else {
			task.Enabled = existing.Enabled
		}
		// cron 和时区未变且原下次运行时间仍在未来时保留原计划，避免改个名字就顺延当天任务
		if task.Cron == existing.Cron && task.Timezone == existing.Timezone && existing.NextRunAt > time.Now().UnixMilli() {
			task.NextRunAt = existing.NextRunAt
		}
	} else if body.Enabled != nil {
		task.Enabled = *body.Enabled
	}
	return task, nil
}

func (s *Server) handlePullCreateTask(w http.ResponseWriter, r *http.Request) {
	var body pullTaskBody
	if !decodePullBody(w, r, &body) {
		return
	}
	task, err := s.buildPullTaskFromBody(&body, nil)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_task", err.Error())
		return
	}
	if err := s.st.CreatePullTask(task); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "创建订阅任务失败")
		return
	}
	s.st.Audit("pull_task_create", reqIP(r), fmt.Sprintf("创建拉取订阅 #%d (%s) cron=%s", task.ID, task.Name, task.Cron))
	writeJSON(w, http.StatusCreated, s.makePullTaskView(task, s.sourceNameMap()))
}

func (s *Server) handlePullUpdateTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	existing, err := s.st.GetPullTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "订阅任务不存在")
		return
	}
	var body pullTaskBody
	if !decodePullBody(w, r, &body) {
		return
	}
	task, err := s.buildPullTaskFromBody(&body, existing)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_task", err.Error())
		return
	}
	if err := s.st.UpdatePullTask(task); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "更新订阅任务失败")
		return
	}
	s.st.Audit("pull_task_update", reqIP(r), fmt.Sprintf("更新拉取订阅 #%d (%s)", id, task.Name))
	fresh, _ := s.st.GetPullTask(id)
	writeJSON(w, http.StatusOK, s.makePullTaskView(fresh, s.sourceNameMap()))
}

func (s *Server) handlePullDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	if s.pull.IsRunning(id) {
		writeErr(w, http.StatusConflict, "task_running", "任务正在运行中，请稍候再删除")
		return
	}
	if err := s.st.DeletePullTask(id); err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "删除订阅任务失败")
		return
	}
	s.st.Audit("pull_task_delete", reqIP(r), fmt.Sprintf("删除拉取订阅 #%d", id))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePullRunTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	if _, err := s.st.GetPullTask(id); err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "订阅任务不存在")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	res, err := s.pull.RunSavedTask(ctx, id, true)
	if err != nil {
		writeErr(w, http.StatusConflict, "run_failed", err.Error())
		return
	}
	fresh, _ := s.st.GetPullTask(id)
	writeJSON(w, http.StatusOK, map[string]any{"result": res, "task": s.makePullTaskView(fresh, s.sourceNameMap())})
}

func (s *Server) handlePullTestTask(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	task, err := s.st.GetPullTask(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "订阅任务不存在")
		return
	}
	var body struct {
		Params     map[string]any `json:"params"`
		AuthToken  string         `json:"auth_token"`
		ClearToken bool           `json:"clear_token"`
		GroupIDs   []int64        `json:"group_ids"`
		Push       bool           `json:"push"`
	}
	if !decodePullBody(w, r, &body) {
		return
	}
	var params map[string]string
	if body.Params != nil {
		_, params, _ = pull.ParamsFromAny(body.Params)
	}
	if body.GroupIDs != nil {
		clean, err := s.validateGroupIDs(body.GroupIDs)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_groups", err.Error())
			return
		}
		gb, _ := json.Marshal(clean)
		task.GroupIDsJSON = string(gb)
	}
	tokenOverride := (*string)(nil)
	if body.ClearToken {
		empty := ""
		tokenOverride = &empty
		task.AuthToken = ""
	} else if body.AuthToken != "" {
		tokenOverride = &body.AuthToken
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	res := s.pull.TestSavedTask(ctx, task, params, tokenOverride, body.Push)
	s.st.Audit("pull_task_test", reqIP(r), fmt.Sprintf("测试拉取订阅 #%d (%s) push=%v result=%s", id, task.Name, body.Push, res.Result))
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePullTaskRuns(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt64(w, r)
	if !ok {
		return
	}
	pq := parsePageQuery(r, 20, 500)
	total, err := s.st.CountPullRuns(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取运行历史失败")
		return
	}
	runs, err := s.st.ListPullRunsPage(id, pq.Limit, pq.Offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "db_error", "读取运行历史失败")
		return
	}
	writeJSON(w, http.StatusOK, pq.resp(runs, total))
}

func (s *Server) handlePullPreview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		YAML            string         `json:"yaml"`
		SourceID        int64          `json:"source_id"`
		Params          map[string]any `json:"params"`
		AuthToken       string         `json:"auth_token"`
		RateGroupID     int64          `json:"rate_group_id"`
		BaselineVersion string         `json:"baseline_version"`
	}
	if !decodePullBody(w, r, &body) {
		return
	}
	yml := strings.TrimSpace(body.YAML)
	if yml == "" && body.SourceID > 0 {
		src, err := s.st.GetPullSource(body.SourceID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_source", "所选源模板不存在")
			return
		}
		yml = src.YAML
	}
	if yml == "" {
		writeErr(w, http.StatusBadRequest, "empty_yaml", "请提供 YAML 模板或选择已有源模板")
		return
	}
	_, params, _ := pull.ParamsFromAny(body.Params)
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	res := s.pull.PreviewTemplate(ctx, yml, params, strings.TrimSpace(body.AuthToken), body.RateGroupID, strings.TrimSpace(body.BaselineVersion))
	writeJSON(w, http.StatusOK, res)
}
