package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"pushpush/internal/config"
)

func EnsurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(dir, 0o700)
}

func EnsurePrivateFile(path string) error {
	return os.Chmod(path, 0o600)
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func RandomHex(n int) string {
	return hex.EncodeToString(randomBytes(n))
}

// GenerateToken 返回完整 token、用于索引的公开前缀、SHA-256 哈希。
// kind 为 "sk_live" 或 "dt"。
func GenerateToken(kind string) (full, prefix, hash string) {
	full = kind + "_" + base64.RawURLEncoding.EncodeToString(randomBytes(32))
	prefixLen := 15
	if kind == "dt" {
		prefixLen = 11
	}
	prefix = full[:prefixLen]
	hash = HashSecret(full)
	return
}

func HashSecret(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func HashEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Argon2id 参数（19 MiB, t=2, p=1）。
const (
	argonMem    uint32 = 19 * 1024
	argonTime   uint32 = 2
	argonLanes  uint8  = 1
	argonKeyLen        = 32
)

// argonSem 全局 Argon2id 并发槽位上限。
var argonSem = make(chan struct{}, 3)

func HashPassword(pw string) (string, error) {
	argonSem <- struct{}{}
	defer func() { <-argonSem }()
	salt := randomBytes(16)
	dk := argon2.IDKey([]byte(pw), salt, argonTime, argonMem, argonLanes, argonKeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMem, argonTime, argonLanes, b64.EncodeToString(salt), b64.EncodeToString(dk)), nil
}

func VerifyPassword(encoded, pw string) bool {
	argonSem <- struct{}{}
	defer func() { <-argonSem }()
	return verifyPasswordInner(encoded, pw)
}

// TryVerifyPassword 非阻塞获取 Argon2 槽位；槽位满时 acquired=false，调用方应立即返回 429 而非排队或计为密码错误。
func TryVerifyPassword(encoded, pw string) (ok, acquired bool) {
	select {
	case argonSem <- struct{}{}:
		defer func() { <-argonSem }()
		return verifyPasswordInner(encoded, pw), true
	default:
		return false, false
	}
}

func verifyPasswordInner(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m uint32
	var t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	if m < 1024 || m > 64*1024 || t < 1 || t > 10 || p < 1 || p > 4 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	dk := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(expected)))
	return subtle.ConstantTimeCompare(dk, expected) == 1
}

// RFC 6238 TOTP（标准默认 HMAC-SHA-1，6 位，30 秒步长，兼容 Google Authenticator/Aegis 等默认配置）
func GenerateTOTPSecret() string {
	return strings.TrimRight(base32.StdEncoding.EncodeToString(randomBytes(20)), "=")
}

func TOTPAt(secret string, t time.Time) (string, error) {
	return totpStepCode(secret, t.Unix()/30)
}

func totpStepCode(secret string, counter int64) (string, error) {
	s := strings.ToUpper(strings.TrimRight(strings.TrimSpace(secret), "="))
	pad := (8 - len(s)%8) % 8
	s += strings.Repeat("=", pad)
	key, err := base32.StdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	buf := make([]byte, 8)
	c := uint64(counter)
	for i := 7; i >= 0; i-- {
		buf[i] = byte(c)
		c >>= 8
	}
	mac := hmac.New(sha1.New, key)
	mac.Write(buf)
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := (uint32(sum[offset])&0x7f)<<24 | uint32(sum[offset+1])<<16 | uint32(sum[offset+2])<<8 | uint32(sum[offset+3])
	return fmt.Sprintf("%06d", code%1000000), nil
}

// VerifyTOTPStep 校验 TOTP 并返回命中的时间步，允许 ±1 步时钟偏移。
func VerifyTOTPStep(secret, code string, now time.Time) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != 6 || secret == "" {
		return 0, false
	}
	cur := now.Unix() / 30
	for _, delta := range []int64{0, -1, 1} {
		step := cur + delta
		if step < 0 {
			continue
		}
		c, err := totpStepCode(secret, step)
		if err == nil && hmac.Equal([]byte(c), []byte(code)) {
			return step, true
		}
	}
	return 0, false
}

