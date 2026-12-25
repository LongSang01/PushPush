package cert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertReloadKeepsOldCertOnFailure(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := writeSelfSignedCert(t, dir)
	r := NewCertReloader(certFile, keyFile)
	orig, err := r.GetCertificate(nil)
	if err != nil || orig == nil {
		t.Fatalf("初始证书加载失败: %v", err)
	}
	r.mu.Lock()
	origMod := r.certMod
	r.mu.Unlock()

	if err := os.WriteFile(certFile, []byte("not a valid pem certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certFile, future, future)

	if err := r.Reload(); err == nil {
		t.Fatal("坏证书 Reload 必须返回错误")
	}
	got, err := r.GetCertificate(nil)
	if err != nil || got == nil {
		t.Fatalf("Reload 失败后 GetCertificate 应回退旧证书: %v", err)
	}
	if !bytes.Equal(got.Certificate[0], orig.Certificate[0]) {
		t.Fatal("Reload 失败后证书被替换，未保留旧证书")
	}
	r.mu.Lock()
	sameMod := r.certMod.Equal(origMod)
	r.mu.Unlock()
	if !sameMod {
		t.Fatal("Reload 失败后旧 certMod 不应被更新")
	}
}

func writeSelfSignedCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	certFile := filepath.Join(dir, "tls-cert.crt")
	keyFile := filepath.Join(dir, "tls-secret.bin")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(priv)
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}
