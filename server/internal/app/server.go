package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"pushpush/internal/pull"
	"pushpush/internal/security"
	"pushpush/internal/stats"
)

const (
	maxMessageBytes = 8192
	maxTitleBytes   = 256
	maxTagLen       = 64
)

type Server struct {
	cfg *Config
	st  *Store

	auth  *authManager
	hub   *WSSHub
	stats *StatsEngine
	sse   *sseBroker
	pull  *pull.Engine

	certReloader *certReloader
	startTime    time.Time

	settingsMu sync.RWMutex
	settings   AppSettings

	setupMu       sync.Mutex
	setupCodeHash string

	ipAuthLimit      *failLimiter
	adminAuthLimit   *failLimiter
	pairLimit        *failLimiter
	adminVerifyLimit *failLimiter

	keyTouchMu      sync.Mutex
	keyTouchPending map[int64]int64
}

func NewServer(cfg *Config, st *Store) (*Server, error) {
	s := &Server{
		cfg:              cfg,
		st:               st,
		startTime:        time.Now(),
		ipAuthLimit:      newFailLimiter(),
		adminAuthLimit:   newFailLimiter(),
		pairLimit:        newFailLimiter(),
		adminVerifyLimit: newFailLimiter(),
		keyTouchPending:  make(map[int64]int64),
	}
	s.settings = st.LoadSettings()
	s.auth = newAuthManager(s)
	s.hub = NewWSSHub(s)
	s.stats = stats.NewStatsEngine(st, s.hub.OnlineCount)
	s.sse = newSSEBroker()
	s.pull = pull.NewEngine(st, cfg.PullBlockedNets(), func(groupIDs []int64, title, body, clickURL, tag string, priority int, idemKey string) error {
		_, _, err := s.publish(0, groupIDs, PublishInput{
			Title: title, Body: body, ClickURL: clickURL, Tag: tag, Priority: priority,
		}, idemKey)
		return err
	})
	if err := s.pull.SeedBuiltins(); err != nil {
		return nil, fmt.Errorf("初始化拉取内置模板失败: %w", err)
	}

	if cfg.IsTLS() {
		s.certReloader = newCertReloader(cfg.TLSCert, cfg.TLSKey)
	}
	return s, nil
}

func (s *Server) InitSetupCodeIfNeeded() (code string, err error) {
	var cnt int
	if err := s.st.DB.QueryRow(`SELECT COUNT(*) FROM admin_users`).Scan(&cnt); err != nil {
		return "", err
	}
	if cnt > 0 {
		return "", nil
	}
	code = security.RandomHex(12) // 24 hex 一次性初始化码
	s.setupMu.Lock()
	s.setupCodeHash = security.HashSecret(code)
	s.setupMu.Unlock()
	p := filepath.Join(s.cfg.DataDir, "initial_setup_code")
	if err := os.WriteFile(p, []byte(code+"\n"), 0o600); err != nil {
		return "", err
	}
	_ = security.EnsurePrivateFile(p)
	return code, nil
}

func (s *Server) needsSetup() bool {
	var cnt int
	if err := s.st.DB.QueryRow(`SELECT COUNT(*) FROM admin_users`).Scan(&cnt); err != nil {
		return false
	}
	return cnt == 0
}

func (s *Server) getSettings() AppSettings {
	s.settingsMu.RLock()
	defer s.settingsMu.RUnlock()
	return s.settings
}

func (s *Server) updateSettings(newCfg AppSettings) error {
	newCfg.Normalize()
	if newCfg.PublicURL != "" {
		u, err := url.Parse(newCfg.PublicURL)
		if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost"))) || u.Host == "" {
			return errors.New("public_url 必须是有效的 https:// 地址（本机 http 调试仅允许 127.0.0.1 或 localhost）")
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("public_url 不能包含用户信息、查询参数或片段")
		}
		newCfg.PublicURL = strings.TrimRight(newCfg.PublicURL, "/")
	}
	if err := s.st.SaveSettings(newCfg); err != nil {
		return err
	}
	s.settingsMu.Lock()
	s.settings = newCfg
	s.settingsMu.Unlock()
	s.hub.BroadcastConfig()
	return nil
}

func (s *Server) RunBackground(ctx context.Context) {
	go s.stats.Run(ctx)
	if s.pull != nil {
		go s.pull.Run(ctx)
	}
	go s.st.CleanupExpired(ctx, func() int { return s.getSettings().RetentionDays })
	go func() {
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.flushKeyTouches()
			}
		}
	}()
}

