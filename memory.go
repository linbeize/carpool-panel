package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	cgUsers       = "/sys/fs/cgroup/user.slice"
	checkEvery    = 2 * time.Second
	userGrace     = 10 * time.Second // 单人超线持续多久才清理
	poolGrace     = 4 * time.Second  // 整机超线持续多久才清理
	hostReserveMB = 30               // 整机可用内存低于此值且 swap 将满，视为紧张
	keepEvents    = 5

	// Linux amd64/arm64 通用系统调用号（5.3+）。
	sysPidfdSendSignal = 424
	sysPidfdOpen       = 434
)

// Event 是一次内存超限记录，展示给车友看。
type Event struct {
	Time   string `json:"time"`
	Proc   string `json:"proc"`
	MB     int    `json:"mb"`
	Reason string `json:"reason"`
}

// ---------- zram ----------

func (h *Helper) setupZram() error {
	if h.cfg.ZramMB < 0 {
		return nil
	}
	mb := h.cfg.ZramMB
	if mb == 0 {
		mb = hostInfo().MemTotalMB / 2
	}
	b, err := os.ReadFile("/proc/swaps")
	if err != nil {
		return err
	}
	if !strings.Contains(string(b), "/dev/zram") {
		if _, err := run("modprobe", "zram"); err != nil {
			return err
		}
		dev, err := run("zramctl", "--find", "--size", fmt.Sprintf("%dM", mb), "--algorithm", "zstd")
		if err != nil {
			return err
		}
		dev = strings.TrimSpace(dev)
		if !strings.HasPrefix(dev, "/dev/zram") {
			return fmt.Errorf("zramctl 返回 %q", dev)
		}
		// 数据压不动时，限制 zram 自己最多占用的真实内存。
		limit := "/sys/block/" + filepath.Base(dev) + "/mem_limit"
		if err := os.WriteFile(limit, []byte(fmt.Sprintf("%dM", mb/2)), 0600); err != nil {
			return err
		}
		if _, err := run("mkswap", "-L", "carpool", dev); err != nil {
			return err
		}
		if _, err := run("swapon", "-p", "100", dev); err != nil {
			return err
		}
	}
	h.swapOn = true
	// zram 很快：一次只换一页，并且宁可压缩内存也不要反复丢缓存、重新读盘。
	_, err = run("sysctl", "-qw", "vm.page-cluster=0", "vm.swappiness=100")
	return err
}

func (h *Helper) userSwapMB() int {
	if !h.swapOn {
		return 0
	}
	return h.cfg.UserSwapMB
}

// ---------- 读取用量 ----------

type memUse struct{ used, swap uint64 } // 字节；used 不含可回收缓存

func readUint(path string) uint64 {
	b, _ := os.ReadFile(path)
	n, _ := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	return n
}

func cgroupMem(dir string) (memUse, uint64) {
	b, err := os.ReadFile(dir + "/memory.stat")
	if err != nil {
		return memUse{}, 0
	}
	used, cache := splitMemory(readUint(dir+"/memory.current"), string(b))
	return memUse{used, readUint(dir + "/memory.swap.current")}, cache
}

func userCgroup(u *User) string { return fmt.Sprintf("%s/user-%d.slice", cgUsers, u.UID) }

func parseKV(s, key string) uint64 {
	for _, l := range strings.Split(s, "\n") {
		f := strings.Fields(l)
		if len(f) >= 2 && strings.TrimSuffix(f[0], ":") == key {
			n, _ := strconv.ParseUint(f[1], 10, 64)
			return n
		}
	}
	return 0
}

// zramStats 汇总所有 zram 设备的压缩后真实内存占用，并判断是否接近 mem_limit 上限。
func zramStats() (realBytes uint64, tight bool) {
	paths, _ := filepath.Glob("/sys/block/zram*/mm_stat")
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		used, lim := parseZramStat(string(b))
		realBytes += used
		if lim > 0 && used*100 >= lim*90 {
			tight = true
		}
	}
	return realBytes, tight
}

// parseZramStat 从 mm_stat 取出 mem_used_total（第 3 列）和 mem_limit（第 4 列）。
func parseZramStat(s string) (used, limit uint64) {
	f := strings.Fields(s)
	if len(f) > 2 {
		used, _ = strconv.ParseUint(f[2], 10, 64)
	}
	if len(f) > 3 {
		limit, _ = strconv.ParseUint(f[3], 10, 64)
	}
	return used, limit
}

