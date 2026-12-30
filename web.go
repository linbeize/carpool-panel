package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed ui
var uiFS embed.FS

const (
	mimeJS  = "text/javascript; charset=utf-8"
	mimeCSS = "text/css; charset=utf-8"
)

var assets = map[string]string{
	"/style.css": mimeCSS, "/xterm.css": mimeCSS,
	"/app.js": mimeJS, "/theme.js": mimeJS, "/tty.js": mimeJS, "/xterm.js": mimeJS, "/addon-fit.js": mimeJS,
	"/icon.svg": "image/svg+xml",
}

type Web struct {
	cfg      Config
	tpl      *template.Template
	mu       sync.Mutex
	st       masterState
	live     map[string]*live
	waits    map[string]*ttyWait
	ttys     int
	sessions map[string]*session
	pending  map[string]*pendingLogin
	fails    map[string]*attempt
	kdf      chan struct{} // 限制并发哈希，避免登录接口被拿来耗 CPU
}

// carView 是一辆车此刻的样子；离线时保留最后一次数据。
type carView struct {
	ID, Name, Seen  string
	Online, Joined  bool
	Has             bool // 有没有状态数据
	Host            Host
	Users           []UserView
	Seats           []string
	Pool            []segment
	PoolUsed        uint64
	SumMem, SumDisk int
}

// Linked 表示车上的用户是否对应一个面板账号。
func (c carView) Linked(name string) bool { return slices.Contains(c.Seats, name) }

// Missing 是面板里有车位、车上却没有的用户（例如 VPS 重装过）。
func (c carView) Missing() (out []string) {
	if !c.Has || !c.Online {
		return nil
	}
	for _, n := range c.Seats {
		if !slices.ContainsFunc(c.Users, func(u UserView) bool { return u.Name == n }) {
			out = append(out, n)
		}
	}
	return out
}

// seatView 是一个账号在一辆车上的车位。Has 为假表示暂时没有数据或车上已没有这个用户。
type seatView struct {
	Car    carView
	Has    bool
	User   UserView
	Online bool
}

type accountRow struct {
	Name          string
	TOTP          bool
	Seats         []seatView
	Free          []carView // 在线且还没有车位的车
	Active, Halts int       // 未停用、已停用的车位数
}

type cred struct{ Title, Note, Text string }

type fleetSummary struct {
	Online, Total, Users, PoolMB, SumMem int
	PoolUsed                             uint64
}

type page struct {
	Title, Msg, Err, CSRF, User string
	Admin                       bool
	Nav                         string // 顶栏当前项
	LiveURL                     string // 自动刷新时取哪个页面
	Logo, Pending               string
	Cred                        *cred // 只显示一次的内容
	Fleet                       fleetSummary
	Cars                        []carView
	Accounts                    []accountRow
	Strays                      []seatView // 车上有、但没关联账号的用户
	Car                         carView
	Me                          UserView
	Keys                        string
	DefaultExpiry               string
	DefaultLimits               Limits
	TOTP                        bool
	NewTOTP                     string
	QR                          template.HTML
	Name                        string // 终端属于谁
	Run                         string // 终端里先运行的程序
	Login                       bool
	LoginName                   string // 登录页上回填的用户名
	LogoArt                     template.HTML
}

func (w *Web) render(rw http.ResponseWriter, name string, p page) {
	if name == "login.html" {
		b, _ := os.ReadFile("/etc/carpool/logo.txt")
		p.Login, p.Logo, p.LogoArt = true, string(b), logoSVG(string(b))
	}
	var b bytes.Buffer
	if err := w.tpl.ExecuteTemplate(&b, name, p); err != nil {
		log.Print(err)
		http.Error(rw, "页面渲染失败", 500)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Write(b.Bytes())
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case t.Unix() <= 0:
		return ""
	case d < time.Minute:
		return "刚刚"
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d.Hours()))
	}
	return fmt.Sprintf("%d 天前", int(d.Hours()/24))
}

