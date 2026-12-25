package store

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"pushpush/internal/security"
)

type Store struct {
	DB      *sql.DB
	WriteMu *sync.Mutex
}

func OpenStore(dataDir string) (*Store, error) {
	if err := security.EnsurePrivateDir(dataDir); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, "push.db")
	// _pragma 参数确保每个新建连接都应用 WAL、小页缓存与超时设置
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-8192)&_pragma=mmap_size(0)&_pragma=temp_store(FILE)&_pragma=journal_size_limit(4194304)&_pragma=wal_autocheckpoint(1000)&_pragma=busy_timeout(5000)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// 最多 4 条连接（WAL 下读写可并发，写操作在应用层 writeMu 串行化），避免多连接吃内存
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)

	s := &Store{DB: db, WriteMu: &sync.Mutex{}}
	if err := s.initSchema(); err != nil {
		db.Close()
		return nil, err
	}
	// 文件权限收紧，防止本机其他用户读取哈希与消息
	_ = security.EnsurePrivateFile(path)
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) initSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS api_keys (
			id INTEGER PRIMARY KEY,
			prefix TEXT NOT NULL UNIQUE,
			secret_hash TEXT NOT NULL,
			label TEXT NOT NULL,
			enabled INTEGER NOT NULL DEFAULT 1,
			rate_limit REAL NOT NULL DEFAULT 0,
			burst INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			ip_allowlist TEXT NOT NULL DEFAULT '',
			last_used_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS devices (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			group_id INTEGER NOT NULL DEFAULT 0,
			token_prefix TEXT NOT NULL DEFAULT '',
			token_hash TEXT NOT NULL UNIQUE,
			enabled INTEGER NOT NULL DEFAULT 1,
			last_ack_seq INTEGER NOT NULL DEFAULT 0,
			last_seen_at INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_devices_prefix ON devices(token_prefix)`,
		`CREATE INDEX IF NOT EXISTS idx_devices_group ON devices(group_id)`,
		`CREATE TABLE IF NOT EXISTS device_groups (
			id INTEGER PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			is_default INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS api_key_groups (
			api_key_id INTEGER NOT NULL,
			group_id INTEGER NOT NULL,
			PRIMARY KEY (api_key_id, group_id)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS idx_key_groups_group ON api_key_groups(group_id)`,
		`CREATE TABLE IF NOT EXISTS message_groups (
			message_seq INTEGER NOT NULL,
			group_id INTEGER NOT NULL,
			PRIMARY KEY (message_seq, group_id)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS idx_msg_groups_group ON message_groups(group_id, message_seq)`,
		`CREATE TABLE IF NOT EXISTS messages (
			seq INTEGER PRIMARY KEY AUTOINCREMENT,
			id TEXT NOT NULL UNIQUE,
			api_key_id INTEGER NOT NULL,
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			priority INTEGER NOT NULL DEFAULT 3,
			tag TEXT NOT NULL DEFAULT '',
			click_url TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT UNIQUE,
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_created ON messages(created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_messages_key_created ON messages(api_key_id, created_at)`,
		`CREATE TABLE IF NOT EXISTS message_delivery (
			message_seq INTEGER NOT NULL,
			device_id INTEGER NOT NULL,
			flags INTEGER NOT NULL DEFAULT 0,
			via INTEGER NOT NULL DEFAULT 1,
			arrived_at INTEGER,
			displayed_at INTEGER,
			clicked_at INTEGER,
			dismissed_at INTEGER,
			PRIMARY KEY (message_seq, device_id)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS idx_delivery_device ON message_delivery(device_id, message_seq)`,
		`CREATE TABLE IF NOT EXISTS admin_users (
			id INTEGER PRIMARY KEY,
			username TEXT NOT NULL UNIQUE,
			password_hash TEXT NOT NULL,
			totp_secret TEXT NOT NULL DEFAULT '',
			last_totp_step INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS audit_logs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			event TEXT NOT NULL,
			ip TEXT NOT NULL DEFAULT '',
			detail TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_ts ON audit_logs(ts)`,
	}
	for _, q := range stmts {
		if _, err := s.DB.Exec(q); err != nil {
			return fmt.Errorf("初始化数据库表失败: %w", err)
		}
	}
	return s.migrateSchema()
}

func (s *Store) ensureColumn(table, name, def string) error {
	rows, err := s.DB.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid int
		var cname, ctype string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &cname, &ctype, &notNull, &dflt, &pk); err == nil && cname == name {
			found = true
		}
	}
	rows.Close()
	if found {
		return nil
	}
	_, err = s.DB.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + name + ` ` + def)
	return err
}

func (s *Store) migrateSchema() error {
	if err := s.ensureColumn("devices", "group_id", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := s.ensureColumn("admin_users", "last_totp_step", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	var defID int64
	err := s.DB.QueryRow(`SELECT id FROM device_groups WHERE is_default=1 ORDER BY id LIMIT 1`).Scan(&defID)
	if err != nil {
		res, err := s.DB.Exec(`INSERT INTO device_groups(name,is_default,created_at) VALUES('默认分组',1,?)`, time.Now().UnixMilli())
		if err != nil {
			return err
		}
		defID, _ = res.LastInsertId()
	}
	if _, err := s.DB.Exec(`UPDATE devices SET group_id=? WHERE group_id NOT IN (SELECT id FROM device_groups)`, defID); err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT OR IGNORE INTO api_key_groups(api_key_id, group_id) SELECT id, ? FROM api_keys WHERE id NOT IN (SELECT api_key_id FROM api_key_groups)`, defID)
	return err
}

// AppSettings 是网页里可修改的业务配置，全部存 SQLite，热生效。
type AppSettings struct {
	RetentionDays      int     `json:"retention_days"`
	RatePerSec         float64 `json:"rate_per_sec"`
	Burst              int     `json:"burst"`
	DailyLimit         int     `json:"daily_limit"`
	PopupPerMin        int     `json:"popup_per_min"`
	PingIntervalSec    int     `json:"ping_interval_sec"`
	PublicURL          string  `json:"public_url"`
	SessionIdleMinutes int     `json:"session_idle_minutes"`
	SessionMaxHours    int     `json:"session_max_hours"`
	HSTSEnabled        bool    `json:"hsts_enabled"`
}

func DefaultSettings() AppSettings {
	return AppSettings{
		RetentionDays:      14,
		RatePerSec:         5,
		Burst:              20,
		DailyLimit:         0,
		PopupPerMin:        30,
		PingIntervalSec:    300,
		PublicURL:          "",
		SessionIdleMinutes: 30,
		SessionMaxHours:    12,
		HSTSEnabled:        true,
	}
}

func (s *AppSettings) Normalize() {
	d := DefaultSettings()
	if s.RetentionDays < 1 || s.RetentionDays > 365 {
		s.RetentionDays = d.RetentionDays
	}
	if s.RatePerSec <= 0 || s.RatePerSec > 10000 {
		s.RatePerSec = d.RatePerSec
	}
	if s.Burst < 1 || s.Burst > 10000 {
		s.Burst = d.Burst
	}
	if s.DailyLimit < 0 {
		s.DailyLimit = 0
	}
	if s.PopupPerMin < 1 || s.PopupPerMin > 1000 {
		s.PopupPerMin = d.PopupPerMin
	}
	if s.PingIntervalSec < 30 || s.PingIntervalSec > 3600 {
		s.PingIntervalSec = d.PingIntervalSec
	}
	if s.SessionIdleMinutes < 5 || s.SessionIdleMinutes > 1440 {
		s.SessionIdleMinutes = d.SessionIdleMinutes
	}
	if s.SessionMaxHours < 1 || s.SessionMaxHours > 168 {
		s.SessionMaxHours = d.SessionMaxHours
	}
}

func (s *Store) LoadSettings() AppSettings {
	cfg := DefaultSettings()
	rows, err := s.DB.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return cfg
	}
	defer rows.Close()
	kv := map[string]string{}
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			kv[k] = v
		}
	}
	rows.Close()

	if v, ok := kv["retention_days"]; ok {
		cfg.RetentionDays, _ = strconv.Atoi(v)
	}
	if v, ok := kv["rate_per_sec"]; ok {
		cfg.RatePerSec, _ = strconv.ParseFloat(v, 64)
	}
	if v, ok := kv["burst"]; ok {
		cfg.Burst, _ = strconv.Atoi(v)
	}
	if v, ok := kv["daily_limit"]; ok {
		cfg.DailyLimit, _ = strconv.Atoi(v)
	}
	if v, ok := kv["popup_per_min"]; ok {
		cfg.PopupPerMin, _ = strconv.Atoi(v)
	}
	if v, ok := kv["ping_interval_sec"]; ok {
		cfg.PingIntervalSec, _ = strconv.Atoi(v)
	}
	if v, ok := kv["public_url"]; ok {
		cfg.PublicURL = v
	}
	if v, ok := kv["session_idle_minutes"]; ok {
		cfg.SessionIdleMinutes, _ = strconv.Atoi(v)
	}
	if v, ok := kv["session_max_hours"]; ok {
		cfg.SessionMaxHours, _ = strconv.Atoi(v)
	}
	if v, ok := kv["hsts_enabled"]; ok {
		cfg.HSTSEnabled = v == "true" || v == "1"
	}
	cfg.Normalize()
	return cfg
}

func (s *Store) SaveSettings(cfg AppSettings) error {
	cfg.Normalize()
	kv := map[string]string{
		"retention_days":       strconv.Itoa(cfg.RetentionDays),
		"rate_per_sec":         strconv.FormatFloat(cfg.RatePerSec, 'f', -1, 64),
		"burst":                strconv.Itoa(cfg.Burst),
		"daily_limit":          strconv.Itoa(cfg.DailyLimit),
		"popup_per_min":        strconv.Itoa(cfg.PopupPerMin),
		"ping_interval_sec":    strconv.Itoa(cfg.PingIntervalSec),
		"public_url":           cfg.PublicURL,
		"session_idle_minutes": strconv.Itoa(cfg.SessionIdleMinutes),
		"session_max_hours":    strconv.Itoa(cfg.SessionMaxHours),
		"hsts_enabled":         strconv.FormatBool(cfg.HSTSEnabled),
	}
	s.WriteMu.Lock()
	defer s.WriteMu.Unlock()
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for k, v := range kv {
		if _, err := tx.Exec(`INSERT INTO settings(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, k, v); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Audit(event, ip, detail string) {
	detail = security.TruncateUTF8Bytes(detail, 300)
	s.WriteMu.Lock()
	_, err := s.DB.Exec(`INSERT INTO audit_logs(ts,event,ip,detail) VALUES(?,?,?,?)`, time.Now().UnixMilli(), event, ip, detail)
	s.WriteMu.Unlock()
	if err != nil {
		log.Printf("[audit] 写入失败: %v", err)
	}
}

type AuditRow struct {
	ID     int64  `json:"id"`
	TS     int64  `json:"ts"`
	Event  string `json:"event"`
	IP     string `json:"ip"`
	Detail string `json:"detail"`
}

func (s *Store) ListAudit(limit int) []AuditRow {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.DB.Query(`SELECT id,ts,event,ip,detail FROM audit_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := []AuditRow{}
	for rows.Next() {
		var r AuditRow
		if rows.Scan(&r.ID, &r.TS, &r.Event, &r.IP, &r.Detail) == nil {
			out = append(out, r)
		}
	}
	return out
}

func (s *Store) CleanupExpired(ctx context.Context, getDays func() int) {
	ticker := time.NewTicker(30 * time.Minute)
	defer ticker.Stop()
	run := func() {
		cutoff := time.Now().Add(-time.Duration(getDays()) * 24 * time.Hour).UnixMilli()
		for i := 0; i < 100; i++ {
			s.WriteMu.Lock()
			res, err := s.DB.Exec(`DELETE FROM messages WHERE seq IN (SELECT seq FROM messages WHERE created_at < ? LIMIT 500)`, cutoff)
			s.WriteMu.Unlock()
			if err != nil {
				log.Printf("[清理] 删除过期消息失败: %v", err)
				return
			}
			n, _ := res.RowsAffected()
			if n == 0 {
				break
			}
		}
		s.WriteMu.Lock()
		_, _ = s.DB.Exec(`DELETE FROM message_delivery WHERE message_seq NOT IN (SELECT seq FROM messages)`)
		// 审计日志最多保留最近 10000 条
		_, _ = s.DB.Exec(`DELETE FROM audit_logs WHERE id <= (SELECT COALESCE(MAX(id),0) - 10000 FROM audit_logs)`)
		s.WriteMu.Unlock()
	}
	run()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
