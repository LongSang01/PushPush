package cert

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"sync"
	"time"
)

// CertReloader 支持自定义证书路径与 mtime 变化自动热加载（不中断现有 WSS）。
type CertReloader struct {
	certFile string
	keyFile  string

	mu      sync.Mutex
	cert    *tls.Certificate
	certMod time.Time
	keyMod  time.Time
}

func NewCertReloader(certFile, keyFile string) *CertReloader {
	r := &CertReloader{certFile: certFile, keyFile: keyFile}
	_, _ = r.load()
	return r
}

func (r *CertReloader) load() (*tls.Certificate, error) {
	return r.loadInternal(false, true)
}

func (r *CertReloader) loadInternal(force, keepOldOnError bool) (*tls.Certificate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ci, err1 := os.Stat(r.certFile)
	ki, err2 := os.Stat(r.keyFile)
	if err1 != nil || err2 != nil {
		if keepOldOnError && r.cert != nil {
			return r.cert, nil
		}
		return nil, errors.New("证书或私钥文件不可访问")
	}
	if !force && r.cert != nil && ci.ModTime().Equal(r.certMod) && ki.ModTime().Equal(r.keyMod) {
		return r.cert, nil
	}
	c, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		if keepOldOnError && r.cert != nil {
			return r.cert, nil // 文件正在替换写入中时沿用旧证书
		}
		return nil, err
	}
	r.cert = &c
	r.certMod = ci.ModTime()
	r.keyMod = ki.ModTime()
	return r.cert, nil
}

func (r *CertReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return r.load()
}

func (r *CertReloader) Reload() error {
	// 手动重载强制绕过 mtime 缓存；失败时保留旧证书与旧 mtime，由下一次 GetCertificate 自动重试
	_, err := r.loadInternal(true, false)
	return err
}

type CertInfo struct {
	Enabled  bool     `json:"enabled"`
	CertFile string   `json:"cert_file,omitempty"`
	KeyFile  string   `json:"key_file,omitempty"`
	Subject  string   `json:"subject,omitempty"`
	Issuer   string   `json:"issuer,omitempty"`
	DNSNames []string `json:"dns_names,omitempty"`
	NotAfter string   `json:"not_after,omitempty"`
	DaysLeft int      `json:"days_left"`
}

func (r *CertReloader) Info() CertInfo {
	info := CertInfo{Enabled: true, CertFile: r.certFile, KeyFile: r.keyFile}
	c, err := r.load()
	if err != nil || len(c.Certificate) == 0 {
		return info
	}
	der := c.Certificate[0]
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if block, _ := pem.Decode(pemBytes); block != nil {
		if x, err := x509.ParseCertificate(block.Bytes); err == nil {
			info.Subject = x.Subject.CommonName
			if len(x.Subject.Organization) > 0 {
				info.Subject = x.Subject.Organization[0] + " (" + x.Subject.CommonName + ")"
			}
			info.Issuer = x.Issuer.CommonName
			info.DNSNames = x.DNSNames
			info.NotAfter = x.NotAfter.Format("2006-01-02 15:04:05")
			info.DaysLeft = int(time.Until(x.NotAfter).Hours() / 24)
		}
	}
	return info
}
