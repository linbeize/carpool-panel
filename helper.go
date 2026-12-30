package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"syscall"
	"time"
)

const (
	defaultIOMB      = 20
	trafficFlushSpan = 2 * time.Minute // 仅流量变化时降低落盘频率，减少小盘 fsync
)

type registry struct {
	Version int              `json:"version"`
	NextUID int              `json:"next_uid"` // 只增不减，避免新用户继承旧用户遗留的文件
	Users   map[string]*User `json:"users"`
}

type sample struct{ cpu, rx, tx uint64 }

type Helper struct {
	mu       sync.Mutex
	cfg      Config
	reg      registry
	usage    map[string]Usage
	last     map[string]sample
	lastAt   time.Time
	dirty    bool
	lastSave time.Time
	netTick  int
	warnings []string
	swapOn   bool
	v6       map[int]netip.Addr // 已生效的独享地址
	v6Err    string
	lastKill map[string]string
	ttys     map[string]int // 每人打开的网页终端数
}

// migrate 补上旧版本状态里没有的设置。
func (h *Helper) migrate() {
	if h.reg.Version < 2 { // 2：增加磁盘读写限速
		for _, u := range h.reg.Users {
			u.Limits.IOMB = defaultIOMB
		}
		h.reg.Version = 2
	}
}

func (h *Helper) save() error {
	if err := writeJSON(h.cfg.HelperState, h.reg); err != nil {
		return err
	}
	h.dirty, h.lastSave = false, time.Now()
	return nil
}

func (h *Helper) sorted() []*User {
	us := make([]*User, 0, len(h.reg.Users))
	for _, u := range h.reg.Users {
		us = append(us, u)
	}
	sort.Slice(us, func(i, j int) bool { return us[i].Slot < us[j].Slot })
	return us
}

func (h *Helper) ports(u *User) (int, int) {
	from := h.cfg.PortBase + u.Slot*h.cfg.PortsPerUser
	return from, from + h.cfg.PortsPerUser - 1
}

func (h *Helper) freeSlot() (int, error) {
	used := map[int]bool{}
	for _, u := range h.reg.Users {
		used[u.Slot] = true
	}
	for i := 0; i < h.cfg.MaxUsers; i++ {
		if !used[i] {
			return i, nil
		}
	}
	return 0, errors.New("人数已满")
}

// enforce 让系统账号的锁定状态与应有状态一致。
func (h *Helper) enforce(u *User) error {
	want := u.blockReason(time.Now()) != ""
	if want == u.Locked {
		return nil
	}
	if want {
		if err := lockAccount(u); err != nil {
			return err
		}
	} else if err := unlockAccount(u); err != nil {
		return err
	}
	u.Locked = want
	if !want {
		startAutostart(u)
	}
	return h.save()
}

func (h *Helper) create(r Request) error {
	if !passRE.MatchString(r.Password) {
		return errors.New("密码须为 10–72 位可见字符")
	}
	if h.reg.Users[r.Name] != nil {
		return errors.New("用户名已存在")
	}
	if _, err := user.Lookup(r.Name); err == nil {
		return errors.New("系统里已有同名用户")
	}
	if _, err := user.LookupGroup(r.Name); err == nil {
		return errors.New("系统里已有同名用户组")
	}
	if _, err := os.Lstat("/home/" + r.Name); err == nil {
		return errors.New("家目录已存在")
	}
	slot, err := h.freeSlot()
	if err != nil {
		return err
	}
	if h.reg.NextUID > uidMax {
		return errors.New("UID 已用完")
	}
	u := &User{Name: r.Name, UID: h.reg.NextUID, Slot: slot, Limits: r.Limits, Expires: r.Expires, Month: month()}
	h.reg.NextUID++
	h.reg.Users[u.Name] = u
	// 先记账再动系统：中途崩溃时面板里仍能看到并删除它。
	if err := h.save(); err != nil {
		delete(h.reg.Users, u.Name)
		return err
	}
	err = func() error {
		// 限额先于账号生效。
		if err := h.applyLimits(u); err != nil {
			return err
		}
		if err := addAccount(u); err != nil {
			return err
		}
		if err := setDiskQuota(u); err != nil {
			return err
		}
		if err := setPassword(u.Name, r.Password); err != nil {
			return err
		}
		h.syncNet()                            // 失败时先共享，后台会继续重试
		if err := h.writeInfo(u); err != nil { // 地址生效后再写一次，首次登录就能看到
			return err
		}
		return h.enforce(u)
	}()
	if err != nil {
		if e := h.remove(u); e != nil {
			log.Printf("回滚 %s 失败: %v", u.Name, e)
		}
	}
	return err
}

