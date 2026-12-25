package model

const (
	FlagArrived   = 1
	FlagDisplayed = 2
	FlagClicked   = 4
	FlagDismissed = 8
)

type Message struct {
	Seq         int64  `json:"seq"`
	ID          string `json:"id"`
	Title       string `json:"title"`
	Body        string `json:"body"`
	Priority    int    `json:"priority"`
	Tag         string `json:"tag"`
	ClickURL    string `json:"click_url"`
	CreatedAt   int64  `json:"created_at"`
	APIKeyID    int64  `json:"api_key_id"`
	KeyLabel    string `json:"key_label,omitempty"`
	AcquiredVia int    `json:"-"`
}

type APIKeyRecord struct {
	ID          int64   `json:"id"`
	Prefix      string  `json:"prefix"`
	Label       string  `json:"label"`
	Enabled     bool    `json:"enabled"`
	RateLimit   float64 `json:"rate_limit"`
	Burst       int     `json:"burst"`
	DailyLimit  int     `json:"daily_limit"`
	IPAllowlist string  `json:"ip_allowlist"`
	GroupIDs    []int64 `json:"group_ids"`
	LastUsedAt  int64   `json:"last_used_at"`
	CreatedAt   int64   `json:"created_at"`

	SecretHash string `json:"-"`
}

type DeviceRecord struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	GroupID    int64  `json:"group_id"`
	GroupName  string `json:"group_name,omitempty"`
	Enabled    bool   `json:"enabled"`
	LastAckSeq int64  `json:"last_ack_seq"`
	LastSeenAt int64  `json:"last_seen_at"`
	CreatedAt  int64  `json:"created_at"`
	Online     bool   `json:"online"`
	Backlog    int64  `json:"backlog"`

	TokenHash string `json:"-"`
}

type DeviceGroup struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	IsDefault   bool   `json:"is_default"`
	CreatedAt   int64  `json:"created_at"`
	DeviceCount int64  `json:"device_count"`
	OnlineCount int64  `json:"online_count"`
	KeyCount    int64  `json:"key_count"`
}

type AckItem struct {
	Seq   int64 `json:"seq"`
	Flags int   `json:"flags"`
	Via   int   `json:"via"`
}
