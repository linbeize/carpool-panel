package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertReload(t *testing.T) {
	dir := t.TempDir()
	c := &certLoader{cert: filepath.Join(dir, "c"), key: filepath.Join(dir, "k")}
	if _, err := c.get(nil); err == nil {
		t.Fatal("缺少证书应报错")
	}
	put := func(serial int64, mod time.Time) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tm := &x509.Certificate{SerialNumber: big.NewInt(serial), NotAfter: time.Now().Add(time.Hour)}
		der, _ := x509.CreateCertificate(rand.Reader, tm, tm, &key.PublicKey, key)
		kb, _ := x509.MarshalPKCS8PrivateKey(key)
		os.WriteFile(c.key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0600)
		os.WriteFile(c.cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
		os.Chtimes(c.cert, mod, mod)
	}
	serial := func() int64 {
		c.checked = time.Time{}
		x, err := c.get(nil)
		if err != nil {
			t.Fatal(err)
		}
		l, _ := x509.ParseCertificate(x.Certificate[0])
		return l.SerialNumber.Int64()
	}
	now := time.Now()
	put(1, now)
	if serial() != 1 {
		t.Error("首次加载")
	}
	put(2, now.Add(time.Minute))
	if serial() != 2 {
		t.Error("没有换用新证书")
	}
	os.WriteFile(c.cert, []byte("broken"), 0600)
	if serial() != 2 {
		t.Error("坏证书应保留旧的")
	}
}
