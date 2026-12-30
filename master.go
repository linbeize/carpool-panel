package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// 主控：保存车辆、账号和车位，通过车辆主动建立的连接下发固定操作。

const (
	beatEvery  = 10 * time.Second // 车辆心跳间隔
	beatLost   = 30 * time.Second // 超过这么久没有消息就算离线
	codeAge    = time.Hour
	setupFile  = "/usr/local/share/carpool/carpool-setup.sh"
	xuiDir     = "/usr/local/share/carpool/3xui" // 由 carpool-3xui-sync 更新
	maxTTYs    = 40
	staleAfter = 10 * time.Second
)

type Car struct {
	Name     string   `json:"name"`
	KeyHash  string   `json:"key_hash"` // 空 = 还没接入
	LastSeen int64    `json:"last_seen"`
	Seats    []string `json:"seats"` // 车上属于本面板账号的用户，用户名与账号名相同
}

type Account struct {
	Hash     string `json:"hash"`
	TOTP     string `json:"totp,omitempty"`
	TOTPStep int64  `json:"totp_step,omitempty"`
}

type joinCode struct {
	Car     string `json:"car"`
	Expires int64  `json:"expires"`
}

type masterState struct {
	Version  int                  `json:"version"`
	Cars     map[string]*Car      `json:"cars"`
	Accounts map[string]*Account  `json:"accounts"`
	Codes    map[string]*joinCode `json:"codes"` // 接入码的哈希
}

// frame 是主控与车辆之间的消息。ID 为空时：带 Res 是状态上报，不带是心跳。
type frame struct {
	ID  string    `json:"id,omitempty"`
	Req *Request  `json:"req,omitempty"`
	Res *Response `json:"res,omitempty"`
}

type link struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	pending map[string]chan Response
	done    chan struct{}
}

type live struct {
	link       *link
	last       *Response // 最近一次状态
	at         time.Time
	seen       time.Time
	freshening chan struct{} // 非空表示正在拉取状态，用于合并并发请求
}

type ttyWait struct {
	car  string
	ch   chan *websocket.Conn
	done chan struct{}
}

func loadState(path string) (masterState, error) {
	st := masterState{Version: 1, Cars: map[string]*Car{}, Accounts: map[string]*Account{}, Codes: map[string]*joinCode{}}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	return st, json.Unmarshal(b, &st)
}

// save 要求已持有 w.mu。
func (w *Web) save() error { return writeJSON(w.cfg.MasterState, w.st) }

func setAdminPassword(cfg Config) error {
	b, err := io.ReadAll(io.LimitReader(os.Stdin, 200))
	if err != nil {
		return err
	}
	pw := strings.TrimRight(string(b), "\r\n")
	if !passRE.MatchString(pw) {
		return errors.New("密码须为 10–72 位可见字符")
	}
	st, err := loadState(cfg.MasterState)
	if err != nil {
		return err
	}
	st.Accounts[adminName] = &Account{Hash: hashPassword(pw)} // 同时关闭两步验证，用于找回
	return writeJSON(cfg.MasterState, st)
}

// ---------- 车辆接入 ----------

func validCarName(s string) error {
	if n := len([]rune(s)); n < 1 || n > 24 || strings.TrimSpace(s) != s || strings.ContainsFunc(s, func(r rune) bool { return r < 32 || r == 127 }) {
		return errors.New("车名须为 1–24 个字")
	}
	return nil
}

// newCode 生成一次性接入码；car 为空时新建车辆。同一辆车只有最新的码有效。
func (w *Web) newCode(car, name string) (string, string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if car == "" {
		if err := validCarName(name); err != nil {
			return "", "", err
		}
		for _, c := range w.st.Cars {
			if c.Name == name {
				return "", "", errors.New("已有同名车辆")
			}
		}
		car = randHex(4)
		w.st.Cars[car] = &Car{Name: name}
	} else if w.st.Cars[car] == nil {
		return "", "", errors.New("车辆不存在")
	}
	maps.DeleteFunc(w.st.Codes, func(_ string, c *joinCode) bool { return c.Car == car || time.Now().Unix() > c.Expires })
	code := randHex(16)
	w.st.Codes[hashKey(code)] = &joinCode{Car: car, Expires: time.Now().Add(codeAge).Unix()}
	return car, code, w.save()
}