// over 判断是否超过 pct%。额度 = 内存 + 真正还能用到的 swap，
// 所以 zram 被占满后额度会自动缩小，不会一直卡在满载状态。
func over(m memUse, maxMem, maxSwap, swapFree uint64, pct int) bool {
	total := maxMem + min(maxSwap, m.swap+swapFree)
	return (m.used+m.swap)*100 >= total*uint64(pct)
}

// poolTight 判断整机内存池是否紧张。整机 swap 额度不超过所有车友可用 swap 之和，
// 避免人少时整机阈值高到永远不会触发。
func poolTight(pool memUse, poolMB int, swapTotal, swapFree, avail, userSwap uint64, users, killPct int) bool {
	const mib = 1 << 20
	poolSwap := swapTotal
	if userSwap == 0 {
		poolSwap = 0
	} else if users > 0 {
		poolSwap = min(swapTotal, uint64(users)*userSwap)
	}
	return over(pool, uint64(poolMB)*mib, poolSwap, swapFree, killPct) ||
		(avail < hostReserveMB*mib && swapFree*10 <= swapTotal)
}

// pickVictim 选出超过保底最多的用户；大家都没超过保底时返回空。
func pickVictim(use map[string]memUse, guarantee uint64) string {
	name, most := "", guarantee
	for n, m := range use {
		if t := m.used + m.swap; t > most || (t == most && t > guarantee && n < name) {
			name, most = n, t
		}
	}
	return name
}

// ---------- 清理 ----------

func safeProcName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-", r) {
			return r
		}
		return -1
	}, s)
	if s == "" {
		return "unknown"
	}
	return s
}

func procStatus(pid int) (uid int, name string, kb uint64, err error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, "", 0, err
	}
	s := string(b)
	first, _, _ := strings.Cut(s, "\n")
	name = safeProcName(strings.TrimSpace(strings.TrimPrefix(first, "Name:")))
	return int(parseKV(s, "Uid")), name, parseKV(s, "RssAnon") + parseKV(s, "RssShmem") + parseKV(s, "VmSwap"), nil
}

var errStillExiting = errors.New("上次结束的进程还在退出")

// killLargest 结束该用户占用最高的一个进程。last 是上次对他动手的进程；
// 它若还没退出完，就先等它，不重复记录，也不连带杀别的进程。
func killLargest(u *User, last string) (name string, mb int, id string, err error) {
	best, bestKB := 0, uint64(0)
	filepath.WalkDir(userCgroup(u), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.Name() != "cgroup.procs" {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, f := range strings.Fields(string(b)) {
			pid, _ := strconv.Atoi(f)
			if uid, _, kb, err := procStatus(pid); err == nil && uid == u.UID && kb > bestKB {
				best, bestKB = pid, kb
			}
		}
		return nil
	})
	if best == 0 {
		return "", 0, "", errors.New("没有可结束的进程")
	}
	// 先用 pidfd 固定住该进程再核对属主，真正避免 PID 被复用而误杀别人。
	pidfd, _, errno := syscall.Syscall(sysPidfdOpen, uintptr(best), 0, 0)
	if errno != 0 && errno != syscall.ENOSYS {
		return "", 0, "", errors.New("进程已退出")
	}
	if errno == 0 {
		defer syscall.Close(int(pidfd))
	}
	uid, name, kb, err := procStatus(best)
	id = procID(best)
	if err != nil || uid != u.UID || id == "" {
		return "", 0, "", errors.New("进程已退出")
	}
	if id == last {
		return name, int(kb / 1024), id, errStillExiting
	}
	if errno == 0 {
		if _, _, e := syscall.Syscall6(sysPidfdSendSignal, pidfd, uintptr(syscall.SIGKILL), 0, 0, 0, 0); e != 0 {
			return name, int(kb / 1024), id, e
		}
		return name, int(kb / 1024), id, nil
	}
	return name, int(kb / 1024), id, syscall.Kill(best, syscall.SIGKILL)
}

// procID 用 PID 加启动时间唯一标识一个进程，PID 被复用也不会混淆。
func procID(pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	return startID(pid, string(b))
}

