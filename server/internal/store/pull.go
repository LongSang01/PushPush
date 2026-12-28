package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PullRateGroup 拉取限流分组：组内任务共享每分钟/每小时请求预算与限流冷却状态。
type PullRateGroup struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	PerMinute     int    `json:"per_minute"` // 0 表示不限制每分钟
	PerHour       int    `json:"per_hour"`   // 0 表示不限制每小时
	Concurrency   int    `json:"concurrency"`
	CooldownUntil int64  `json:"cooldown_until"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
}

type PullSource struct {
	ID        int64  `json:"id"`
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	YAML      string `json:"yaml"`
	IsBuiltin bool   `json:"is_builtin"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

type PullTask struct {
	ID               int64  `json:"id"`
	SourceID         int64  `json:"source_id"`
	Name             string `json:"name"`
	ParamsJSON       string `json:"params_json"`
	AuthToken        string `json:"-"` // 鉴权 Token 永不通过 JSON 序列化输出
	Cron             string `json:"cron"`
	Timezone         string `json:"timezone"`
	RateGroupID      int64  `json:"rate_group_id"`
	GroupIDsJSON     string `json:"group_ids_json"`
	NotifyOnFirstRun bool   `json:"notify_on_first_run"`
	Enabled          bool   `json:"enabled"`
	LastVersion      string `json:"last_version"`
	LastETag         string `json:"-"`
	LastModified     string `json:"-"`
	LastStatus       string `json:"last_status"`
	LastError        string `json:"last_error"`
	LastRunAt        int64  `json:"last_run_at"`
	NextRunAt        int64  `json:"next_run_at"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
}

type PullRun struct {
	ID          int64  `json:"id"`
	TaskID      int64  `json:"task_id"`
	RateGroupID int64  `json:"rate_group_id"`
	StartedAt   int64  `json:"started_at"`
	DurationMS  int64  `json:"duration_ms"`
	HTTPStatus  int    `json:"http_status"`
	Result      string `json:"result"`
	Version     string `json:"version"`
	Pushed      bool   `json:"pushed"`
	Message     string `json:"message"`
}

// ---------- 拉取限流分组 ----------

const pullGroupCols = `id,name,per_minute,per_hour,concurrency,cooldown_until,created_at,updated_at`

func scanPullGroup(row interface{ Scan(...any) error }) (*PullRateGroup, error) {
	var g PullRateGroup
	err := row.Scan(&g.ID, &g.Name, &g.PerMinute, &g.PerHour, &g.Concurrency, &g.CooldownUntil, &g.CreatedAt, &g.UpdatedAt)
	return &g, err
}

func (s *Store) ListPullRateGroups() ([]*PullRateGroup, error) {
	rows, err := s.DB.Query(`SELECT ` + pullGroupCols + ` FROM pull_rate_groups ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PullRateGroup{}
	for rows.Next() {
		if g, err := scanPullGroup(rows); err == nil {
			out = append(out, g)
		}
	}
	return out, nil
}