func (w *Web) enroll(rw http.ResponseWriter, r *http.Request) {
	key := "join:" + w.clientKey(r)
	if w.blocked(key, 10) {
		http.Error(rw, "尝试次数过多，请 10 分钟后再试", http.StatusTooManyRequests)
		return
	}
	var in struct{ Code string }
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		http.Error(rw, "请求格式不对", http.StatusBadRequest)
		return
	}
	w.mu.Lock()
	h := hashKey(in.Code)
	c := w.st.Codes[h]
	var car *Car
	if c != nil && time.Now().Unix() <= c.Expires {
		car = w.st.Cars[c.Car]
	}
	if car == nil {
		w.mu.Unlock()
		w.fail(key)
		http.Error(rw, "接入码无效、已用过或已过期，请在面板里重新生成", http.StatusForbidden)
		return
	}
	secret := randHex(32)
	car.KeyHash = hashKey(secret)
	delete(w.st.Codes, h)
	err := w.save()
	l := w.live[c.Car]
	w.mu.Unlock()
	if err != nil {
		log.Print(err)
		http.Error(rw, "主控保存失败", http.StatusInternalServerError)
		return
	}
	if l != nil && l.link != nil { // 旧钥匙的连接立即作废
		l.link.ws.CloseNow()
	}
	log.Printf("车辆接入 car=%s name=%q", c.Car, car.Name)
	json.NewEncoder(rw).Encode(map[string]string{"key": c.Car + "." + secret, "name": car.Name})
}

// agentCar 核对车辆钥匙，返回车辆编号。
func (w *Web) agentCar(r *http.Request) string {
	id, secret, ok := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.st.Cars[id]
	if !ok || c == nil || c.KeyHash == "" || !same(c.KeyHash, hashKey(secret)) {
		return ""
	}
	return id
}

func accept(rw http.ResponseWriter, r *http.Request, limit int64) (*websocket.Conn, error) {
	ws, err := websocket.Accept(rw, r, nil) // 默认检查 Origin 与 Host 一致
	if err == nil {
		ws.SetReadLimit(limit)
	}
	return ws, err
}

