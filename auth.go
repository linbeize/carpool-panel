package main

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"
)

const (
	adminName  = "admin"
	sessionAge = 12 * time.Hour
	maxFails   = 8192
)

var errLoginBusy = errors.New("当前登录请求较多，请稍后再试")

type flash struct {
	Msg, Err string
	Cred     *cred
}

type session struct {
	User, CSRF string
	Expires    time.Time
	NewTOTP    string // 正在设置、尚未确认的两步验证密钥
	Flash      *flash // POST 后重定向显示的一次性消息
	ctx        context.Context
	cancel     context.CancelFunc // 会话失效时一并关掉它打开的终端
}

type attempt struct {
	n     int
	until time.Time
}

// pendingLogin 是密码已通过、还差验证码的登录。
type pendingLogin struct {
	name  string
	until time.Time
	tries int
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func derive(pw, salt string) string {
	k, err := pbkdf2.Key(sha256.New, pw, []byte(salt), 200_000, 32)
	if err != nil {
		panic(err)
	}
	return hex.EncodeToString(k)
}

func hashPassword(pw string) string {
	salt := randHex(16)
	return salt + "$" + derive(pw, salt)
}

func checkPassword(stored, pw string) bool {
	salt, want, ok := strings.Cut(stored, "$")
	if !ok { // 用户不存在时也做一次等量计算，避免从耗时看出用户名
		salt = "x"
	}
	return subtle.ConstantTimeCompare([]byte(derive(pw, salt)), []byte(want)) == 1 && ok
}

// hashKey 用于随机生成的长密钥，不需要慢哈希。
func hashKey(k string) string {
	s := sha256.Sum256([]byte(k))
	return hex.EncodeToString(s[:])
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// ---------- 两步验证（RFC 6238） ----------

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func newTOTP() string {
	b := make([]byte, 20)
	rand.Read(b)
	return b32.EncodeToString(b)
}

func totpCode(secret string, step int64) string {
	key, err := b32.DecodeString(secret)
	if err != nil {
		return ""
	}
	m := hmac.New(sha1.New, key)
	binary.Write(m, binary.BigEndian, step)
	s := m.Sum(nil)
	o := s[len(s)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(s[o:])&0x7fffffff)%1_000_000)
}

// totpStep 返回验证码对应的时间步，允许前后各差 30 秒；不对或已用过返回 0。
func totpStep(secret, code string, last int64, now time.Time) int64 {
	code = strings.ReplaceAll(strings.TrimSpace(code), " ", "")
	for d := int64(-1); d <= 1; d++ {
		n := now.Unix()/30 + d
		if c := totpCode(secret, n); n > last && c != "" && same(c, code) {
			return n
		}
	}
	return 0
}

func totpQR(user, host, secret string) template.HTML {
	c, err := qr.Encode("otpauth://totp/"+url.PathEscape("拼车面板:"+user+"@"+host)+"?secret="+secret+"&issuer="+url.QueryEscape("拼车面板"), qr.M)
	if err != nil {
		return ""
	}
	var p strings.Builder
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if c.Black(x, y) {
				fmt.Fprintf(&p, "M%d %dh1v1h-1z", x+4, y+4)
			}
		}
	}
	n := c.Size + 8
	return template.HTML(fmt.Sprintf(`<svg class="qr" role="img" aria-label="两步验证二维码" viewBox="0 0 %d %d"><rect width="100%%" height="100%%" fill="#fff"/><path fill="#000" d="%s"/></svg>`, n, n, p.String()))
}

// ---------- 会话 ----------

func (w *Web) secure() bool { return strings.HasPrefix(w.cfg.PanelURL, "https://") }

func (w *Web) cookieName() string {
	if w.secure() {
		return "__Host-carpool"
	}
	return "carpool"
}

func (w *Web) setCookie(rw http.ResponseWriter, val string, age int) {
	http.SetCookie(rw, &http.Cookie{Name: w.cookieName(), Value: val, Path: "/", MaxAge: age,
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: w.secure()})
}

