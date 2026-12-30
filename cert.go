package main

import (
	"crypto/tls"
	"log"
	"os"
	"sync"
	"time"
)

// certLoader 在证书文件更新后自动换用新证书，续期无需重启（重启会让所有人掉线）。
type certLoader struct {
	cert, key string
	mu        sync.Mutex
	checked   time.Time
	mod       time.Time
	cur       *tls.Certificate
}

func (c *certLoader) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cur != nil && time.Since(c.checked) < time.Minute {
		return c.cur, nil
	}
	c.checked = time.Now()
	st, err := os.Stat(c.cert)
	if err == nil && (c.cur == nil || !st.ModTime().Equal(c.mod)) {
		var n tls.Certificate
		if n, err = tls.LoadX509KeyPair(c.cert, c.key); err == nil {
			c.cur, c.mod = &n, st.ModTime()
		}
	}
	if c.cur != nil { // 新证书读取失败时继续用旧的，下次再试
		if err != nil {
			log.Printf("重新加载证书失败: %v", err)
		}
		return c.cur, nil
	}
	return nil, err
}
