package app

import (
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type cachedFrame struct {
	data   []byte
	groups map[int64]struct{}
}

type wsClient struct {
	deviceID    int64
	groupID     int64
	conn        *websocket.Conn
	send        chan uint64 // 队列只放 seq（8 字节），不存正文
	ctrl        chan []byte
	done        chan struct{}
	once        sync.Once
	hub         *WSSHub
	connectedAt time.Time
}

func (c *wsClient) close() {
	c.once.Do(func() {
		close(c.done)
		_ = c.conn.Close()
	})
}

type WSSHub struct {
	srv *Server
	up  websocket.Upgrader

	mu    sync.RWMutex
	conns map[int64]map[*wsClient]struct{}

	fmu    sync.Mutex
	frames map[int64]cachedFrame
	order  []int64 // 环形覆盖顺序，最多缓存 128 帧
}

func NewWSSHub(srv *Server) *WSSHub {
	h := &WSSHub{
		srv:    srv,
		conns:  make(map[int64]map[*wsClient]struct{}),
		frames: make(map[int64]cachedFrame),
		order:  make([]int64, 0, 128),
	}
	h.up = websocket.Upgrader{
		ReadBufferSize:    1024,
		WriteBufferSize:   1024,
		EnableCompression: false, // 禁用压缩字典以控制单连接内存占用
		HandshakeTimeout:  10 * time.Second,
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true // 原生 Android App 默认不发送 Origin
			}
			u, err := url.Parse(origin)
			if err != nil {
				return false
			}
			return u.Host == r.Host // 浏览器只允许同源
		},
	}
	return h
}

func (h *WSSHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	dev := r.Context().Value(ctxDevice).(*DeviceRecord)
	var enabled int
	if err := h.srv.st.DB.QueryRow(`SELECT enabled FROM devices WHERE id=?`, dev.ID).Scan(&enabled); err != nil || enabled != 1 {
		writeErr(w, http.StatusUnauthorized, "device_disabled", "设备已被禁用")
		return
	}
	conn, err := h.up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &wsClient{
		deviceID:    dev.ID,
		groupID:     dev.GroupID,
		conn:        conn,
		send:        make(chan uint64, 32),
		ctrl:        make(chan []byte, 8),
		done:        make(chan struct{}),
		hub:         h,
		connectedAt: time.Now(),
	}
	h.addClient(c)
	go c.writeLoop()
	c.readLoop() // 阻塞直到断开
}

func (h *WSSHub) addClient(c *wsClient) {
	h.mu.Lock()
	set, ok := h.conns[c.deviceID]
	if !ok {
		set = make(map[*wsClient]struct{})
		h.conns[c.deviceID] = set
	}
	// 单设备最多 2 条并发连接，超出踢掉最早的
	for len(set) >= 2 {
		var oldest *wsClient
		for ex := range set {
			if oldest == nil || ex.connectedAt.Before(oldest.connectedAt) {
				oldest = ex
			}
		}
		if oldest == nil {
			break
		}
		delete(set, oldest)
		oldest.close()
	}
	set[c] = struct{}{}
	h.mu.Unlock()

	now := time.Now().UnixMilli()
	h.srv.st.WriteMu.Lock()
	_, _ = h.srv.st.DB.Exec(`UPDATE devices SET last_seen_at=MAX(last_seen_at,?) WHERE id=?`, now, c.deviceID)
	h.srv.st.WriteMu.Unlock()

	cfg := h.srv.getSettings()
	hello := map[string]any{
		"type":              "hello",
		"latest_seq":        h.srv.stats.MaxSeq(),
		"ping_interval_sec": cfg.PingIntervalSec,
		"popup_per_min":     cfg.PopupPerMin,
		"server_time":       now,
	}
	b, _ := json.Marshal(hello)
	select {
	case c.ctrl <- b:
	default:
	}

	h.srv.sse.Broadcast("device", map[string]any{"event": "online", "device_id": c.deviceID})
}

func (h *WSSHub) removeClient(c *wsClient) {
	h.mu.Lock()
	if set, ok := h.conns[c.deviceID]; ok {
		delete(set, c)
		if len(set) == 0 {
			delete(h.conns, c.deviceID)
		}
	}
	h.mu.Unlock()
}