func (h *Helper) remove(u *User) error {
	if err := removeAccount(u); err != nil {
		return err
	}
	delete(h.reg.Users, u.Name)
	delete(h.usage, u.Name)
	delete(h.last, u.Name)
	delete(h.lastKill, u.Name)
	if err := h.save(); err != nil {
		return err
	}
	h.syncNet()
	return h.applyFirewall()
}

func (h *Helper) v6Text(u *User) string {
	if a, ok := h.v6[u.UID]; ok {
		return a.String()
	}
	return ""
}

func (h *Helper) handle(r Request) (Response, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var res Response
	if r.Op == "list" {
		res.Host = hostInfo()
		res.Host.SSHHost, res.Host.SSHPort, res.Host.PoolMB = h.cfg.SSHHost, h.cfg.SSHPort, h.cfg.PoolMB
		res.Host.GuaranteeMB, res.Host.IPv6Mode, res.Host.AgentVer = h.cfg.GuaranteeMB, h.cfg.IPv6Mode, version
		res.Host.Warnings = h.warnings
		if h.v6Err != "" {
			res.Host.Warnings = append(slices.Clone(h.warnings), "独享 IPv6 未生效，暂时共享："+h.v6Err)
		}
		for _, u := range h.sorted() {
			from, to := h.ports(u)
			res.Users = append(res.Users, UserView{User: *u, Usage: h.usage[u.Name], PortFrom: from, PortTo: to, IPv6: h.v6Text(u), Reason: u.blockReason(time.Now())})
		}
		return res, nil
	}
	if !nameRE.MatchString(r.Name) {
		return res, errors.New("用户名须为 3–16 位小写字母或数字，字母开头")
	}
	if r.Op == "create" || r.Op == "update" {
		if err := r.Limits.validate(h.cfg.PoolMB); err != nil {
			return res, err
		}
		if err := validDate(r.Expires); err != nil {
			return res, err
		}
	}
	if r.Op == "create" {
		return res, h.create(r)
	}
	// 其余操作只能作用于本面板创建的用户。
	u := h.reg.Users[r.Name]
	if u == nil {
		return res, errors.New("用户不存在")
	}
	switch r.Op {
	case "update":
		u.Limits, u.Expires = r.Limits, r.Expires
		if err := h.save(); err != nil {
			return res, err
		}
		if err := h.applyLimits(u); err != nil {
			return res, err
		}
		if err := setDiskQuota(u); err != nil {
			return res, err
		}
		return res, h.enforce(u)
	case "suspend", "resume":
		u.Suspended = r.Op == "suspend"
		if err := h.save(); err != nil {
			return res, err
		}
		return res, h.enforce(u)
	case "reset_traffic":
		u.RxBytes, u.TxBytes = 0, 0
		if err := h.save(); err != nil {
			return res, err
		}
		if err := h.writeInfo(u); err != nil {
			log.Printf("写入 %s 的用量页: %v", u.Name, err)
		}
		return res, h.enforce(u)
	case "restart":
		if u.Locked {
			return res, errors.New("账号已停用")
		}
		killAll(u)
		startAutostart(u)
		return res, nil
	case "password":
		if !passRE.MatchString(r.Password) {
			return res, errors.New("密码须为 10–72 位可见字符")
		}
		if err := setPassword(u.Name, r.Password); err != nil {
			return res, err
		}
		if u.Locked { // chpasswd 会顺带解除密码锁，重新锁上
			return res, lockAccount(u)
		}
		return res, nil
	case "getkeys":
		k, err := readKeys(u)
		res.Keys = k
		return res, err
	case "setkeys":
		k, err := cleanKeys(r.Keys)
		if err != nil {
			return res, err
		}
		return res, writeKeys(u, k)
	case "delete":
		return res, h.remove(u)
	}
	return res, errors.New("未知操作")
}

// serve 执行一个请求并记日志；本机 socket 和主控走同一条路。
func (h *Helper) serve(from string, req Request) Response {
	res, err := h.handle(req)
	if req.Op != "list" && req.Op != "getkeys" {
		log.Printf("op=%s user=%q from=%s err=%v", req.Op, req.Name, from, err)
	}
	if err != nil {
		res = Response{Error: err.Error()}
	}
	return res
}

func month() string { return time.Now().In(zone).Format("2006-01") }

