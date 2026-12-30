package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestTOTP(t *testing.T) {
	secret := b32.EncodeToString([]byte("12345678901234567890")) // RFC 6238 附录 B
	for at, want := range map[int64]string{59: "287082", 1111111109: "081804", 20000000000: "353130"} {
		if c := totpCode(secret, at/30); c != want {
			t.Errorf("%d: %s", at, c)
		}
	}
	now := time.Unix(1111111109, 0)
	n := totpStep(secret, "081 804", 0, now)
	if n == 0 || totpStep(secret, "081804", n, now) != 0 {
		t.Error("应接受一次且只接受一次")
	}
	if totpStep(secret, "081804", 0, now.Add(2*time.Minute)) != 0 || totpStep("", "", 0, now) != 0 {
		t.Error("接受了过期或空的验证码")
	}
	if q := string(totpQR("admin", "x.com", secret)); !strings.Contains(q, "<path") {
		t.Error("没有二维码")
	}
}

// rig 是一个主控加若干假车辆。
type rig struct {
	t   *testing.T
	w   *Web
	srv *httptest.Server
}

type fakeCar struct {
	id, key string
	mu      sync.Mutex
	got     []Request
	users   []UserView
	ws      *websocket.Conn
	fail    string // 对所有操作返回的错误
}

func (c *fakeCar) ops() []Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

func newRig(t *testing.T) *rig {
	w, err := newWeb(Config{MasterState: filepath.Join(t.TempDir(), "m.json")})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(w)
	t.Cleanup(func() {
		srv.Close()
		wait(t, "车辆连接收尾", func() bool { // 断线时还会写一次状态文件，写完才能清理目录
			w.mu.Lock()
			defer w.mu.Unlock()
			done := true
			for _, lv := range w.live {
				if lv.link != nil {
					done = false
					go lv.link.ws.CloseNow() // 有的测试没有主动断开车辆
				}
			}
			return done
		})
	})
	w.cfg.PanelURL = srv.URL
	w.st.Accounts[adminName] = &Account{Hash: hashPassword("adminpass123")}
	return &rig{t, w, srv}
}

func bearer(k string) *websocket.DialOptions {
	return &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + k}}}
}