func (s *Server) flushKeyTouches() {
	s.keyTouchMu.Lock()
	if len(s.keyTouchPending) == 0 {
		s.keyTouchMu.Unlock()
		return
	}
	m := s.keyTouchPending
	s.keyTouchPending = make(map[int64]int64)
	s.keyTouchMu.Unlock()

	s.st.WriteMu.Lock()
	tx, err := s.st.DB.Begin()
	if err == nil {
		for id, ts := range m {
			_, _ = tx.Exec(`UPDATE api_keys SET last_used_at=? WHERE id=?`, ts, id)
		}
		err = tx.Commit()
	}
	s.st.WriteMu.Unlock()
}

type PublishInput struct {
	Title          string  `json:"title"`
	Body           string  `json:"body"`
	Priority       int     `json:"priority"`
	Tag            string  `json:"tag"`
	ClickURL       string  `json:"click_url"`
	IdempotencyKey string  `json:"idempotency_key"`
	GroupIDs       []int64 `json:"group_ids"` // 仅管理端 test-send 使用；/v1/send 始终采用 Key 绑定分组
}

func (in *PublishInput) normalize() error {
	in.Title = strings.TrimSpace(in.Title)
	in.Body = strings.TrimSpace(in.Body)
	in.Tag = strings.TrimSpace(in.Tag)
	in.ClickURL = strings.TrimSpace(in.ClickURL)

	if len(in.Title) == 0 && len(in.Body) == 0 {
		return errors.New("title 或 body 至少填写一项")
	}
	if len(in.Title) == 0 {
		in.Title = "推送通知"
	}
	if len(in.Title) > maxTitleBytes {
		return errors.New("title 长度超过 256 字节")
	}
	if len(in.Body) > maxMessageBytes {
		return errors.New("body 正文超过 8192 字节上限")
	}
	if len(in.Tag) > maxTagLen {
		return errors.New("tag 长度不能超过 64 字符")
	}
	for _, r := range in.Tag {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' || r == ':') {
			return errors.New("tag 只能包含字母、数字及 -_.: 字符")
		}
	}
	if in.Priority == 0 {
		in.Priority = 3
	}
	if in.Priority < 1 || in.Priority > 5 {
		return errors.New("priority 取值范围为 1~5")
	}
	if in.ClickURL != "" {
		if len(in.ClickURL) > 2048 {
			return errors.New("click_url 过长")
		}
		u, err := url.Parse(in.ClickURL)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return errors.New("click_url 仅允许合法的 https:// 链接")
		}
	}
	return nil
}