// tick 采集用量、累计流量，并处理到期与超量。
func (h *Helper) tick() {
	h.mu.Lock()
	defer h.mu.Unlock()
	// IPv6 巡检每 60 秒做一次（开通/删除时仍会立即同步），减少每 15 秒 fork ip 命令。
	if h.netTick%4 == 0 {
		h.syncNet()
	}
	h.netTick++
	us := h.sorted()
	now := time.Now()
	dt := now.Sub(h.lastAt).Seconds()
	disk := diskUsage()
	stats := sliceStats(us)
	flushNow := false
	for _, u := range us {
		s := stats[u.UID]
		old, seen := h.last[u.Name]
		use := Usage{MemBytes: s.mem, MemCache: s.cache, MemSwap: s.swap, Tasks: s.tasks, DiskKB: disk[u.UID]}
		if seen && dt > 0 && s.cpu >= old.cpu {
			use.CPUPct = float64(s.cpu-old.cpu) / 1e6 / dt * 100
		}
		h.usage[u.Name] = use
		if m := month(); u.Month != m {
			u.Month, u.RxBytes, u.TxBytes, h.dirty, flushNow = m, 0, 0, true, true
		}
		// 首次采样（面板刚启动）只建立基线，不重复累计。
		if seen {
			rx, tx := delta(s.rx, old.rx), delta(s.tx, old.tx)
			if rx+tx > 0 {
				u.RxBytes += rx
				u.TxBytes += tx
				h.dirty = true
			}
		}
		if err := h.writeInfo(u); err != nil {
			log.Printf("写入 %s 的用量页: %v", u.Name, err)
		}
		h.last[u.Name] = sample{s.cpu, s.rx, s.tx}
		if err := h.enforce(u); err != nil {
			log.Printf("处理 %s 状态失败: %v", u.Name, err)
		}
	}
	h.lastAt = now
	if h.dirty && (flushNow || time.Since(h.lastSave) >= trafficFlushSpan) {
		if err := h.save(); err != nil {
			log.Printf("保存状态失败: %v", err)
		}
	}
}

// slice 重建后计数会归零。
func delta(cur, old uint64) uint64 {
	if cur < old {
		return cur
	}
	return cur - old
}

func runHelper(cfg Config) {
	if os.Geteuid() != 0 {
		log.Fatal("helper 需要 root")
	}
	h := &Helper{cfg: cfg, usage: map[string]Usage{}, last: map[string]sample{}, lastKill: map[string]string{}, ttys: map[string]int{}}
	h.reg = registry{NextUID: uidMin, Users: map[string]*User{}}
	fresh := false
	if b, err := os.ReadFile(cfg.HelperState); err == nil {
		if err := json.Unmarshal(b, &h.reg); err != nil {
			log.Fatalf("状态文件损坏: %v", err)
		}
	} else if !os.IsNotExist(err) {
		log.Fatal(err)
	} else {
		fresh = true
	}
	if h.migrate(); !fresh {
		if err := h.save(); err != nil {
			log.Fatal(err)
		}
	}
	h.setupHost()

	// /run 在重启后清空，用它判断是否为开机后首次启动。
	marker := filepath.Join(filepath.Dir(cfg.Socket), "booted")
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		for _, u := range h.sorted() {
			if u.blockReason(time.Now()) == "" {
				startAutostart(u)
			}
		}
		os.WriteFile(marker, nil, 0600)
	}

	os.Remove(cfg.Socket)
	syscall.Umask(0177)
	ln, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		log.Fatal(err)
	}
	syscall.Umask(0077) // socket 只有 root 能用，供本机排查
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go h.watchMemory(ctx)
	go h.runAgent(ctx)
	go func() {
		last := ""
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			h.tick()
			msg := ""
			if err := grantRaw(nexttrace); err != nil {
				msg = err.Error()
			}
			if msg != last && msg != "" { // 同样的问题只记一次
				log.Print(msg)
			}
			last = msg
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	srv := &http.Server{ReadTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(h.serve("local", req))
	})}
	go func() {
		<-ctx.Done()
		log.Print("收到退出信号，保存状态并停止 helper ...")
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Print("helper 就绪")
	err = srv.Serve(ln)
	h.mu.Lock()
	if h.dirty {
		if e := h.save(); e != nil {
			log.Printf("退出前保存状态失败: %v", e)
		}
	}
	h.mu.Unlock()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(fmt.Errorf("helper 退出: %w", err))
	}
}