func wait(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 300; i++ {
		if f() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("等不到: " + what)
}

func (r *rig) online(id string) bool {
	r.w.mu.Lock()
	defer r.w.mu.Unlock()
	return r.w.live[id] != nil && r.w.live[id].link != nil
}

func (r *rig) addCar(name string, users ...string) *fakeCar {
	id, code, err := r.w.newCode("", name)
	if err != nil {
		r.t.Fatal(err)
	}
	c := &fakeCar{id: id}
	for _, u := range users {
		c.users = append(c.users, UserView{User: User{Name: u, Limits: okLimits, Events: []Event{{"12-29 14:41", "python3", 147, "超出个人内存额度"}}}})
	}
	resp, err := http.Post(r.srv.URL+"/api/enroll", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	if err != nil || resp.StatusCode != 200 {
		r.t.Fatal(err, resp)
	}
	var out struct{ Key string }
	json.NewDecoder(resp.Body).Decode(&out)
	c.key = out.Key
	if again, _ := http.Post(r.srv.URL+"/api/enroll", "application/json", strings.NewReader(`{"code":"`+code+`"}`)); again.StatusCode != 403 {
		r.t.Error("接入码可以用两次")
	}
	r.connect(c)
	return c
}

func (r *rig) connect(c *fakeCar) {
	ws, _, err := websocket.Dial(context.Background(), r.srv.URL+"/api/agent", bearer(c.key))
	if err != nil {
		r.t.Fatal(err)
	}
	c.ws = ws
	r.t.Cleanup(func() { ws.CloseNow() })
	go func() {
		for {
			var f frame
			if wsjson.Read(context.Background(), ws, &f) != nil {
				return
			}
			if f.Req == nil {
				continue
			}
			res := Response{Host: Host{SwapMB: 231, PoolMB: 256, SSHHost: "car.example", SSHPort: 22}}
			c.mu.Lock()
			res.Error = c.fail
			switch q := *f.Req; q.Op {
			case "list":
				res.Users, res.Error = c.users, ""
			case "getkeys":
			case "tty":
				c.got = append(c.got, q)
				go func() {
					t, _, err := websocket.Dial(context.Background(), r.srv.URL+"/api/agent/tty/"+q.TTY, bearer(c.key))
					for err == nil { // 原样送回
						var ty websocket.MessageType
						var b []byte
						if ty, b, err = t.Read(context.Background()); err == nil {
							err = t.Write(context.Background(), ty, append([]byte("echo:"), b...))
						}
					}
				}()
			default:
				c.got = append(c.got, q)
			}
			c.mu.Unlock()
			wsjson.Write(context.Background(), ws, frame{ID: f.ID, Res: &res})
		}
	}()
	wait(r.t, "车辆上线", func() bool { return r.online(c.id) })
}

type browser struct {
	r    *rig
	c    *http.Client
	csrf string
}

func (r *rig) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{r: r, c: &http.Client{Jar: jar}}
}

func (b *browser) do(path string, f url.Values) (int, string) {
	var resp *http.Response
	var err error
	if f == nil {
		resp, err = b.c.Get(b.r.srv.URL + path)
	} else {
		if f.Get("csrf") == "" {
			f.Set("csrf", b.csrf)
		}
		resp, err = b.c.PostForm(b.r.srv.URL+path, f)
	}
	if err != nil {
		b.r.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(string(body)); m != nil {
		b.csrf = m[1]
	}
	return resp.StatusCode, string(body)
}

func (r *rig) login(n, p string) *browser {
	b := r.browser()
	if code, body := b.do("/login", url.Values{"name": {n}, "password": {p}}); code != 200 || b.csrf == "" {
		r.t.Fatal("登录失败", n, code, body)
	}
	return b
}

func (b *browser) ws(path string) (*websocket.Conn, *http.Response, error) {
	return websocket.Dial(context.Background(), b.r.srv.URL+path, &websocket.DialOptions{HTTPClient: b.c})
}

func limitForm(v url.Values) url.Values {
	for k, x := range map[string]string{"mem": "64", "disk": "512", "tasks": "64", "weight": "100", "quota": "0", "up": "0", "traffic": "0", "io": "20"} {
		v.Set(k, x)
	}
	return v
}

func TestAuthorization(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a, b := r.addCar("甲车", "alice", "bobby"), r.addCar("乙车", "bobby")
	r.w.st.Accounts["alice"], r.w.st.Accounts["bobby"] = &Account{Hash: hashPassword("alicepass123")}, &Account{Hash: hashPassword("bobbypass123")}
	r.w.st.Cars[a.id].Seats, r.w.st.Cars[b.id].Seats = []string{"alice", "bobby"}, []string{"bobby"}

	for _, p := range []string{"/", "/car/" + a.id, "/security", "/tty/" + a.id + "/alice"} {
		if _, body := r.browser().do(p, nil); !strings.Contains(body, "登录拼车面板") {
			t.Error("未登录可访问", p)
		}
	}
	if _, resp, err := r.browser().ws("/ws/" + a.id + "/alice"); err == nil || resp.StatusCode != 401 {
		t.Error("未登录可开终端")
	}

	al := r.login("alice", "alicepass123")
	_, body := al.do("/", nil) // 只有一个车位，直接显示
	if !strings.Contains(body, "<b>python3</b> 超出个人内存额度（147 MB）") || strings.Contains(body, "bobby") || !strings.Contains(body, "</html>") {
		t.Error("车友页不对", body)
	}
	for _, p := range []string{"/car/" + b.id, "/tty/" + b.id + "/alice", "/tty/" + a.id + "/bobby", "/car/nope"} {
		if code, _ := al.do(p, nil); code != 404 {
			t.Error("越权页面", p, code)
		}
	}
	for _, p := range []string{"/ws/" + a.id + "/bobby", "/ws/" + b.id + "/bobby", "/ws/" + b.id + "/alice"} {
		if _, resp, err := al.ws(p); err == nil || resp.StatusCode != 404 {
			t.Error("越权终端", p)
		}
	}
	if code, _ := al.do("/action", url.Values{"op": {"restart"}, "car": {a.id}, "csrf": {"bad"}}); code != 403 || len(a.ops()) != 0 {
		t.Error("CSRF 不对仍执行")
	}
	al.do("/action", url.Values{"op": {"restart"}, "car": {a.id}, "name": {"bobby"}})
	if g := a.ops(); len(g) != 1 || g[0].Name != "alice" {
		t.Error("车友操作了别人", g)
	}
	for _, op := range []string{"create", "update", "delete", "suspend", "resume", "reset", "reset_traffic", "link", "addcar", "delcar", "rejoin", "renamecar", "unseat", "list", "password", "tty"} {
		al.do("/action", limitForm(url.Values{"op": {op}, "car": {a.id}, "name": {"alice"}, "confirm": {"甲车"}, "carname": {"x"}}))
	}
	al.do("/action", url.Values{"op": {"restart"}, "car": {b.id}})
	if len(a.ops()) != 1 || len(b.ops()) != 0 || len(r.w.st.Cars) != 2 || r.w.st.Cars[a.id].Name != "甲车" || len(r.w.st.Codes) != 0 {
		t.Error("车友执行了管理操作", a.ops(), b.ops())
	}

	_, body = r.login("bobby", "bobbypass123").do("/", nil)
	if !strings.Contains(body, "甲车") || !strings.Contains(body, "乙车") || strings.Contains(body, "alice") {
		t.Error("多车位页不对")
	}

	ad := r.login(adminName, "adminpass123")
	if _, body = ad.do("/", nil); !strings.Contains(body, "甲车") || !strings.Contains(body, "建议") || !strings.Contains(body, "</html>") {
		t.Error("总览不对")
	}
	if _, body = ad.do("/car/"+a.id, nil); !strings.Contains(body, "已压缩内存") || !strings.Contains(body, "/tty/"+a.id+"/bobby") || !strings.Contains(body, "</html>") {
		t.Error("管理页渲染不完整")
	}
	ad.do("/action", url.Values{"op": {"delete"}, "car": {a.id}, "name": {"alice"}, "confirm": {"no"}})
	if len(a.ops()) != 1 {
		t.Error("未确认就删除")
	}
	// 跨站发起的 WebSocket
	if _, _, err := websocket.Dial(context.Background(), r.srv.URL+"/ws/"+a.id+"/alice", &websocket.DialOptions{HTTPClient: ad.c, HTTPHeader: http.Header{"Origin": {"https://evil.example"}}}); err == nil {
		t.Error("接受了跨站终端连接")
	}
	for i := 0; i < 8; i++ {
		r.browser().do("/login", url.Values{"name": {"admin"}, "password": {"x"}})
	}
	if code, _ := r.browser().do("/login", url.Values{"name": {"admin"}, "password": {"adminpass123"}}); code != 429 {
		t.Error("没有登录限速")
	}
}

func TestSeats(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a, b := r.addCar("甲车"), r.addCar("乙车", "stray")
	ad := r.login(adminName, "adminpass123")
	form := func(op string, c *fakeCar, kv ...string) string {
		v := limitForm(url.Values{"op": {op}, "car": {c.id}, "name": {"carol"}})
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		_, body := ad.do("/action", v)
		return body
	}
	body := form("create", a)
	pw := a.ops()[0].Password
	if !strings.Contains(body, "密码: "+pw) || !strings.Contains(body, "ssh -p 22 carol@car.example") {
		t.Error("没有显示登录信息", body)
	}
	r.login("carol", pw)
	if body = form("create", b); !strings.Contains(body, "已有账号 carol") || len(b.ops()) != 0 {
		t.Error("同名账号没有要求确认")
	}
	form("create", b, "existing", "1")
	if len(b.ops()) != 1 || b.ops()[0].Password == pw || !r.w.hasSeat(b.id, "carol") {
		t.Error("没有加上第二个车位")
	}
	r.login("carol", pw) // 面板密码不变

	cb := r.login("carol", pw)
	cb.do("/action", url.Values{"op": {"chpass"}, "old": {pw}, "password": {"brandnewpass1"}})
	if x := a.ops(); x[len(x)-1].Password != "brandnewpass1" || b.ops()[1].Password != "brandnewpass1" {
		t.Error("密码没有同步到两辆车")
	}
	b.ws.CloseNow()
	wait(t, "离线", func() bool { return !r.online(b.id) })
	if _, body = cb.do("/action", url.Values{"op": {"chpass"}, "old": {"brandnewpass1"}, "password": {"brandnewpass2"}}); !strings.Contains(body, "乙车（车辆离线") {
		t.Error("没有说明哪辆车没改成")
	}
	if body = form("suspend", b); !strings.Contains(body, "车辆离线，操作没有执行") {
		t.Error("离线时没有报错")
	}
	form("delete", b, "confirm", "carol")
	if !r.w.hasSeat(b.id, "carol") {
		t.Error("离线删除不应丢掉车位")
	}
	r.connect(b)

	if body = form("link", b, "name", "stray"); !strings.Contains(body, "已为 stray 建立面板账号") || r.w.st.Accounts["stray"] == nil {
		t.Error("关联失败")
	}
	a.mu.Lock()
	a.fail = "系统里已有同名用户"
	a.mu.Unlock()
	form("create", a, "name", "dave")
	if r.w.st.Accounts["dave"] != nil || r.w.hasSeat(a.id, "dave") {
		t.Error("车辆开通失败却建了账号")
	}
	a.mu.Lock()
	a.fail = ""
	a.mu.Unlock()

	form("delete", a, "confirm", "carol")
	if r.w.st.Accounts["carol"] == nil {
		t.Error("还有车位时不应删账号")
	}
	form("delcar", b, "confirm", "乙车")
	if r.w.st.Accounts["carol"] != nil || r.w.st.Accounts["stray"] != nil || r.w.st.Cars[b.id] != nil {
		t.Error("移除车辆后没有清理账号")
	}
	if code, _ := cb.do("/", nil); code != 200 || len(r.w.sessions) != 1 {
		t.Error("账号删除后会话还在", len(r.w.sessions))
	}
	if _, resp, err := websocket.Dial(context.Background(), r.srv.URL+"/api/agent", bearer(b.key)); err == nil || resp.StatusCode != 401 {
		t.Error("移除后的钥匙仍可用")
	}
	st, err := loadState(r.w.cfg.MasterState)
	if err != nil || len(st.Cars) != 1 || len(st.Accounts) != 1 {
		t.Error("没有存盘", st, err)
	}
}

func TestAccountsPage(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a, b := r.addCar("甲车", "alice"), r.addCar("乙车", "alice", "stray")
	r.w.st.Accounts["alice"] = &Account{Hash: hashPassword("alicepass123"), TOTP: "AAAA"}
	r.w.st.Cars[a.id].Seats, r.w.st.Cars[b.id].Seats = []string{"alice"}, []string{"alice"}
	ad := r.login(adminName, "adminpass123")
	acct := func(op, name string, kv ...string) string {
		v := limitForm(url.Values{"op": {op}, "name": {name}, "from": {"accounts"}})
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		_, body := ad.do("/action", v)
		return body
	}
	_, body := ad.do("/accounts", nil)
	for _, w := range []string{"甲车", "乙车", "stray", "已开两步验证", "</html>"} {
		if !strings.Contains(body, w) {
			t.Error("账号页缺少", w)
		}
	}
	hash := r.w.st.Accounts[adminName].Hash
	for _, op := range []string{"reset", "totp_reset", "suspend", "delete"} {
		if body = acct(op, adminName, "confirm", adminName); !strings.Contains(body, "账号不存在") {
			t.Error("可以对管理员执行", op)
		}
	}
	if r.w.st.Accounts[adminName].Hash != hash {
		t.Error("管理员密码被改了")
	}
	if acct("totp_reset", "alice"); r.w.st.Accounts["alice"].TOTP != "" {
		t.Error("没有关闭两步验证")
	}
	al := r.login("alice", "alicepass123")
	if code, _ := al.do("/accounts", nil); code != 404 {
		t.Error("车友能看账号页", code)
	}
	n := len(a.ops())
	al.do("/action", url.Values{"op": {"delete"}, "from": {"accounts"}, "name": {"alice"}, "confirm": {"alice"}})
	if len(a.ops()) != n || r.w.st.Accounts["alice"] == nil {
		t.Error("车友能执行账号操作")
	}
	if acct("suspend", "alice"); len(a.ops()) != 1 || len(b.ops()) != 1 || b.ops()[0].Op != "suspend" {
		t.Error("没有在所有车停用", a.ops(), b.ops())
	}
	if body = acct("create", "newbie", "car", a.id); !strings.Contains(body, "已开通 newbie") || !strings.Contains(body, "/accounts") || r.w.st.Accounts["newbie"] == nil {
		t.Error("账号页开通失败")
	}
	b.ws.CloseNow()
	wait(t, "离线", func() bool { return !r.online(b.id) })
	n = len(a.ops())
	if body = acct("delete", "alice", "confirm", "alice"); !strings.Contains(body, "没有删除任何内容：乙车") || len(a.ops()) != n {
		t.Error("有车离线时仍删除了一部分")
	}
	r.connect(b)
	if acct("delete", "alice", "confirm", "no"); len(a.ops()) != n {
		t.Error("未确认就删除")
	}
	if acct("delete", "alice", "confirm", "alice"); r.w.st.Accounts["alice"] != nil || len(r.w.st.Cars[b.id].Seats) != 0 {
		t.Error("没有删干净")
	}
}

func TestRejoinRevokesOldKey(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	c := r.addCar("甲车")
	_, code, _ := r.w.newCode(c.id, "")
	http.Post(r.srv.URL+"/api/enroll", "application/json", strings.NewReader(`{"code":"`+code+`"}`))
	wait(t, "旧连接断开", func() bool { return !r.online(c.id) })
	if _, _, err := websocket.Dial(context.Background(), r.srv.URL+"/api/agent", bearer(c.key)); err == nil {
		t.Error("旧钥匙仍可用")
	}
}

func TestTwoStep(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	b, other := r.login(adminName, "adminpass123"), r.login(adminName, "adminpass123")
	_, body := b.do("/security", nil)
	secret := regexp.MustCompile(`<pre id="totp">([A-Z2-7]+)</pre>`).FindStringSubmatch(body)[1]
	now := time.Now().Unix() / 30
	b.do("/action", url.Values{"op": {"totp_on"}, "old": {"wrong"}, "code": {totpCode(secret, now)}})
	if r.w.st.Accounts[adminName].TOTP != "" {
		t.Fatal("密码不对也能开启")
	}
	b.do("/action", url.Values{"op": {"totp_on"}, "old": {"adminpass123"}, "code": {totpCode(secret, now-1)}})
	if r.w.st.Accounts[adminName].TOTP != secret {
		t.Fatal("没有开启")
	}
	if _, body := other.do("/", nil); !strings.Contains(body, "登录拼车面板") {
		t.Error("其他会话没有退出")
	}
	n := r.browser()
	_, body = n.do("/login", url.Values{"name": {"admin"}, "password": {"adminpass123"}})
	tok := regexp.MustCompile(`name="pending" value="([0-9a-f]+)"`).FindStringSubmatch(body)[1]
	if _, body := n.do("/", nil); !strings.Contains(body, "登录拼车面板") {
		t.Error("没输验证码就进去了")
	}
	if code, _ := n.do("/login", url.Values{"pending": {tok}, "code": {"000000"}}); code != 401 {
		t.Error("错误验证码", code)
	}
	if code, _ := n.do("/login", url.Values{"pending": {tok}, "code": {totpCode(secret, now-1)}}); code != 401 {
		t.Error("验证码可以重复使用")
	}
	if _, body := n.do("/login", url.Values{"pending": {tok}, "code": {totpCode(secret, now)}}); !strings.Contains(body, "车辆") {
		t.Error("正确验证码登录失败")
	}
}

func TestTerminalPipe(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a, b := r.addCar("甲车", "alice"), r.addCar("乙车")
	r.w.st.Accounts["alice"] = &Account{Hash: hashPassword("alicepass123")}
	r.w.st.Cars[a.id].Seats = []string{"alice"}
	al := r.login("alice", "alicepass123")
	ctx := context.Background()
	ws, _, err := al.ws("/ws/" + a.id + "/alice?cols=100&rows=30&run=3xui")
	if err != nil {
		t.Fatal(err)
	}
	ws.Write(ctx, websocket.MessageBinary, []byte("hi"))
	if _, got, err := ws.Read(ctx); err != nil || string(got) != "echo:hi" {
		t.Fatal(string(got), err)
	}
	if q := a.ops()[0]; q.Name != "alice" || q.Cols != 100 || q.Rows != 30 || q.Run != "3xui" {
		t.Error(q)
	}
	if x, _, err := al.ws("/ws/" + a.id + "/alice?run=reboot"); err == nil {
		wait(t, "第二个终端", func() bool { return len(a.ops()) == 2 })
		if a.ops()[1].Run != "" {
			t.Error("放行了未知程序")
		}
		x.CloseNow()
	}
	// 别的车不能冒领终端
	id := strings.Repeat("ab", 16)
	r.w.mu.Lock()
	r.w.waits[id] = &ttyWait{car: a.id, ch: make(chan *websocket.Conn), done: make(chan struct{})}
	r.w.mu.Unlock()
	if _, _, err := websocket.Dial(ctx, r.srv.URL+"/api/agent/tty/"+id, bearer(b.key)); err == nil {
		t.Error("乙车接了甲车的终端")
	}
	// 退出登录后终端立即断开，并说明原因
	al.do("/logout", url.Values{})
	_, _, err = ws.Read(ctx)
	if err == nil || !strings.Contains(err.Error(), "登录已失效") {
		t.Error("退出后终端没有关闭", err)
	}
	wait(t, "计数归零", func() bool { r.w.mu.Lock(); defer r.w.mu.Unlock(); return r.w.ttys == 0 })
}

func TestJoinAndAgent(t *testing.T) {
	r := newRig(t)
	id, code, _ := r.w.newCode("", "甲车")
	dir := t.TempDir()
	t.Setenv("CARPOOL_CONFIG", filepath.Join(dir, "c.json"))
	if err := setConfig([]string{"agent_key=" + filepath.Join(dir, "k")}); err != nil {
		t.Fatal(err)
	}
	if join("http://panel.example.com", code) == nil {
		t.Error("接受了明文网址")
	}
	if err := join(r.srv.URL, code); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "k")); fi.Mode().Perm() != 0600 {
		t.Error("钥匙权限", fi.Mode())
	}
	h := &Helper{cfg: loadConfig(), reg: registry{Users: map[string]*User{"alice": {Name: "alice", Locked: true, Suspended: true}}}, ttys: map[string]int{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.runAgent(ctx)
	wait(t, "真实车辆程序上线", func() bool { return r.online(id) })
	res, err := r.w.call(id, Request{Op: "list"}, 5*time.Second)
	if err != nil || len(res.Users) != 1 || res.Host.PoolMB != 256 {
		t.Error(res, err)
	}
	_, err = r.w.call(id, Request{Op: "tty", Name: "root", TTY: strings.Repeat("0", 32)}, 5*time.Second)
	if err == nil || err.Error() != "用户不存在" {
		t.Error("可以打开 root 终端", err)
	}
	_, err = r.w.call(id, Request{Op: "tty", Name: "alice", TTY: strings.Repeat("0", 32)}, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), "已停用") {
		t.Error("停用账号可以打开终端", err)
	}
	if _, err = r.w.call(id, Request{Op: "exec", Name: "alice"}, 5*time.Second); err == nil {
		t.Error("执行了未知操作")
	}
}

func TestPTY(t *testing.T) {
	m, pts, err := openPTY()
	if err != nil {
		t.Skip("没有 ptmx:", err)
	}
	s, err := os.OpenFile(pts, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := resize(m, 101, 33); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("sh", "-c", "stty size; read x; echo got:$x")
	c.Stdin, c.Stdout, c.Stderr, c.SysProcAttr = s, s, s, &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	m.Write([]byte("abc\n"))
	b, _ := io.ReadAll(m) // 以 EIO 结束
	if !strings.Contains(string(b), "33 101") || !strings.Contains(string(b), "got:abc") {
		t.Errorf("%q", b)
	}
	c.Wait()
}

func TestTTYArgs(t *testing.T) {
	u := &User{Name: "alice", UID: 20000}
	if a := ttyArgs(u, "x", "/dev/pts/1", ""); a[len(a)-1] != "-l" {
		t.Error(a)
	}
	if a := ttyArgs(u, "x", "/dev/pts/1", "3xui"); a[len(a)-1] != "/usr/local/bin/3xui; exec bash -i" {
		t.Error(a)
	}
	if err := (&Helper{}).startTTY("", Request{TTY: strings.Repeat("0", 32), Run: "x;id"}); err == nil || !strings.Contains(err.Error(), "不支持") {
		t.Error(err)
	}
}

func TestClientKey(t *testing.T) {
	q := httptest.NewRequest("GET", "/", nil)
	q.RemoteAddr = "127.0.0.1:1"
	q.Header.Set("X-Forwarded-For", "6.6.6.6, 1.2.3.4")
	if k := (&Web{}).clientKey(q); k != "127.0.0.1" {
		t.Error("没开反代却信了请求头", k)
	}
	if k := (&Web{cfg: Config{TrustProxy: true}}).clientKey(q); k != "1.2.3.4" {
		t.Error(k)
	}
	q.Header.Set("X-Forwarded-For", "not-an-ip")
	if k := (&Web{cfg: Config{TrustProxy: true}}).clientKey(q); k != "127.0.0.1" {
		t.Error("非法 XFF 应回退到 RemoteAddr:", k)
	}
}

func TestPRGAndFlash(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.addCar("甲车", "alice")
	ad := r.login(adminName, "adminpass123")
	noFollow := &http.Client{
		Jar: ad.c.Jar,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := noFollow.PostForm(r.srv.URL+"/action", url.Values{"csrf": {ad.csrf}, "op": {"restart"}, "car": {a.id}, "name": {"alice"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/car/"+a.id {
		t.Fatalf("应 303 跳回车辆页，得到 %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	// X-Live 轮询不能抢走一次性提示
	req, _ := http.NewRequest("GET", r.srv.URL+"/car/"+a.id, nil)
	req.Header.Set("X-Live", "1")
	liveResp, err := ad.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	liveBody, _ := io.ReadAll(liveResp.Body)
	liveResp.Body.Close()
	if strings.Contains(string(liveBody), "已重启进程") {
		t.Error("X-Live 不应消耗 flash")
	}
	// 正常访问应看到提示，再次刷新不再重复显示
	_, body := ad.do("/car/"+a.id, nil)
	if !strings.Contains(body, "已重启进程") {
		t.Error("重定向后应显示一次性提示")
	}
	_, body2 := ad.do("/car/"+a.id, nil)
	if strings.Contains(body2, "已重启进程") {
		t.Error("flash 应只显示一次")
	}
}

func TestResetTrafficAndClientOp(t *testing.T) {
	t.Parallel()
	r := newRig(t)
	a := r.addCar("甲车", "alice")
	ad := r.login(adminName, "adminpass123")
	_, body := ad.do("/action", url.Values{"op": {"reset_traffic"}, "car": {a.id}, "name": {"alice"}})
	if !strings.Contains(body, "已清零本月流量") || len(a.ops()) != 1 || a.ops()[0].Op != "reset_traffic" {
		t.Error("清零流量操作未下发:", a.ops(), body)
	}
}

func TestFailsCap(t *testing.T) {
	w := &Web{fails: map[string]*attempt{}}
	for i := 0; i < maxFails+200; i++ {
		w.fail("ip-" + string(rune('a'+i%26)) + "-" + strings.Repeat("x", 0) + time.Duration(i).String())
	}
	if len(w.fails) > maxFails {
		t.Errorf("fails map 超过上限: %d > %d", len(w.fails), maxFails)
	}
}

func TestReason(t *testing.T) {
	if s := reason(strings.Repeat("车", 100)); len(s) > 120 || !strings.HasPrefix("车车", s[:6]) {
		t.Error(len(s))
	}
}

func TestActionLogInjection(t *testing.T) {
	r := newRig(t)
	a := r.addCar("甲车", "alice")
	ad := r.login(adminName, "adminpass123")
	var b syncBuf
	log.SetOutput(&b)
	defer log.SetOutput(os.Stderr)
	fake := "x\n伪造的一行"
	ad.do("/action", url.Values{"op": {fake}, "car": {a.id}, "name": {fake}})
	ad.do("/action", url.Values{"op": {"restart"}, "car": {fake}})
	if s := b.String(); !strings.Contains(s, "操作 op=") || strings.Contains(s, "\n伪造") {
		t.Error("表单内容可以伪造日志行:", s)
	}
}

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