// carView 要求已持有 w.mu。
func (w *Web) carView(id string) carView {
	c := w.st.Cars[id]
	v := carView{ID: id, Name: c.Name, Joined: c.KeyHash != "", Seats: slices.Clone(c.Seats), Seen: ago(time.Unix(c.LastSeen, 0))}
	if lv := w.live[id]; lv != nil {
		v.Online, v.Seen = lv.link != nil, ago(lv.seen)
		if lv.last != nil {
			v.Has, v.Host, v.Users = true, lv.last.Host, lv.last.Users
		}
	}
	for _, u := range v.Users {
		v.SumMem += u.Limits.MemMB
		v.SumDisk += u.Limits.DiskMB
	}
	if v.Host.PoolMB > 0 {
		v.Pool, v.PoolUsed = poolSegments(v.Users, v.Host.PoolMB)
	}
	return v
}

func (w *Web) base(s *session, p page) page {
	p.User, p.CSRF, p.Admin = s.User, s.CSRF, s.User == adminName
	return p
}

func (w *Web) home(rw http.ResponseWriter, r *http.Request, s *session, p page) {
	p = w.base(s, p)
	w.mu.Lock()
	ids := w.seatsOf(s.User)
	if p.Admin {
		ids = w.carIDs()
	}
	w.mu.Unlock()
	if !p.Admin && len(ids) == 1 { // 只有一个车位就不用选
		w.car(rw, r, s, ids[0], p)
		return
	}
	w.freshen(ids...)
	w.mu.Lock()
	for _, id := range ids {
		if w.st.Cars[id] != nil {
			cv := w.carView(id)
			p.Cars = append(p.Cars, cv)
			if p.Admin {
				p.Fleet.Total++
				if cv.Online {
					p.Fleet.Online++
				}
				p.Fleet.Users += len(cv.Users)
				p.Fleet.PoolMB += cv.Host.PoolMB
				p.Fleet.PoolUsed += cv.PoolUsed
				p.Fleet.SumMem += cv.SumMem
			}
		}
	}
	p.TOTP = w.st.Accounts[s.User] != nil && w.st.Accounts[s.User].TOTP != ""
	if !p.Admin {
		for i := range p.Cars { // 车友只能拿到自己的数据
			p.Cars[i].Users = slices.DeleteFunc(slices.Clone(p.Cars[i].Users), func(u UserView) bool { return u.Name != s.User })
		}
	}
	w.mu.Unlock()
	p.LiveURL = "/"
	p.Title, p.Nav = "车辆", "cars"
	if p.Admin {
		w.render(rw, "cars.html", p)
		return
	}
	p.Title = "我的车位"
	w.render(rw, "seats.html", p)
}

// accounts 是管理员的账号页，汇总每个人在各辆车上的车位。
func (w *Web) accounts(rw http.ResponseWriter, s *session, p page) {
	p = w.base(s, p)
	w.mu.Lock()
	ids := w.carIDs()
	w.mu.Unlock()
	w.freshen(ids...)
	w.mu.Lock()
	rows := map[string]*accountRow{}
	for n, a := range w.st.Accounts {
		if n != adminName {
			rows[n] = &accountRow{Name: n, TOTP: a.TOTP != ""}
		}
	}
	for _, id := range w.carIDs() {
		c := w.carView(id)
		if c.Online {
			p.Cars = append(p.Cars, c)
		}
		users := map[string]UserView{}
		for _, u := range c.Users {
			users[u.Name] = u
			if !c.Linked(u.Name) {
				p.Strays = append(p.Strays, seatView{Car: c, Has: true, User: u, Online: c.Online})
			}
		}
		for n, row := range rows {
			if !c.Linked(n) {
				if c.Online {
					row.Free = append(row.Free, c)
				}
				continue
			}
			u, has := users[n]
			row.Seats = append(row.Seats, seatView{Car: c, Has: has, User: u, Online: c.Online})
			if has && u.Suspended {
				row.Halts++
			} else {
				row.Active++
			}
		}
	}
	w.mu.Unlock()
	for _, r := range rows {
		p.Accounts = append(p.Accounts, *r)
	}
	slices.SortFunc(p.Accounts, func(a, b accountRow) int { return strings.Compare(a.Name, b.Name) })
	p.Title, p.LiveURL, p.Nav = "账号", "/accounts", "accounts"
	p.DefaultExpiry, p.DefaultLimits = defaults(128)
	w.render(rw, "accounts.html", p)
}

// defaults 是开通表单里预填的到期日和限额。
func defaults(memMB int) (string, Limits) {
	return time.Now().In(zone).AddDate(0, 1, 0).Format("2006-01-02"),
		Limits{MemMB: memMB, DiskMB: 512, Tasks: 64, CPUWeight: 100, UpMbit: 100, TrafficGB: 100, IOMB: defaultIOMB}
}