func (s *Store) GetPullRateGroup(id int64) (*PullRateGroup, error) {
	g, err := scanPullGroup(s.DB.QueryRow(`SELECT `+pullGroupCols+` FROM pull_rate_groups WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return g, nil
}

func normalizeGroupLimits(g *PullRateGroup) {
	g.Name = strings.TrimSpace(g.Name)
	if g.PerMinute < 0 {
		g.PerMinute = 0
	}
	if g.PerMinute > 10000 {
		g.PerMinute = 10000
	}
	if g.PerHour < 0 {
		g.PerHour = 0
	}
	if g.PerHour > 1000000 {
		g.PerHour = 1000000
	}
	if g.Concurrency < 1 {
		g.Concurrency = 1
	}
	if g.Concurrency > 16 {
		g.Concurrency = 16
	}
}

func (s *Store) CreatePullRateGroup(g *PullRateGroup) error {
	normalizeGroupLimits(g)
	if g.Name == "" {
		return errors.New("拉取分组名称不能为空")
	}
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	g.ID = s.NextID()
	_, err := s.DB.Exec(`INSERT INTO pull_rate_groups(id,name,per_minute,per_hour,concurrency,cooldown_until,created_at,updated_at) VALUES(?,?,?,?,?,0,?,?)`,
		g.ID, g.Name, g.PerMinute, g.PerHour, g.Concurrency, now, now)
	if err != nil {
		return fmt.Errorf("创建拉取分组失败（名称可能重复）: %w", err)
	}
	g.CreatedAt, g.UpdatedAt = now, now
	return nil
}

func (s *Store) UpdatePullRateGroup(g *PullRateGroup) error {
	normalizeGroupLimits(g)
	if g.Name == "" {
		return errors.New("拉取分组名称不能为空")
	}
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	res, err := s.DB.Exec(`UPDATE pull_rate_groups SET name=?,per_minute=?,per_hour=?,concurrency=?,cooldown_until=?,updated_at=? WHERE id=?`,
		g.Name, g.PerMinute, g.PerHour, g.Concurrency, g.CooldownUntil, now, g.ID)
	if err != nil {
		return fmt.Errorf("更新拉取分组失败: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("拉取分组不存在")
	}
	g.UpdatedAt = now
	return nil
}

func (s *Store) SetPullGroupCooldown(id int64, untilMs int64) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	_, err := s.DB.Exec(`UPDATE pull_rate_groups SET cooldown_until=?, updated_at=? WHERE id=?`, untilMs, time.Now().UnixMilli(), id)
	return err
}

func (s *Store) DeletePullRateGroup(id int64) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	var cnt int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM pull_tasks WHERE rate_group_id=?`, id).Scan(&cnt); err != nil {
		return err
	}
	if cnt > 0 {
		return fmt.Errorf("该拉取分组下仍有 %d 个订阅任务，请先调整或删除这些任务", cnt)
	}
	res, err := s.DB.Exec(`DELETE FROM pull_rate_groups WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("拉取分组不存在")
	}
	return nil
}

// EnsurePullRateGroup 按名称获取分组，不存在时用给定默认值创建。
func (s *Store) EnsurePullRateGroup(name string, perMinute, perHour, concurrency int) (*PullRateGroup, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "默认拉取分组"
	}
	g, err := scanPullGroup(s.DB.QueryRow(`SELECT `+pullGroupCols+` FROM pull_rate_groups WHERE name=?`, name))
	if err == nil {
		return g, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	g = &PullRateGroup{Name: name, PerMinute: perMinute, PerHour: perHour, Concurrency: concurrency}
	if g.PerMinute <= 0 {
		g.PerMinute = 30
	}
	if g.Concurrency <= 0 {
		g.Concurrency = 2
	}
	if err := s.CreatePullRateGroup(g); err != nil {
		// 并发创建冲突时重读一次
		if existing, err2 := scanPullGroup(s.DB.QueryRow(`SELECT `+pullGroupCols+` FROM pull_rate_groups WHERE name=?`, name)); err2 == nil {
			return existing, nil
		}
		return nil, err
	}
	return g, nil
}

// ---------- 源模板 ----------

const pullSourceCols = `id,slug,name,yaml,is_builtin,created_at,updated_at`

func scanPullSource(row interface{ Scan(...any) error }) (*PullSource, error) {
	var src PullSource
	var b int
	err := row.Scan(&src.ID, &src.Slug, &src.Name, &src.YAML, &b, &src.CreatedAt, &src.UpdatedAt)
	src.IsBuiltin = b == 1
	return &src, err
}

func (s *Store) CountPullSources() (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM pull_sources`).Scan(&n)
	return n, err
}

func (s *Store) ListPullSourcesPage(limit, offset int) ([]*PullSource, error) {
	query := `SELECT ` + pullSourceCols + ` FROM pull_sources ORDER BY is_builtin DESC, id ASC`
	args := []any{}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(0, offset))
	}
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PullSource{}
	for rows.Next() {
		if src, err := scanPullSource(rows); err == nil {
			out = append(out, src)
		}
	}
	return out, nil
}

func (s *Store) ListPullSources() ([]*PullSource, error) {
	return s.ListPullSourcesPage(0, 0)
}