func VerifyTOTP(secret, code string) bool {
	_, ok := VerifyTOTPStep(secret, code, time.Now())
	return ok
}

// 真实客户端 IP：仅在非直连 TLS 模式且对端属于 trusted_proxies 时才信任代理头。
func ClientIP(r *http.Request, cfg *config.Config) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer := net.ParseIP(host)
	if cfg.IsTLS() || !cfg.IsTrustedProxy(peer) {
		return host
	}
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			ipStr := strings.TrimSpace(parts[i])
			ip := net.ParseIP(ipStr)
			if ip == nil {
				break
			}
			if !cfg.IsTrustedProxy(ip) || i == 0 {
				return ip.String()
			}
		}
	}
	if xr := strings.TrimSpace(r.Header.Get("X-Real-IP")); xr != "" {
		if ip := net.ParseIP(xr); ip != nil {
			return ip.String()
		}
	}
	return host
}

func IPAllowed(list, ipStr string) bool {
	list = strings.TrimSpace(list)
	if list == "" {
		return true
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if strings.Contains(item, "/") {
			if _, n, err := net.ParseCIDR(item); err == nil && n.Contains(ip) {
				return true
			}
		} else if p := net.ParseIP(item); p != nil && p.Equal(ip) {
			return true
		}
	}
	return false
}

type FailLimiter struct {
	mu        sync.Mutex
	maxSize   int
	entries   map[string]*failEntry
	lastClean time.Time
}

type failEntry struct {
	count    int
	windowAt time.Time
	lockedTo time.Time
}

func NewFailLimiter() *FailLimiter {
	return &FailLimiter{maxSize: 10000, entries: make(map[string]*failEntry), lastClean: time.Now()}
}

func (f *FailLimiter) cleanLocked(now time.Time, window time.Duration) {
	if now.Sub(f.lastClean) < 30*time.Second {
		return
	}
	f.lastClean = now
	for k, e := range f.entries {
		if now.Sub(e.windowAt) > window*4 && now.After(e.lockedTo) {
			delete(f.entries, k)
		}
	}
}

func (f *FailLimiter) evictOneLocked() {
	for k := range f.entries {
		delete(f.entries, k)
		return
	}
}

func (f *FailLimiter) Allow(key string, maxFails int, window, lockDur time.Duration) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	f.cleanLocked(now, window)
	e, ok := f.entries[key]
	if !ok {
		if len(f.entries) >= f.maxSize {
			f.evictOneLocked()
		}
		e = &failEntry{windowAt: now}
		f.entries[key] = e
	}
	if now.Before(e.lockedTo) {
		return false
	}
	if now.Sub(e.windowAt) > window {
		e.count = 0
		e.windowAt = now
	}
	return e.count < maxFails
}

func (f *FailLimiter) RecordFail(key string, maxFails int, window, lockDur time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	f.cleanLocked(now, window)
	e, ok := f.entries[key]
	if !ok {
		if len(f.entries) >= f.maxSize {
			f.evictOneLocked()
		}
		e = &failEntry{windowAt: now}
		f.entries[key] = e
	}
	if now.Sub(e.windowAt) > window {
		e.count = 0
		e.windowAt = now
	}
	e.count++
	if e.count >= maxFails {
		e.lockedTo = now.Add(lockDur)
		e.count = 0
		e.windowAt = now
	}
}

func (f *FailLimiter) Reset(key string) {
	f.mu.Lock()
	delete(f.entries, key)
	f.mu.Unlock()
}

// TruncateUTF8Bytes 按字节上限截断字符串，且不切断多字节 UTF-8 字符。
func TruncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.ValidString(s[:maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes]
}

func ParseIntDefault(s string, def int) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}