func (w *Web) car(rw http.ResponseWriter, r *http.Request, s *session, id string, p page) {
	p = w.base(s, p)
	w.mu.Lock()
	ok := w.st.Cars[id] != nil && (p.Admin || w.hasSeat(id, s.User))
	w.mu.Unlock()
	if !ok {
		http.NotFound(rw, r)
		return
	}
	w.freshen(id)
	w.mu.Lock()
	if w.st.Cars[id] == nil {
		w.mu.Unlock()
		http.NotFound(rw, r)
		return
	}
	p.Car = w.carView(id)
	w.mu.Unlock()
	p.Title, p.LiveURL = p.Car.Name, "/car/"+id
	if p.Admin {
		p.DefaultExpiry, p.DefaultLimits = defaults(min(128, max(p.Car.Host.PoolMB, 32)))
		p.Nav = "cars"
		w.render(rw, "admin.html", p)
		return
	}
	for _, u := range p.Car.Users { // 车友只能拿到自己的数据
		if u.Name == s.User {
			p.Me = u
		}
	}
	p.Car.Users, p.Car.Seats, p.Car.Pool = nil, nil, nil
	if p.Car.Online && p.Me.Name != "" && p.Me.Reason == "" && r.Header.Get("X-Live") == "" {
		k, err := w.call(id, Request{Op: "getkeys", Name: s.User}, 8*time.Second)
		if err == nil {
			p.Keys = k.Keys
		}
	}
	w.render(rw, "user.html", p)
}

func (w *Web) security(rw http.ResponseWriter, s *session, p page) {
	p = w.base(s, p)
	p.Title = "账号安全"
	w.mu.Lock()
	a := w.st.Accounts[s.User]
	p.TOTP = a != nil && a.TOTP != ""
	if !p.TOTP {
		if s.NewTOTP == "" {
			s.NewTOTP = newTOTP()
		}
		p.NewTOTP = s.NewTOTP
	}
	w.mu.Unlock()
	if p.NewTOTP != "" {
		u, _ := url.Parse(w.cfg.PanelURL)
		p.QR = totpQR(s.User, u.Hostname(), p.NewTOTP)
	}
	w.render(rw, "security.html", p)
}

func formLimits(r *http.Request) (l Limits, err error) {
	for _, f := range []struct {
		name string
		dst  *int
	}{{"mem", &l.MemMB}, {"disk", &l.DiskMB}, {"tasks", &l.Tasks}, {"weight", &l.CPUWeight},
		{"quota", &l.CPUQuota}, {"up", &l.UpMbit}, {"traffic", &l.TrafficGB}, {"io", &l.IOMB}} {
		if *f.dst, err = strconv.Atoi(strings.TrimSpace(r.PostFormValue(f.name))); err != nil {
			return l, errors.New("限额必须都填整数")
		}
	}
	return l, nil
}

// eachSeat 让账号所在的每辆车执行同一个操作，返回没成功的车名和原因。
func (w *Web) eachSeat(name string, r Request) (failed []string) {
	r.Name = name
	w.mu.Lock()
	ids := w.seatsOf(name)
	names := map[string]string{}
	for _, id := range ids {
		names[id] = w.st.Cars[id].Name
	}
	w.mu.Unlock()
	errs := make([]error, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = w.call(id, r, time.Minute)
		}()
	}
	wg.Wait()
	for i, id := range ids {
		if errs[i] != nil {
			failed = append(failed, names[id]+"（"+errs[i].Error()+"）")
		}
	}
	return failed
}

// pushPassword 把账号密码同步到各车的 SSH。
func (w *Web) pushPassword(name, pw string) []string {
	return w.eachSeat(name, Request{Op: "password", Password: pw})
}

func (w *Web) loginText(car, name, pw string, panel bool) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	t := ""
	if c := w.st.Cars[car]; c != nil {
		if h := w.carView(car).Host; h.SSHHost != "" {
			t = fmt.Sprintf("SSH: ssh -p %d %s@%s\n", h.SSHPort, name, h.SSHHost)
		}
	}
	if panel {
		t += "面板: " + w.cfg.PanelURL + "\n用户名: " + name + "\n"
	}
	return t + "密码: " + pw
}