func (w *Web) session(r *http.Request) (string, *session) {
	c, err := r.Cookie(w.cookieName())
	if err != nil {
		return "", nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.sessions[c.Value]
	if s == nil {
		return "", nil
	}
	if time.Now().After(s.Expires) {
		w.endSession(c.Value)
		return "", nil
	}
	return c.Value, s
}

// 以下两个函数要求已持有 w.mu。
func (w *Web) endSession(id string) {
	if s := w.sessions[id]; s != nil {
		s.cancel()
		delete(w.sessions, id)
	}
}

func (w *Web) dropSessions(name, except string) {
	for id, s := range w.sessions {
		if s.User == name && id != except {
			w.endSession(id)
		}
	}
	for id, p := range w.pending {
		if p.name == name {
			delete(w.pending, id)
		}
	}
}

func (w *Web) setFlash(s *session, p page) {
	if p.Msg == "" && p.Err == "" && p.Cred == nil {
		return
	}
	w.mu.Lock()
	s.Flash = &flash{Msg: p.Msg, Err: p.Err, Cred: p.Cred}
	w.mu.Unlock()
}

// takeFlash 取出并清空一次性提示；局部自动刷新不消耗，避免抢走刚提交的密码卡片。
func (w *Web) takeFlash(s *session, r *http.Request) page {
	if r.Header.Get("X-Live") != "" {
		return page{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	f := s.Flash
	if f == nil {
		return page{}
	}
	s.Flash = nil
	return page{Msg: f.Msg, Err: f.Err, Cred: f.Cred}
}

func (w *Web) startSession(rw http.ResponseWriter, r *http.Request, name string) {
	id := randHex(32)
	ctx, cancel := context.WithTimeout(context.Background(), sessionAge)
	w.mu.Lock()
	w.sessions[id] = &session{User: name, CSRF: randHex(16), Expires: time.Now().Add(sessionAge), ctx: ctx, cancel: cancel}
	w.mu.Unlock()
	w.setCookie(rw, id, int(sessionAge.Seconds()))
	http.Redirect(rw, r, "/", http.StatusSeeOther)
}

// ---------- 登录 ----------

// clientKey 是限速用的来源。IPv6 按 /64 计，因为一个人通常拥有整段。
func (w *Web) clientKey(r *http.Request) string {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if w.cfg.TrustProxy { // 只信反代自己追加的最后一项；非合法 IP 时回退到 RemoteAddr
		if v := r.Header.Values("X-Forwarded-For"); len(v) > 0 {
			xs := strings.Split(v[len(v)-1], ",")
			if cand := strings.TrimSpace(xs[len(xs)-1]); net.ParseIP(cand) != nil {
				host = cand
			}
		}
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return host
}

func (w *Web) blocked(key string, limit int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.fails[key]
	return a != nil && a.n >= limit && time.Now().Before(a.until)
}

func (w *Web) fail(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	a := w.fails[key]
	if a == nil || now.After(a.until) {
		if a == nil && len(w.fails) >= maxFails {
			for k, v := range w.fails {
				if now.After(v.until) {
					delete(w.fails, k)
				}
			}
			if len(w.fails) >= maxFails { // 仍满时淘汰最早过期的一条，限制内存占用
				var oldest string
				var earliest time.Time
				for k, v := range w.fails {
					if oldest == "" || v.until.Before(earliest) {
						oldest, earliest = k, v.until
					}
				}
				delete(w.fails, oldest)
			}
		}
		a = &attempt{}
		w.fails[key] = a
	}
	a.n++
	a.until = now.Add(10 * time.Minute)
}

func (w *Web) verify(ctx context.Context, name, pw string) (bool, error) {
	w.mu.Lock()
	stored := ""
	if a := w.st.Accounts[name]; a != nil {
		stored = a.Hash
	}
	w.mu.Unlock()
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case w.kdf <- struct{}{}:
		defer func() { <-w.kdf }()
	case <-ctx.Done():
		return false, ctx.Err()
	case <-t.C:
		return false, errLoginBusy
	}
	return len(pw) <= 72 && checkPassword(stored, pw), nil
}

// useTOTP 核对验证码并记下已用的时间步，同一个码不能用两次。
func (w *Web) useTOTP(name, code string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.st.Accounts[name]
	if a == nil || a.TOTP == "" {
		return errors.New("账号没有开启两步验证")
	}
	n := totpStep(a.TOTP, code, a.TOTPStep, time.Now())
	if n == 0 {
		return errors.New("验证码不对或已用过，请等下一个")
	}
	a.TOTPStep = n
	return w.save()
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		if _, s := w.session(r); s != nil {
			http.Redirect(rw, r, "/", http.StatusSeeOther)
			return
		}
		w.render(rw, "login.html", page{Title: "登录"})
		return
	}
	key := w.clientKey(r)
	deny := func(code int, p page) {
		p.Title = "登录"
		rw.WriteHeader(code)
		w.render(rw, "login.html", p)
	}
	if w.blocked(key, 8) {
		deny(http.StatusTooManyRequests, page{Err: "失败次数过多，请 10 分钟后再试"})
		return
	}
	if tok := r.PostFormValue("pending"); tok != "" {
		w.mu.Lock()
		p := w.pending[tok]
		if p != nil {
			if p.tries++; p.tries > 5 || time.Now().After(p.until) {
				delete(w.pending, tok)
				p = nil
			}
		}
		w.mu.Unlock()
		if p == nil {
			deny(http.StatusUnauthorized, page{Err: "登录已超时，请重新输入密码"})
			return
		}
		if w.blocked("totp:"+p.name, 20) { // 防止换着 IP 猜验证码
			deny(http.StatusTooManyRequests, page{Err: "验证码错误次数过多，请 10 分钟后再试"})
			return
		}
		if err := w.useTOTP(p.name, r.PostFormValue("code")); err != nil {
			w.fail(key)
			w.fail("totp:" + p.name)
			log.Printf("登录失败 user=%q from=%s reason=totp", p.name, key)
			deny(http.StatusUnauthorized, page{Err: err.Error(), Pending: tok, LoginName: p.name})
			return
		}
		w.mu.Lock()
		delete(w.pending, tok)
		delete(w.fails, key)
		w.mu.Unlock()
		log.Printf("登录成功 user=%s from=%s", p.name, key)
		w.startSession(rw, r, p.name)
		return
	}
	name := r.PostFormValue("name")
	ok, err := w.verify(r.Context(), name, r.PostFormValue("password"))
	if err != nil {
		deny(http.StatusServiceUnavailable, page{Err: errLoginBusy.Error(), LoginName: name})
		return
	}
	if !ok {
		w.fail(key)
		log.Printf("登录失败 user=%q from=%s reason=password", name, key)
		deny(http.StatusUnauthorized, page{Err: "用户名或密码不对", LoginName: name})
		return
	}
	w.mu.Lock()
	a := w.st.Accounts[name]
	need := a != nil && a.TOTP != ""
	tok := randHex(32)
	if need {
		w.pending[tok] = &pendingLogin{name: name, until: time.Now().Add(5 * time.Minute)}
	} else {
		delete(w.fails, key)
	}
	w.mu.Unlock()
	if need {
		w.render(rw, "login.html", page{Title: "两步验证", Pending: tok, LoginName: name})
		return
	}
	log.Printf("登录成功 user=%s from=%s", name, key)
	w.startSession(rw, r, name)
}

func (w *Web) sweep() {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	for k, s := range w.sessions {
		if now.After(s.Expires) {
			w.endSession(k)
		}
	}
	for k, a := range w.fails {
		if now.After(a.until) {
			delete(w.fails, k)
		}
	}
	for k, p := range w.pending {
		if now.After(p.until) {
			delete(w.pending, k)
		}
	}
}