func (s *Server) publish(apiKeyID int64, targetGroupIDs []int64, in PublishInput, idemKey string) (*Message, bool, error) {
	if err := in.normalize(); err != nil {
		return nil, false, fmt.Errorf("%w: %v", errInvalidInput, err)
	}
	cleanGroups, gerr := s.validateGroupIDs(targetGroupIDs)
	if gerr != nil {
		if errors.Is(gerr, errGroupDB) {
			return nil, false, gerr
		}
		return nil, false, fmt.Errorf("%w: %v", errInvalidInput, gerr)
	}
	targetGroupIDs = cleanGroups
	idemKey = strings.TrimSpace(idemKey)
	if len(idemKey) > 128 {
		return nil, false, fmt.Errorf("%w: Idempotency-Key 长度不能超过 128 字符", errInvalidInput)
	}
	// 存储键按 API Key ID 加前缀隔离，复用 idempotency_key 全局 UNIQUE 约束，不改表结构
	scopedKey := ""
	if idemKey != "" {
		scopedKey = strconv.FormatInt(apiKeyID, 10) + ":" + idemKey
		if m, ok := s.getMessageByIdempotency(scopedKey); ok {
			return m, true, nil
		}
	}

	msgID := "msg_" + security.RandomHex(12)
	now := time.Now().UnixMilli()

	s.st.WriteMu.Lock()
	tx, txErr := s.st.DB.Begin()
	if txErr != nil {
		s.st.WriteMu.Unlock()
		return nil, false, txErr
	}
	newSeq := s.st.NextID()
	_, err := tx.Exec(`INSERT INTO messages(seq,id,api_key_id,title,body,priority,tag,click_url,idempotency_key,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, newSeq, msgID, apiKeyID, in.Title, in.Body, in.Priority, in.Tag, in.ClickURL, nullableStr(scopedKey), now)
	if err == nil {
		for _, gid := range targetGroupIDs {
			if _, err = tx.Exec(`INSERT INTO message_groups(message_seq, group_id) VALUES(?,?)`, newSeq, gid); err != nil {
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
		if scopedKey != "" {
			if m, ok := s.getMessageByIdempotency(scopedKey); ok {
				return m, true, nil // 并发重试命中唯一约束，按幂等成功返回
			}
		}
		return nil, false, err
	}
	seq := newSeq
	m := &Message{
		Seq: seq, ID: msgID, Title: in.Title, Body: in.Body, Priority: in.Priority,
		Tag: in.Tag, ClickURL: in.ClickURL, CreatedAt: now, APIKeyID: apiKeyID,
	}
	if apiKeyID > 0 {
		_ = s.st.DB.QueryRow(`SELECT label FROM api_keys WHERE id=?`, apiKeyID).Scan(&m.KeyLabel)
	}

	s.stats.AdvanceMaxSeq(seq)
	frame := s.marshalWireMessage(m)
	s.hub.cacheFrame(seq, frame, targetGroupIDs)
	s.hub.Notify(uint64(seq), targetGroupIDs)
	s.sse.Broadcast("message", map[string]any{
		"seq": m.Seq, "id": m.ID, "title": m.Title, "created_at": m.CreatedAt,
	})
	return m, false, nil
}

func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Server) marshalWireMessage(m *Message) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":       "msg",
		"seq":        m.Seq,
		"id":         m.ID,
		"title":      m.Title,
		"body":       m.Body,
		"priority":   m.Priority,
		"tag":        m.Tag,
		"click_url":  m.ClickURL,
		"created_at": m.CreatedAt,
	})
	return b
}

func (s *Server) scanMessages(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
}) []*Message {
	out := []*Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Seq, &m.ID, &m.Title, &m.Body, &m.Priority, &m.Tag, &m.ClickURL, &m.CreatedAt, &m.APIKeyID, &m.KeyLabel); err == nil {
			out = append(out, &m)
		}
	}
	return out
}

const msgSelectCols = `m.seq,m.id,m.title,m.body,m.priority,m.tag,m.click_url,m.created_at,m.api_key_id,COALESCE(k.label,'')`

func (s *Server) loadMessageBySeq(seq int64) (*Message, bool) {
	row := s.st.DB.QueryRow(`SELECT `+msgSelectCols+` FROM messages m LEFT JOIN api_keys k ON k.id=m.api_key_id WHERE m.seq=?`, seq)
	var m Message
	if err := row.Scan(&m.Seq, &m.ID, &m.Title, &m.Body, &m.Priority, &m.Tag, &m.ClickURL, &m.CreatedAt, &m.APIKeyID, &m.KeyLabel); err != nil {
		return nil, false
	}
	return &m, true
}

func (s *Server) getMessageByIdempotency(key string) (*Message, bool) {
	row := s.st.DB.QueryRow(`SELECT `+msgSelectCols+` FROM messages m LEFT JOIN api_keys k ON k.id=m.api_key_id WHERE m.idempotency_key=?`, key)
	var m Message
	if err := row.Scan(&m.Seq, &m.ID, &m.Title, &m.Body, &m.Priority, &m.Tag, &m.ClickURL, &m.CreatedAt, &m.APIKeyID, &m.KeyLabel); err != nil {
		return nil, false
	}
	return &m, true
}

func (s *Server) buildHTTPServer() *http.Server {
	mux := s.routes()
	srv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           s.basePathMiddleware(s.withBaseMiddleware(mux)),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second, // 不设 WriteTimeout 以支持 SSE 长连接
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
	if s.cfg.IsTLS() {
		srv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: s.certReloader.GetCertificate,
		}
	}
	return srv
}

func (s *Server) listenAndServe(srv *http.Server, ln net.Listener) error {
	if s.cfg.IsTLS() {
		ln = tls.NewListener(ln, srv.TLSConfig)
	}
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func logStartupInfo(srv *http.Server) {
	log.Printf("[启动] 监听 %s (TLS=%v)，安全响应头与默认拒绝策略已启用", srv.Addr, srv.TLSConfig != nil)
}