func (w *Web) agentLink(rw http.ResponseWriter, r *http.Request) {
	id := w.agentCar(r)
	if id == "" {
		http.Error(rw, "车辆钥匙无效", http.StatusUnauthorized)
		return
	}
	ws, err := accept(rw, r, 4<<20)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	l := &link{ws: ws, pending: map[string]chan Response{}, done: make(chan struct{})}
	defer close(l.done)
	w.mu.Lock()
	if w.agentGone(id, r) { // 核对之后、登记之前可能刚被移除或换了钥匙
		w.mu.Unlock()
		return
	}
	lv := w.live[id]
	if lv == nil {
		lv = &live{}
		w.live[id] = lv
	}
	old := lv.link
	lv.link, lv.seen = l, time.Now()
	w.mu.Unlock()
	if old != nil {
		old.ws.CloseNow()
	}
	log.Printf("车辆上线 car=%s from=%s", id, w.clientKey(r))
	for {
		ctx, cancel := context.WithTimeout(context.Background(), beatLost)
		var f frame
		err = wsjson.Read(ctx, ws, &f)
		cancel()
		if err != nil {
			break
		}
		w.mu.Lock()
		lv.seen = time.Now()
		if f.ID == "" && f.Res != nil {
			lv.last, lv.at = f.Res, lv.seen
		}
		w.mu.Unlock()
		switch {
		case f.ID != "" && f.Res != nil:
			l.mu.Lock()
			ch := l.pending[f.ID]
			delete(l.pending, f.ID)
			l.mu.Unlock()
			if ch != nil {
				ch <- *f.Res
			}
		case f.Res == nil: // 回应心跳，车辆据此判断主控还在
			ctx, cancel := context.WithTimeout(context.Background(), beatEvery)
			err = wsjson.Write(ctx, ws, frame{})
			cancel()
		}
		if err != nil {
			break
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if lv.link == l {
		lv.link = nil
		if c := w.st.Cars[id]; c != nil {
			c.LastSeen = lv.seen.Unix()
			if e := w.save(); e != nil {
				log.Print(e)
			}
		}
		log.Printf("车辆离线 car=%s: %v", id, err)
	}
}

func (w *Web) agentGone(id string, r *http.Request) bool {
	_, secret, _ := strings.Cut(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	c := w.st.Cars[id]
	return c == nil || !same(c.KeyHash, hashKey(secret))
}

var errOffline = errors.New("车辆离线，操作没有执行")

// call 让车辆执行一个固定操作并等待结果。
func (w *Web) call(car string, r Request, timeout time.Duration) (Response, error) {
	w.mu.Lock()
	var l *link
	if lv := w.live[car]; lv != nil {
		l = lv.link
	}
	w.mu.Unlock()
	if l == nil {
		return Response{}, errOffline
	}
	id, ch := randHex(8), make(chan Response, 1)
	l.mu.Lock()
	l.pending[id] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.pending, id)
		l.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	unsure := errors.New("车辆没有及时回应，请刷新后确认操作是否已完成")
	wctx, wcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer wcancel()
	if err := wsjson.Write(wctx, l.ws, frame{ID: id, Req: &r}); err != nil {
		return Response{}, unsure
	}
	select {
	case res := <-ch:
		if res.Error != "" {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-l.done:
	case <-ctx.Done():
	}
	return Response{}, unsure
}

func (w *Web) do(car string, r Request) error {
	_, err := w.call(car, r, 3*time.Minute)
	return err
}

// freshen 在有人看页面时才向车辆要最新状态，平时只有心跳，省流量。
// 同一辆车的并发刷新会合并为一次请求，避免多人同时打开页面时压垮小内存车辆。
func (w *Web) freshen(cars ...string) {
	var wg sync.WaitGroup
	for _, id := range cars {
		w.mu.Lock()
		lv := w.live[id]
		if lv == nil || lv.link == nil || time.Since(lv.at) <= staleAfter {
			w.mu.Unlock()
			continue
		}
		if wait := lv.freshening; wait != nil {
			w.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-wait
			}()
			continue
		}
		done := make(chan struct{})
		lv.freshening = done
		w.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				w.mu.Lock()
				if lv.freshening == done {
					lv.freshening = nil
				}
				w.mu.Unlock()
				close(done)
			}()
			res, err := w.call(id, Request{Op: "list"}, 4*time.Second)
			if err != nil {
				return
			}
			w.mu.Lock()
			lv.last, lv.at = &res, time.Now()
			w.mu.Unlock()
		}()
	}
	wg.Wait()
}

func (w *Web) removeCar(id string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := w.st.Cars[id]
	if c == nil {
		return errors.New("车辆不存在")
	}
	delete(w.st.Cars, id)
	maps.DeleteFunc(w.st.Codes, func(_ string, j *joinCode) bool { return j.Car == id })
	for _, n := range c.Seats {
		w.dropIfSeatless(n)
	}
	if lv := w.live[id]; lv != nil && lv.link != nil {
		go lv.link.ws.Close(websocket.StatusPolicyViolation, "车辆已从面板移除")
	}
	delete(w.live, id)
	return w.save()
}

// ---------- 账号与车位（以下函数要求已持有 w.mu） ----------

func (w *Web) hasSeat(car, name string) bool {
	c := w.st.Cars[car]
	return c != nil && slices.Contains(c.Seats, name)
}