func (w *Web) joinCred(car, code string) *cred {
	return &cred{"在新车上运行这条命令", "用 root 运行。命令 1 小时内有效，只能用一次。需要 Debian 12 或 13 的 KVM VPS。",
		fmt.Sprintf("curl -fsSL %s/join.sh | bash -s -- %s", w.cfg.PanelURL, code)}
}

func unsynced(failed []string) string {
	if len(failed) == 0 {
		return ""
	}
	return "。这些车的 SSH 密码没有改成，仍是旧的：" + strings.Join(failed, "、")
}

var errNoRight = errors.New("没有权限")

// action 处理所有表单，完成后通过 303 重定向回目标页（PRG），避免刷新重复提交。
func (w *Web) action(rw http.ResponseWriter, r *http.Request, id string, s *session) {
	op, car, name, admin := r.PostFormValue("op"), r.PostFormValue("car"), r.PostFormValue("name"), s.User == adminName
	if !admin {
		name = s.User // 车友永远只能操作自己
	}
	p := page{}
	var err error
	switch op {
	case "chpass", "totp_on", "totp_off":
		if p.Msg, err = w.selfAction(op, r, id, s); err != nil {
			p = page{Err: err.Error()}
		}
		log.Printf("操作 op=%q by=%s from=%s err=%q", op, s.User, w.clientKey(r), fmt.Sprint(err))
		w.setFlash(s, p)
		http.Redirect(rw, r, "/security", http.StatusSeeOther)
		return
	}
	w.mu.Lock()
	seat, exists := w.hasSeat(car, name), w.st.Cars[car] != nil
	w.mu.Unlock()
	acct := admin && r.PostFormValue("from") == "accounts"
	switch {
	case acct && car == "":
		err = w.accountAction(op, name, r, &p)
	case admin && (op == "addcar" || exists):
		err = w.adminAction(op, car, name, r, &p)
	case admin:
		err = errors.New("车辆不存在")
	case !seat:
		err = errNoRight
	case op == "restart":
		p.Msg, err = "已结束所有进程，并重新运行 autostart.sh", w.do(car, Request{Op: op, Name: name})
	case op == "setkeys":
		p.Msg, err = "公钥已保存", w.do(car, Request{Op: op, Name: name, Keys: r.PostFormValue("keys")})
	default:
		err = errNoRight
	}
	log.Printf("操作 op=%q by=%s car=%q target=%q from=%s err=%q", op, s.User, car, name, w.clientKey(r), fmt.Sprint(err)) // 表单内容带引号转义，防止换行伪造日志
	if err != nil {
		p = page{Err: err.Error()}
	}
	w.setFlash(s, p)
	dest := "/car/" + car
	switch {
	case acct:
		dest = "/accounts"
	case op == "addcar" || (op == "delcar" && err == nil) || !exists || (!admin && !seat):
		dest = "/"
	}
	http.Redirect(rw, r, dest, http.StatusSeeOther)
}