func (c *wsClient) readLoop() {
	defer func() {
		c.hub.removeClient(c)
		c.close()
		c.hub.srv.sse.Broadcast("device", map[string]any{"event": "offline", "device_id": c.deviceID})
	}()

	readTimeout := func() time.Duration {
		sec := c.hub.srv.getSettings().PingIntervalSec
		d := time.Duration(sec) * time.Second * 7 / 2
		if d < 2*time.Minute {
			d = 2 * time.Minute
		}
		// 加少量抖动，避免多设备同时超时
		return d + time.Duration(time.Now().UnixNano()%30)*time.Second
	}

	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout()))
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout()))
		return nil
	})
	c.conn.SetPingHandler(func(appData string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout()))
		return c.conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})
	c.conn.SetReadLimit(2048) // 客户端只发 ACK/Ping，拒绝大包

	for {
		_, msg, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout()))

		var in struct {
			Type  string    `json:"type"`
			Seq   int64     `json:"seq"`
			Flags int       `json:"flags"`
			Via   int       `json:"via"`
			Items []ackItem `json:"items"`
		}
		if err := json.Unmarshal(msg, &in); err != nil {
			continue
		}
		switch in.Type {
		case "ack":
			if !c.hub.srv.auth.allowDevice(c.deviceID) {
				continue
			}
			via := in.Via
			if via == 0 {
				via = 1
			}
			if c.hub.srv.messageTargetsGroup(in.Seq, c.groupID) {
				c.hub.srv.stats.Record(c.deviceID, in.Seq, in.Flags, via)
			}
		case "ack_batch":
			if !c.hub.srv.auth.allowDevice(c.deviceID) {
				continue
			}
			items := in.Items
			if len(items) > 500 {
				items = items[:500]
			}
			seqs := make([]int64, len(items))
			for i, it := range items {
				seqs[i] = it.Seq
			}
			targets := c.hub.srv.messageSeqsForGroup(seqs, c.groupID)
			filtered := make([]ackItem, 0, len(items))
			for _, it := range items {
				if targets[it.Seq] {
					filtered = append(filtered, it)
				}
			}
			c.hub.srv.stats.RecordBatch(c.deviceID, filtered)
		case "ping":
			b, _ := json.Marshal(map[string]any{"type": "pong", "ts": time.Now().UnixMilli()})
			select {
			case c.ctrl <- b:
			default:
			}
		}
	}
}

func (c *wsClient) writeLoop() {
	defer func() {
		c.hub.removeClient(c)
		c.close()
	}()
	for {
		select {
		case <-c.done:
			return
		case data := <-c.ctrl:
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		case seq := <-c.send:
			cf, ok := c.hub.getFrame(int64(seq))
			if !ok {
				m, found := c.hub.srv.loadMessageBySeq(int64(seq))
				if !found {
					continue
				}
				cf = cachedFrame{data: c.hub.srv.marshalWireMessage(m), groups: c.hub.srv.messageTargetGroupSet(int64(seq))}
			}
			if _, allowed := cf.groups[c.groupID]; !allowed {
				continue
			}
			data := cf.data
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.TextMessage, data); err != nil {
				return
			}
		}
	}
}

func (h *WSSHub) cacheFrame(seq int64, data []byte, groupIDs []int64) {
	gs := make(map[int64]struct{}, len(groupIDs))
	for _, gid := range groupIDs {
		gs[gid] = struct{}{}
	}
	h.fmu.Lock()
	defer h.fmu.Unlock()
	if _, exists := h.frames[seq]; !exists {
		h.order = append(h.order, seq)
		if len(h.order) > 128 {
			old := h.order[0]
			h.order = h.order[1:]
			delete(h.frames, old)
		}
	}
	h.frames[seq] = cachedFrame{data: data, groups: gs}
}

func (h *WSSHub) getFrame(seq int64) (cachedFrame, bool) {
	h.fmu.Lock()
	defer h.fmu.Unlock()
	b, ok := h.frames[seq]
	return b, ok
}

// Notify 非阻塞按目标分组扇出：仅投递给属于目标分组的连接，慢消费者直接断开走 sync 补齐。
func (h *WSSHub) Notify(seq uint64, groupIDs []int64) {
	groupSet := make(map[int64]struct{}, len(groupIDs))
	for _, gid := range groupIDs {
		groupSet[gid] = struct{}{}
	}
	h.mu.RLock()
	var targets []*wsClient
	for _, set := range h.conns {
		for c := range set {
			if _, ok := groupSet[c.groupID]; ok {
				targets = append(targets, c)
			}
		}
	}
	h.mu.RUnlock()

	for _, c := range targets {
		select {
		case <-c.done:
		case c.send <- seq:
		default:
			c.close()
		}
	}
}

func (h *WSSHub) BroadcastConfig() {
	cfg := h.srv.getSettings()
	b, _ := json.Marshal(map[string]any{
		"type":              "config",
		"ping_interval_sec": cfg.PingIntervalSec,
		"popup_per_min":     cfg.PopupPerMin,
	})
	h.mu.RLock()
	defer h.mu.RUnlock()
	for _, set := range h.conns {
		for c := range set {
			select {
			case c.ctrl <- b:
			default:
			}
		}
	}
}

func (h *WSSHub) KickDevice(deviceID int64) {
	h.mu.RLock()
	var targets []*wsClient
	for c := range h.conns[deviceID] {
		targets = append(targets, c)
	}
	h.mu.RUnlock()
	for _, c := range targets {
		c.close()
	}
}

func (h *WSSHub) OnlineCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	n := 0
	for _, set := range h.conns {
		if len(set) > 0 {
			n++
		}
	}
	return n
}

func (h *WSSHub) IsOnline(deviceID int64) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.conns[deviceID]) > 0
}

func (h *WSSHub) CloseAll() {
	h.mu.RLock()
	var all []*wsClient
	for _, set := range h.conns {
		for c := range set {
			all = append(all, c)
		}
	}
	h.mu.RUnlock()
	for _, c := range all {
		c.close()
	}
	log.Printf("[wss] 已关闭 %d 条长连接", len(all))
}