func (s *Store) GetPullSource(id int64) (*PullSource, error) {
	src, err := scanPullSource(s.DB.QueryRow(`SELECT `+pullSourceCols+` FROM pull_sources WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return src, nil
}

func (s *Store) CreatePullSource(src *PullSource) error {
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	src.ID = s.NextID()
	_, err := s.DB.Exec(`INSERT INTO pull_sources(id,slug,name,yaml,is_builtin,created_at,updated_at) VALUES(?,?,?,?,0,?,?)`,
		src.ID, src.Slug, src.Name, src.YAML, now, now)
	if err != nil {
		return fmt.Errorf("创建源模板失败: %w", err)
	}
	src.IsBuiltin, src.CreatedAt, src.UpdatedAt = false, now, now
	return nil
}

func (s *Store) UpdatePullSource(src *PullSource) error {
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	res, err := s.DB.Exec(`UPDATE pull_sources SET name=?, yaml=?, updated_at=? WHERE id=? AND is_builtin=0`,
		src.Name, src.YAML, now, src.ID)
	if err != nil {
		return fmt.Errorf("更新源模板失败: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("自定义源模板不存在或内置模板不可直接修改")
	}
	src.UpdatedAt = now
	return nil
}

func (s *Store) DeletePullSource(id int64) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	var builtin, refs int
	if err := s.DB.QueryRow(`SELECT is_builtin, (SELECT COUNT(*) FROM pull_tasks WHERE source_id=?) FROM pull_sources WHERE id=?`, id, id).Scan(&builtin, &refs); err != nil {
		return errors.New("源模板不存在")
	}
	if builtin == 1 {
		return errors.New("内置源模板不可删除")
	}
	if refs > 0 {
		return fmt.Errorf("该源模板仍被 %d 个订阅任务引用，请先删除相关任务", refs)
	}
	_, err := s.DB.Exec(`DELETE FROM pull_sources WHERE id=?`, id)
	return err
}

func (s *Store) UpsertBuiltinPullSource(slug, name, yamlText string) error {
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	_, err := s.DB.Exec(`INSERT INTO pull_sources(id,slug,name,yaml,is_builtin,created_at,updated_at) VALUES(?,?,?,?,1,?,?)
		ON CONFLICT(slug) DO UPDATE SET name=excluded.name, yaml=excluded.yaml, updated_at=excluded.updated_at WHERE pull_sources.is_builtin=1`,
		s.NextID(), slug, name, yamlText, now, now)
	return err
}

// ---------- 订阅任务 ----------

const pullTaskCols = `id,source_id,name,params_json,auth_token,cron,timezone,rate_group_id,group_ids_json,notify_on_first_run,enabled,last_version,last_etag,last_modified,last_status,last_error,last_run_at,next_run_at,created_at,updated_at`

func scanPullTask(row interface{ Scan(...any) error }) (*PullTask, error) {
	var t PullTask
	var nf, en int
	err := row.Scan(&t.ID, &t.SourceID, &t.Name, &t.ParamsJSON, &t.AuthToken, &t.Cron, &t.Timezone, &t.RateGroupID,
		&t.GroupIDsJSON, &nf, &en, &t.LastVersion, &t.LastETag, &t.LastModified, &t.LastStatus, &t.LastError,
		&t.LastRunAt, &t.NextRunAt, &t.CreatedAt, &t.UpdatedAt)
	t.NotifyOnFirstRun = nf == 1
	t.Enabled = en == 1
	return &t, err
}

func (s *Store) CountPullTasks() (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM pull_tasks`).Scan(&n)
	return n, err
}

func (s *Store) ListPullTasksPage(limit, offset int) ([]*PullTask, error) {
	query := `SELECT ` + pullTaskCols + ` FROM pull_tasks ORDER BY id DESC`
	args := []any{}
	if limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		args = append(args, limit, max(0, offset))
	}
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PullTask{}
	for rows.Next() {
		if t, err := scanPullTask(rows); err == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *Store) ListPullTasks() ([]*PullTask, error) {
	return s.ListPullTasksPage(0, 0)
}

func (s *Store) GetPullTask(id int64) (*PullTask, error) {
	t, err := scanPullTask(s.DB.QueryRow(`SELECT `+pullTaskCols+` FROM pull_tasks WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return t, nil
}

func (s *Store) DuePullTasks(nowMs int64, limit int) ([]*PullTask, error) {
	rows, err := s.DB.Query(`SELECT `+pullTaskCols+` FROM pull_tasks WHERE enabled=1 AND next_run_at>0 AND next_run_at<=? ORDER BY next_run_at ASC LIMIT ?`, nowMs, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PullTask{}
	for rows.Next() {
		if t, err := scanPullTask(rows); err == nil {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *Store) CreatePullTask(t *PullTask) error {
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	t.ID = s.NextID()
	_, err := s.DB.Exec(`INSERT INTO pull_tasks(id,source_id,name,params_json,auth_token,cron,timezone,rate_group_id,group_ids_json,notify_on_first_run,enabled,next_run_at,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.SourceID, t.Name, t.ParamsJSON, t.AuthToken, t.Cron, t.Timezone, t.RateGroupID, t.GroupIDsJSON,
		boolInt(t.NotifyOnFirstRun), boolInt(t.Enabled), t.NextRunAt, now, now)
	if err != nil {
		return fmt.Errorf("创建订阅任务失败: %w", err)
	}
	t.CreatedAt, t.UpdatedAt = now, now
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Store) UpdatePullTask(t *PullTask) error {
	now := time.Now().UnixMilli()
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	_, err := s.DB.Exec(`UPDATE pull_tasks SET source_id=?,name=?,params_json=?,auth_token=?,cron=?,timezone=?,rate_group_id=?,group_ids_json=?,notify_on_first_run=?,enabled=?,next_run_at=?,updated_at=? WHERE id=?`,
		t.SourceID, t.Name, t.ParamsJSON, t.AuthToken, t.Cron, t.Timezone, t.RateGroupID, t.GroupIDsJSON,
		boolInt(t.NotifyOnFirstRun), boolInt(t.Enabled), t.NextRunAt, now, t.ID)
	t.UpdatedAt = now
	return err
}

func (s *Store) DeletePullTask(id int64) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM pull_runs WHERE task_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM pull_tasks WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdatePullTaskRunState 仅更新运行状态列，避免覆盖用户在拉取期间修改的任务配置。
func (s *Store) UpdatePullTaskRunState(t *PullTask) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	_, err := s.DB.Exec(`UPDATE pull_tasks SET last_version=?,last_etag=?,last_modified=?,last_status=?,last_error=?,last_run_at=?,next_run_at=? WHERE id=?`,
		t.LastVersion, t.LastETag, t.LastModified, t.LastStatus, t.LastError, t.LastRunAt, t.NextRunAt, t.ID)
	return err
}

func (s *Store) SetPullTaskNextRun(id int64, nextRunAt int64) error {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	_, err := s.DB.Exec(`UPDATE pull_tasks SET next_run_at=? WHERE id=?`, nextRunAt, id)
	return err
}

// ---------- 拉取运行历史 ----------

func (s *Store) AddPullRun(r *PullRun) {
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	r.ID = s.NextID()
	_, err := s.DB.Exec(`INSERT INTO pull_runs(id,task_id,rate_group_id,started_at,duration_ms,http_status,result,version,pushed,message) VALUES(?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.TaskID, r.RateGroupID, r.StartedAt, r.DurationMS, r.HTTPStatus, r.Result, r.Version, boolInt(r.Pushed), r.Message)
	if err != nil {
		return
	}
	if r.TaskID > 0 {
		_, _ = s.DB.Exec(`DELETE FROM pull_runs WHERE task_id=? AND id < (SELECT id FROM pull_runs WHERE task_id=? ORDER BY id DESC LIMIT 1 OFFSET 49)`, r.TaskID, r.TaskID)
	}
}

func (s *Store) CountPullRuns(taskID int64) (int, error) {
	var n int
	err := s.DB.QueryRow(`SELECT COUNT(*) FROM pull_runs WHERE task_id=?`, taskID).Scan(&n)
	return n, err
}

func (s *Store) ListPullRuns(taskID int64, limit int) ([]*PullRun, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	return s.ListPullRunsPage(taskID, limit, 0)
}

func (s *Store) ListPullRunsPage(taskID int64, limit, offset int) ([]*PullRun, error) {
	if limit <= 0 || limit > 500 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}
	rows, err := s.DB.Query(`SELECT id,task_id,rate_group_id,started_at,duration_ms,http_status,result,version,pushed,message FROM pull_runs WHERE task_id=? ORDER BY id DESC LIMIT ? OFFSET ?`, taskID, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*PullRun{}
	for rows.Next() {
		var r PullRun
		var p int
		if err := rows.Scan(&r.ID, &r.TaskID, &r.RateGroupID, &r.StartedAt, &r.DurationMS, &r.HTTPStatus, &r.Result, &r.Version, &p, &r.Message); err == nil {
			r.Pushed = p == 1
			out = append(out, &r)
		}
	}
	return out, nil
}

// RecentGroupRequestTimes 返回指定分组最近一小时实际发出 HTTP 请求的时间戳（用于重启后恢复每小时窗口）。
func (s *Store) RecentGroupRequestTimes(groupID int64, sinceMs int64) ([]int64, error) {
	rows, err := s.DB.Query(`SELECT started_at FROM pull_runs WHERE rate_group_id=? AND started_at>=? AND http_status>0 ORDER BY started_at ASC`, groupID, sinceMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var ts int64
		if rows.Scan(&ts) == nil {
			out = append(out, ts)
		}
	}
	return out, nil
}