// selfAction 是修改自己密码和两步验证，都要重新核对当前密码。
func (w *Web) selfAction(op string, r *http.Request, id string, s *session) (string, error) {
	key := "self:" + s.User
	if w.blocked(key, 8) {
		return "", errors.New("失败次数过多，请 10 分钟后再试")
	}
	pw := r.PostFormValue("password")
	if op == "chpass" && !passRE.MatchString(pw) {
		return "", errors.New("新密码须为 10–72 位可见字符")
	}
	ok, err := w.verify(r.Context(), s.User, r.PostFormValue("old"))
	if err != nil {
		return "", errLoginBusy
	}
	if !ok {
		w.fail(key)
		return "", errors.New("当前密码不对")
	}
	if op == "totp_off" {
		if err := w.useTOTP(s.User, r.PostFormValue("code")); err != nil {
			w.fail(key)
			return "", err
		}
	}
	var failed []string
	hash := ""
	if op == "chpass" {
		hash = hashPassword(pw)
		if s.User != adminName {
			failed = w.pushPassword(s.User, pw)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.st.Accounts[s.User]
	if a == nil {
		return "", errors.New("账号已删除")
	}
	switch op {
	case "chpass":
		a.Hash = hash
		w.dropSessions(s.User, id)
		return "密码已修改" + unsynced(failed), w.save()
	case "totp_on":
		if a.TOTP != "" || s.NewTOTP == "" {
			return "", errors.New("两步验证已经开启")
		}
		n := totpStep(s.NewTOTP, r.PostFormValue("code"), 0, time.Now())
		if n == 0 {
			return "", errors.New("验证码不对，请确认手机时间准确")
		}
		a.TOTP, a.TOTPStep, s.NewTOTP = s.NewTOTP, n, ""
		w.dropSessions(s.User, id)
		return "两步验证已开启，下次登录需要验证码", w.save()
	default:
		a.TOTP, a.TOTPStep = "", 0
		return "两步验证已关闭", w.save()
	}
}

func (w *Web) adminAction(op, car, name string, r *http.Request, p *page) error {
	if (op == "create" || op == "link") && name == adminName {
		return errors.New("这个用户名是保留的")
	}
	// 用户名就是账号名，同名即同一个人，所以要管理员明确确认。
	w.mu.Lock()
	known := w.st.Accounts[name] != nil
	seated := w.hasSeat(car, name)
	carName := ""
	if c := w.st.Cars[car]; c != nil {
		carName = c.Name
	}
	w.mu.Unlock()
	if (op == "create" || op == "link") && known && r.PostFormValue("existing") == "" {
		return fmt.Errorf("已有账号 %s。如果是同一个人，请勾选“给已有账号加车位”；不是就换个用户名", name)
	}
	addSeat := func(hash string) error {
		w.mu.Lock()
		defer w.mu.Unlock()
		c := w.st.Cars[car]
		if c == nil {
			return errors.New("车辆已被移除")
		}
		if hash != "" && w.st.Accounts[name] == nil {
			w.st.Accounts[name] = &Account{Hash: hash}
		}
		if !slices.Contains(c.Seats, name) {
			c.Seats = append(c.Seats, name)
		}
		return w.save()
	}
	switch op {
	case "addcar":
		id, code, err := w.newCode("", strings.TrimSpace(r.PostFormValue("carname")))
		if err == nil {
			p.Msg, p.Cred = "已添加，等待车辆接入", w.joinCred(id, code)
		}
		return err
	case "rejoin":
		_, code, err := w.newCode(car, "")
		if err == nil {
			p.Cred = w.joinCred(car, code)
		}
		return err
	case "renamecar":
		n := strings.TrimSpace(r.PostFormValue("carname"))
		if err := validCarName(n); err != nil {
			return err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		c := w.st.Cars[car]
		if c == nil {
			return errors.New("车辆不存在")
		}
		for id, other := range w.st.Cars {
			if other.Name == n && id != car {
				return errors.New("已有同名车辆")
			}
		}
		c.Name, p.Msg = n, "已改名"
		return w.save()
	case "delcar":
		if r.PostFormValue("confirm") != carName {
			return errors.New("移除前请输入车名确认")
		}
		p.Msg = "已移除 " + carName + "。车上的账号和文件没有动"
		return w.removeCar(car)
	case "create":
		l, err := formLimits(r)
		if err != nil {
			return err
		}
		pw := randHex(10)
		if err := w.do(car, Request{Op: op, Name: name, Limits: l, Expires: r.PostFormValue("expires"), Password: pw}); err != nil {
			return err
		}
		p.Msg = "已开通 " + name
		p.Cred = &cred{"发给 " + name + " 的登录信息", "密码只显示这一次，SSH 和面板通用。", w.loginText(car, name, pw, true)}
		hash := ""
		if known {
			p.Cred.Note = "这是这辆车的 SSH 密码，只显示这一次。面板密码不变。"
			p.Cred.Text = w.loginText(car, name, pw, false)
		} else {
			hash = hashPassword(pw)
		}
		return addSeat(hash)
	case "link":
		if known {
			p.Msg = "已关联到账号 " + name
			return addSeat("")
		}
		pw := randHex(10)
		if err := w.do(car, Request{Op: "password", Name: name, Password: pw}); err != nil {
			return err
		}
		p.Msg = "已为 " + name + " 建立面板账号"
		p.Cred = &cred{"发给 " + name + " 的登录信息", "密码只显示这一次，SSH 和面板通用，旧的 SSH 密码已失效。", w.loginText(car, name, pw, true)}
		return addSeat(hashPassword(pw))
	case "update":
		l, err := formLimits(r)
		if err != nil {
			return err
		}
		p.Msg = "已更新 " + name
		return w.do(car, Request{Op: op, Name: name, Limits: l, Expires: r.PostFormValue("expires")})
	case "suspend", "resume", "restart", "reset_traffic":
		p.Msg = map[string]string{"suspend": "已停用 ", "resume": "已恢复 ", "restart": "已重启进程：", "reset_traffic": "已清零本月流量："}[op] + name
		return w.do(car, Request{Op: op, Name: name})
	case "reset":
		if !known || !seated {
			return errors.New("这个用户还没有面板账号，请先关联")
		}
		return w.resetAccount(name, p)
	case "delete":
		if r.PostFormValue("confirm") != name {
			return errors.New("删除前请输入用户名确认")
		}
		if err := w.do(car, Request{Op: op, Name: name}); err != nil {
			return err
		}
		p.Msg = "已从这辆车删除 " + name
		return w.unseat(car, name)
	case "unseat": // 车上已经没有这个用户，只清理面板里的记录
		w.freshen(car)
		w.mu.Lock()
		gone := slices.Contains(w.carView(car).Missing(), name)
		w.mu.Unlock()
		if !gone {
			return errors.New("车上还有这个用户，请用删除账号")
		}
		p.Msg = "已清理 " + name + " 的车位"
		return w.unseat(car, name)
	}
	return errors.New("未知操作")
}

func (w *Web) resetAccount(name string, p *page) error {
	pw := randHex(10)
	failed := w.pushPassword(name, pw)
	w.mu.Lock()
	defer w.mu.Unlock()
	a := w.st.Accounts[name]
	if a == nil {
		return errors.New("账号已删除")
	}
	a.Hash, a.TOTP, a.TOTPStep = hashPassword(pw), "", 0
	w.dropSessions(name, "")
	p.Msg = "已重置 " + name + " 的密码，并关闭了两步验证" + unsynced(failed)
	p.Cred = &cred{"发给 " + name + " 的登录信息", "密码只显示这一次，面板和所有车的 SSH 通用。", "面板: " + w.cfg.PanelURL + "\n用户名: " + name + "\n密码: " + pw}
	return w.save()
}

// accountAction 处理账号页上针对整个账号的操作。
func (w *Web) accountAction(op, name string, r *http.Request, p *page) error {
	if op == "create" {
		return errors.New("请选择车辆")
	}
	w.mu.Lock()
	known := w.st.Accounts[name] != nil && name != adminName
	seats := w.seatsOf(name)
	var offline []string
	for _, id := range seats {
		if v := w.carView(id); !v.Online {
			offline = append(offline, v.Name)
		}
	}
	w.mu.Unlock()
	if !known {
		return errors.New("账号不存在")
	}
	switch op {
	case "reset":
		return w.resetAccount(name, p)
	case "totp_reset":
		w.mu.Lock()
		defer w.mu.Unlock()
		a := w.st.Accounts[name]
		if a == nil {
			return errors.New("账号已删除")
		}
		a.TOTP, a.TOTPStep, p.Msg = "", 0, "已关闭 "+name+" 的两步验证"
		return w.save()
	case "suspend", "resume":
		word := map[string]string{"suspend": "停用", "resume": "恢复"}[op]
		if failed := w.eachSeat(name, Request{Op: op}); len(failed) > 0 {
			return errors.New("这些车没有" + word + "成功：" + strings.Join(failed, "、") + "。其他车已" + word)
		}
		p.Msg = "已在所有车上" + word + " " + name
		return nil
	case "delete":
		if r.PostFormValue("confirm") != name {
			return errors.New("删除前请输入用户名确认")
		}
		if len(offline) > 0 { // 离线的车上删不掉，不能先丢掉记录
			return errors.New("这些车离线，没有删除任何内容：" + strings.Join(offline, "、"))
		}
		for _, id := range seats {
			err := w.do(id, Request{Op: op, Name: name})
			if err == nil {
				err = w.unseat(id, name)
			}
			if err != nil {
				return fmt.Errorf("删除中断，剩下的车位还在: %w", err)
			}
		}
		p.Msg = "已删除账号 " + name + "，以及 ta 在所有车上的文件"
		return nil
	}
	return errors.New("未知操作")
}

func (w *Web) unseat(car, name string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if c := w.st.Cars[car]; c != nil && slices.Contains(c.Seats, name) {
		c.Seats = slices.DeleteFunc(c.Seats, func(n string) bool { return n == name })
		w.dropIfSeatless(name)
	}
	return w.save()
}

const joinScript = `#!/bin/bash
# 把这台 VPS 接入拼车面板。用法: curl -fsSL %[1]s/join.sh | bash -s -- 接入码
main() {
  set -euo pipefail
  [ $# -ge 1 ] || { echo "缺少接入码"; exit 1; }
  [ "$(id -u)" = 0 ] || { echo "需要 root"; exit 1; }
  local code=$1 t rc=0; shift
  t=$(mktemp -d /root/.carpool-join.XXXXXX)
  echo "下载安装包 ..."
  curl -fsSL -m 300 -o "$t/setup.sh" %[1]s/carpool-setup.sh || { rm -r -- "${t:?}"; echo "下载失败"; exit 1; }
  bash "$t/setup.sh" agent --master %[1]s --code "$code" "$@" || rc=$?
  rm -r -- "${t:?}"
  exit $rc
}
main "$@"
`

const csp = "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'"

func (w *Web) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	hd := rw.Header()
	hd.Set("Content-Security-Policy", csp)
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Referrer-Policy", "same-origin")
	hd.Set("Cache-Control", "no-store")
	if w.secure() {
		hd.Set("Strict-Transport-Security", "max-age=31536000")
	}
	r.Body = http.MaxBytesReader(rw, r.Body, 64<<10)
	path, get := r.URL.Path, r.Method == http.MethodGet
	if t := assets[path]; t != "" {
		b, _ := uiFS.ReadFile("ui" + path)
		hd.Set("Content-Type", t)
		hd.Set("Cache-Control", "public, max-age=300")
		rw.Write(b)
		return
	}
	if !get && r.Method != http.MethodPost {
		http.Error(rw, "不支持的方法", http.StatusMethodNotAllowed)
		return
	}
	switch { // 给车辆用的接口，不走登录
	case path == "/api/enroll" && !get:
		w.enroll(rw, r)
		return
	case path == "/api/agent" && get:
		w.agentLink(rw, r)
		return
	case strings.HasPrefix(path, "/api/agent/tty/") && get:
		w.agentTTY(rw, r, strings.TrimPrefix(path, "/api/agent/tty/"))
		return
	case path == "/join.sh" && get:
		hd.Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(rw, joinScript, w.cfg.PanelURL)
		return
	case path == "/carpool-setup.sh" && get:
		hd.Set("Content-Type", "application/octet-stream")
		http.ServeFile(rw, r, setupFile)
		return
	case (path == "/3xui/x-ui-linux-amd64.tar.gz" || path == "/3xui/x-ui-linux-arm64.tar.gz") && get:
		http.ServeFile(rw, r, xuiDir+strings.TrimPrefix(path, "/3xui"))
		return
	}
	if o := r.Header.Get("Origin"); !get && o != "" {
		if u, err := url.Parse(o); err != nil || u.Host != r.Host {
			http.Error(rw, "来源不符", http.StatusForbidden)
			return
		}
	}
	if path == "/login" {
		w.login(rw, r)
		return
	}
	id, s := w.session(r)
	if s == nil {
		if strings.HasPrefix(path, "/ws/") {
			http.Error(rw, "未登录", http.StatusUnauthorized)
			return
		}
		http.Redirect(rw, r, "/login", http.StatusSeeOther)
		return
	}
	if !get && !same(r.PostFormValue("csrf"), s.CSRF) {
		http.Error(rw, "页面已过期，请返回刷新", http.StatusForbidden)
		return
	}
	seg := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/" && get:
		w.home(rw, r, s, w.takeFlash(s, r))
	case path == "/accounts" && get && s.User == adminName:
		w.accounts(rw, s, w.takeFlash(s, r))
	case path == "/security" && get:
		w.security(rw, s, w.takeFlash(s, r))
	case len(seg) == 2 && seg[0] == "car" && get:
		w.car(rw, r, s, seg[1], w.takeFlash(s, r))
	case len(seg) == 3 && (seg[0] == "tty" || seg[0] == "ws") && get:
		w.tty(rw, r, s, seg[0] == "ws", seg[1], seg[2])
	case path == "/action" && !get:
		w.action(rw, r, id, s)
	case path == "/action":
		http.Redirect(rw, r, "/", http.StatusSeeOther)
	case path == "/logout" && !get:
		w.mu.Lock()
		w.endSession(id)
		w.mu.Unlock()
		w.setCookie(rw, "", -1)
		http.Redirect(rw, r, "/login", http.StatusSeeOther)
	default:
		http.NotFound(rw, r)
	}
}

// tty 是终端页面和它的 WebSocket。车友只能开自己的，管理员可以开任意车友的，都没有 root。
func (w *Web) tty(rw http.ResponseWriter, r *http.Request, s *session, ws bool, car, name string) {
	w.mu.Lock()
	c := w.st.Cars[car]
	ok := c != nil && nameRE.MatchString(name) && (s.User == adminName || s.User == name && w.hasSeat(car, name))
	carName := ""
	if ok {
		carName = c.Name
	}
	w.mu.Unlock()
	if !ok {
		http.NotFound(rw, r)
		return
	}
	if ws {
		w.browserTTY(rw, r, s, car, name)
		return
	}
	// xterm.js 会插入自己的样式，只对这一页放开内联样式。
	rw.Header().Set("Content-Security-Policy", strings.Replace(csp, "style-src 'self'", "style-src 'self' 'unsafe-inline'", 1))
	p := w.base(s, page{Title: name + " · " + carName, Name: name})
	if app := r.URL.Query().Get("run"); ttyApps[app] != "" {
		p.Run = app
	}
	p.Car.ID, p.Car.Name = car, carName
	w.render(rw, "tty.html", p)
}

func human(b uint64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.2f GB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(b)/(1<<20))
	}
	return fmt.Sprintf("%d KB", b>>10)
}