func (w *Web) seatsOf(name string) (ids []string) {
	for _, id := range w.carIDs() {
		if w.hasSeat(id, name) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (w *Web) carIDs() []string {
	return slices.SortedFunc(maps.Keys(w.st.Cars), func(a, b string) int {
		return strings.Compare(w.st.Cars[a].Name+a, w.st.Cars[b].Name+b)
	})
}

func (w *Web) dropIfSeatless(name string) {
	if len(w.seatsOf(name)) == 0 {
		delete(w.st.Accounts, name)
		w.dropSessions(name, "")
	}
}

// ---------- 网页终端 ----------

func (w *Web) agentTTY(rw http.ResponseWriter, r *http.Request, id string) {
	car := w.agentCar(r)
	w.mu.Lock()
	t := w.waits[id]
	if t == nil || car == "" || t.car != car { // 一辆车不能接别的车的终端
		w.mu.Unlock()
		http.Error(rw, "终端不存在", http.StatusForbidden)
		return
	}
	delete(w.waits, id)
	w.mu.Unlock()
	ws, err := accept(rw, r, 256<<10)
	if err != nil {
		return
	}
	select {
	case t.ch <- ws:
	case <-t.done:
		ws.CloseNow()
	}
}

func (w *Web) browserTTY(rw http.ResponseWriter, r *http.Request, s *session, car, name string) {
	ws, err := accept(rw, r, 256<<10)
	if err != nil {
		return
	}
	defer ws.CloseNow()
	id := randHex(16)
	t := &ttyWait{car: car, ch: make(chan *websocket.Conn), done: make(chan struct{})}
	defer close(t.done)
	w.mu.Lock()
	full := w.ttys >= maxTTYs
	if !full {
		w.ttys++
		w.waits[id] = t
	}
	w.mu.Unlock()
	if full {
		ws.Close(websocket.StatusTryAgainLater, "打开的终端太多，请稍后再试")
		return
	}
	defer func() {
		w.mu.Lock()
		w.ttys--
		delete(w.waits, id)
		w.mu.Unlock()
	}()
	q := r.URL.Query()
	req := Request{Op: "tty", Name: name, TTY: id}
	if app := q.Get("run"); ttyApps[app] != "" {
		req.Run = app
	}
	fmt.Sscanf(q.Get("cols")+" "+q.Get("rows"), "%d %d", &req.Cols, &req.Rows)
	errc := make(chan error, 1)
	go func() {
		if _, err := w.call(car, req, 20*time.Second); err != nil {
			errc <- err
		}
	}()
	var agent *websocket.Conn
	select {
	case agent = <-t.ch:
	case err := <-errc:
		ws.Close(websocket.StatusTryAgainLater, reason(err.Error()))
		return
	case <-s.ctx.Done():
		ws.Close(websocket.StatusNormalClosure, "登录已失效，请重新登录")
		return
	case <-r.Context().Done():
		return
	case <-time.After(25 * time.Second):
		ws.Close(websocket.StatusTryAgainLater, "车辆没有及时回应")
		return
	}
	defer agent.CloseNow()
	log.Printf("终端打开 id=%s by=%s car=%s user=%s from=%s", id, s.User, car, name, w.clientKey(r))
	start := time.Now()
	why := pipe(s.ctx, ws, agent)
	log.Printf("终端关闭 id=%s 时长=%s: %s", id, time.Since(start).Round(time.Second), why)
}

// reason 截到 WebSocket 允许的长度，且不切断汉字。
func reason(s string) string {
	for len(s) > 120 {
		r := []rune(s)
		s = string(r[:len(r)-1])
	}
	return s
}

// pipe 双向转发，直到一方断开或登录失效。
func pipe(parent context.Context, a, b *websocket.Conn) string {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	cp := func(dst, src *websocket.Conn) {
		for {
			// 不用 ctx：取消读取会直接断开连接，对方就收不到关闭原因。
			t, p, err := src.Read(context.Background())
			if err == nil {
				wctx, c := context.WithTimeout(context.Background(), time.Minute)
				err = dst.Write(wctx, t, p)
				c()
			}
			if err != nil {
				cancel(err)
				return
			}
		}
	}
	go cp(a, b)
	go cp(b, a)
	for _, c := range []*websocket.Conn{a, b} {
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(25 * time.Second):
				}
				pctx, pc := context.WithTimeout(context.Background(), time.Minute)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					cancel(errors.New("连接中断"))
				}
			}
		}()
	}
	<-ctx.Done()
	why := "连接已断开"
	var ce websocket.CloseError
	if parent.Err() != nil {
		why = "登录已失效，请重新登录"
	} else if errors.As(context.Cause(ctx), &ce) && ce.Reason != "" {
		why = ce.Reason
	}
	var wg sync.WaitGroup
	for _, c := range []*websocket.Conn{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); c.Close(websocket.StatusNormalClosure, reason(why)) }()
	}
	wg.Wait()
	return why
}