func startID(pid int, stat string) string {
	f := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:]) // 进程名里可能有空格和括号
	if len(f) < 20 {
		return ""
	}
	return fmt.Sprintf("%d-%s", pid, f[19])
}

func (h *Helper) addEvent(u *User, proc string, mb int, reason string) {
	u.Events = append(u.Events, Event{time.Now().In(zone).Format("01-02 15:04"), proc, mb, reason})
	if n := len(u.Events); n > keepEvents {
		u.Events = u.Events[n-keepEvents:]
	}
	if err := errors.Join(h.save(), h.writeInfo(u)); err != nil {
		log.Printf("记录 %s 的内存事件: %v", u.Name, err)
	}
}

func (h *Helper) reap(u *User, reason string) error {
	name, mb, id, err := killLargest(u, h.lastKill[u.Name])
	if errors.Is(err, errStillExiting) {
		return err
	}
	log.Printf("内存清理 user=%s proc=%s mb=%d reason=%s err=%v", u.Name, name, mb, reason, err)
	if err == nil {
		h.lastKill[u.Name] = id
		h.addEvent(u, name, mb, reason)
	}
	return err
}

type memWatch struct {
	userSince map[string]time.Time
	oomKills  map[string]uint64
	poolSince time.Time
}

func (h *Helper) checkMemory(w *memWatch, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	const mib = 1 << 20
	b, _ := os.ReadFile("/proc/meminfo")
	info := string(b)
	swapFree, swapTotal, avail := parseKV(info, "SwapFree")*1024, parseKV(info, "SwapTotal")*1024, parseKV(info, "MemAvailable")*1024
	if _, zramTight := zramStats(); zramTight {
		// zram 接近 mem_limit 时会拒绝继续换出，即便逻辑 SwapFree 仍有剩余。
		swapFree = 0
	}
	userSwap := uint64(h.userSwapMB()) * mib
	use := map[string]memUse{}
	for name := range w.oomKills {
		if h.reg.Users[name] == nil {
			delete(w.oomKills, name)
			delete(w.userSince, name)
		}
	}
	us := h.sorted()
	reaped := false
	for _, u := range us {
		m, _ := cgroupMem(userCgroup(u))
		use[u.Name] = m

		// 涨得太快时系统会先动手（个人或整机用满），也记下来让车友知道原因。
		ev, _ := os.ReadFile(userCgroup(u) + "/memory.events")
		kills := parseKV(string(ev), "oom_kill")
		if old, seen := w.oomKills[u.Name]; seen && kills > old {
			h.addEvent(u, "", 0, "内存不足，有进程被系统结束")
		}
		w.oomKills[u.Name] = kills

		if !over(m, uint64(u.Limits.MemMB)*mib, userSwap, swapFree, h.cfg.KillPct) {
			delete(w.userSince, u.Name)
			continue
		}
		since, ok := w.userSince[u.Name]
		if !ok {
			w.userSince[u.Name] = now
		} else if !reaped && now.Sub(since) >= userGrace {
			switch err := h.reap(u, "超出个人内存额度"); {
			case err == nil:
				delete(w.userSince, u.Name)
				reaped = true
			case !errors.Is(err, errStillExiting): // 没有能结束的进程，过一个宽限期再试，免得刷日志
				w.userSince[u.Name] = now
			}
		}
	}
	if reaped {
		w.poolSince = time.Time{} // 等下一轮重新评估整机
		return
	}

	pool, _ := cgroupMem(cgUsers)
	if !poolTight(pool, h.cfg.PoolMB, swapTotal, swapFree, avail, userSwap, len(us), h.cfg.KillPct) {
		w.poolSince = time.Time{}
		return
	}
	if w.poolSince.IsZero() {
		w.poolSince = now
	} else if now.Sub(w.poolSince) >= poolGrace {
		w.poolSince = time.Time{}
		if name := pickVictim(use, uint64(h.cfg.GuaranteeMB)*mib); name != "" {
			h.reap(h.reg.Users[name], "整机内存紧张")
		} else {
			log.Print("整机内存紧张，但没有车友超过保底")
		}
	}
}

func (h *Helper) watchMemory(ctx context.Context) {
	w := &memWatch{userSince: map[string]time.Time{}, oomKills: map[string]uint64{}}
	t := time.NewTicker(checkEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			h.checkMemory(w, now)
		}
	}
}