func newWeb(cfg Config) (*Web, error) {
	st, err := loadState(cfg.MasterState)
	if err != nil {
		return nil, err
	}
	tpl, err := template.New("").Funcs(template.FuncMap{
		"human":    human,
		"meter":    newMeter,
		"mib":      func(n int) uint64 { return uint64(max(n, 0)) << 20 },
		"gib":      func(n int) uint64 { return uint64(max(n, 0)) << 30 },
		"kib":      func(k uint64) uint64 { return k << 10 },
		"u64":      func(n int) uint64 { return uint64(max(n, 0)) },
		"daysLeft": func(d string) int { return daysLeft(d, time.Now()) },
		"sum":      func(a, b uint64) uint64 { return a + b },
	}).ParseFS(uiFS, "ui/*.html")
	if err != nil {
		return nil, err
	}
	return &Web{cfg: cfg, tpl: tpl, st: st, live: map[string]*live{}, waits: map[string]*ttyWait{},
		sessions: map[string]*session{}, pending: map[string]*pendingLogin{}, fails: map[string]*attempt{}, kdf: make(chan struct{}, 1)}, nil
}

func runMaster(cfg Config) {
	if os.Geteuid() == 0 {
		log.Fatal("主控不能以 root 运行")
	}
	if cfg.PanelURL == "" {
		log.Fatal("请先设置 panel_url")
	}
	w, err := newWeb(cfg)
	if err != nil {
		log.Fatal(err)
	}
	if w.st.Accounts[adminName] == nil {
		log.Fatal("请先用 carpool passwd 设置管理员密码")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.sweep()
			}
		}
	}()
	srv := &http.Server{Addr: cfg.Listen, Handler: w, ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10}
	go func() {
		<-ctx.Done()
		log.Print("收到退出信号，关闭主控 ...")
		w.mu.Lock()
		for id := range w.sessions {
			w.endSession(id)
		}
		for _, lv := range w.live {
			if lv.link != nil {
				go lv.link.ws.CloseNow()
			}
		}
		w.mu.Unlock()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Printf("主控监听 %s，网址 %s", cfg.Listen, cfg.PanelURL)
	if cfg.TLSCert != "" {
		c := &certLoader{cert: cfg.TLSCert, key: cfg.TLSKey}
		if _, err := c.get(nil); err != nil {
			log.Fatal(err)
		}
		srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: c.get, NextProtos: []string{"http/1.1"}} // WebSocket 需要 HTTP/1.1
		err = srv.ListenAndServeTLS("", "")
	} else {
		err = srv.ListenAndServe()
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
