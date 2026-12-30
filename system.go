package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var cmdEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}

func runIn(stdin string, cred *syscall.Credential, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Env, c.Dir, c.Stdin = cmdEnv, "/", strings.NewReader(stdin)
	c.WaitDelay = 2 * time.Second
	if cred != nil {
		c.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %v: %s", name, err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

func run(name string, args ...string) (string, error) { return runIn("", nil, name, args...) }

func sliceName(u *User) string { return fmt.Sprintf("user-%d.slice", u.UID) }
func dropinDir(u *User) string { return "/etc/systemd/system/" + sliceName(u) + ".d" }

// ---------- 整机初始化（每次启动执行，重复执行无副作用） ----------

func (h *Helper) setupHost() {
	warn := func(what string, err error) {
		if err != nil {
			log.Printf("警告: %s: %v", what, err)
			h.warnings = append(h.warnings, what+"："+err.Error())
		}
	}
	warn("zram 未启用", h.setupZram())
	// 所有登录用户共享一个内存池，车友打满时不会挤死系统服务；root 会话单独保护。
	warn("内存池未生效", errors.Join(
		writeUnit("/etc/systemd/system/user.slice.d/50-carpool.conf",
			fmt.Sprintf("[Slice]\nMemoryMax=%dM\nCPUWeight=50\n", h.cfg.PoolMB)),
		writeUnit("/etc/systemd/system/user-0.slice.d/50-carpool.conf",
			"[Slice]\nMemoryLow=48M\nCPUWeight=1000\n")))
	for _, u := range h.sorted() {
		warn("用户 "+u.Name+" 限额未写入", h.writeDropin(u))
	}
	_, err := run("systemctl", "daemon-reload")
	warn("systemd 重载失败", err)
	_, err = run("systemctl", "set-property", "--runtime", "user.slice", fmt.Sprintf("MemoryMax=%dM", h.cfg.PoolMB), "CPUWeight=50")
	warn("内存池未生效", err)
	opts := "remount,hidepid=invisible"
	if h.cfg.ProcGroup != "" {
		g, err := user.LookupGroup(h.cfg.ProcGroup)
		warn("proc_group 无效", err)
		if err == nil {
			opts += ",gid=" + g.Gid
		}
	}
	_, err = run("mount", "-o", opts, "/proc")
	warn("进程隐藏未生效", err)
	_, err = run("sysctl", "-qw", "kernel.unprivileged_userns_clone=0")
	warn("未能关闭非特权 user namespace", err)
	// 内存超限时内核会往控制台打印大段报告。有些 VPS 的串口很慢，会让整机卡住几秒到几十秒。
	// 这里只关控制台输出，日志仍完整保留在 journal。
	_, err = run("sysctl", "-qw", "kernel.printk=3 4 1 7", "vm.oom_dump_tasks=0")
	warn("未能减少内核控制台输出", err)
	h.syncNet()
	warn("防火墙规则未生效", h.applyFirewall())
	if err := enableQuota(); err != nil {
		warn("磁盘配额未生效", err)
		return
	}
	for _, u := range h.sorted() {
		if !u.Locked || accountExists(u) {
			warn("用户 "+u.Name+" 配额未生效", setDiskQuota(u))
		}
	}
}

func writeUnit(path, body string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		return err
	}
	return errors.Join(os.Chmod(filepath.Dir(path), 0755), os.Chmod(path, 0644))
}

func quotaOn() bool {
	out, _ := run("quotaon", "-pu", "/") // 开启时退出码非 0，只看输出
	return strings.Contains(out, "is on")
}

// enableQuota 不改 fstab：即使配额出问题也不影响系统开机。
func enableQuota() error {
	if quotaOn() {
		return nil
	}
	if _, err := run("mount", "-o", "remount,usrjquota=aquota.user,jqfmt=vfsv1", "/"); err != nil {
		return err
	}
	if _, err := os.Stat("/aquota.user"); os.IsNotExist(err) {
		if _, err := run("quotacheck", "-cum", "/"); err != nil {
			return err
		}
	}
	if _, err := run("quotaon", "-u", "/"); err != nil {
		return err
	}
	if !quotaOn() {
		return errors.New("quotaon 执行后仍未开启")
	}
	return nil
}

// ---------- 单个用户的限额 ----------

func (h *Helper) writeDropin(u *User) error {
	from, to := h.ports(u)
	l := u.Limits
	quota := ""
	if l.CPUQuota > 0 {
		quota = fmt.Sprintf("%d%%", l.CPUQuota)
	}
	return writeUnit(dropinDir(u)+"/50-carpool.conf", fmt.Sprintf(`[Slice]
MemoryMax=%dM
MemorySwapMax=%dM
TasksMax=%d
CPUWeight=%d
CPUQuota=%s
IPAccounting=yes
%s
%s`, l.MemMB, h.userSwapMB(), l.Tasks, l.CPUWeight, quota, strings.Join(ioProps(l), "\n"), bindRules(from, to)))
}

// ioProps 限制系统盘读写。小文件随机读写靠次数拖慢磁盘，所以带宽之外还限制每秒次数。
// zram 不是磁盘，不受影响。
func ioProps(l Limits) []string {
	bw, iops := "infinity", "infinity"
	if l.IOMB > 0 {
		bw, iops = fmt.Sprintf("%dM", l.IOMB), strconv.Itoa(max(200, l.IOMB*50))
	}
	return []string{"IOReadBandwidthMax=/ " + bw, "IOWriteBandwidthMax=/ " + bw, "IOReadIOPSMax=/ " + iops, "IOWriteIOPSMax=/ " + iops}
}

// bindRules 禁止绑定自己端口段以外的端口，但放行端口 0（由系统随机分配）：
// Go 程序靠它探测 IPv6、收发 UDP；不绑定直接 listen 本来也会得到随机端口，所以不增加风险。
func bindRules(from, to int) string {
	r := fmt.Sprintf("SocketBindDeny=1-%d\n", from-1)
	if to < 65535 {
		r += fmt.Sprintf("SocketBindDeny=%d-65535\n", to+1)
	}
	return r
}

func (h *Helper) applyLimits(u *User) error {
	if err := h.writeInfo(u); err != nil {
		return err
	}
	if err := h.writeDropin(u); err != nil {
		return err
	}
	if _, err := run("systemctl", "daemon-reload"); err != nil {
		return err
	}
	// 对正在运行的会话立即生效。
	quota := "CPUQuota="
	if u.Limits.CPUQuota > 0 {
		quota = fmt.Sprintf("CPUQuota=%d%%", u.Limits.CPUQuota)
	}
	args := append([]string{"set-property", "--runtime", sliceName(u),
		fmt.Sprintf("MemoryMax=%dM", u.Limits.MemMB), fmt.Sprintf("MemorySwapMax=%dM", h.userSwapMB()), fmt.Sprintf("TasksMax=%d", u.Limits.Tasks),
		fmt.Sprintf("CPUWeight=%d", u.Limits.CPUWeight), quota}, ioProps(u.Limits)...)
	if _, err := run("systemctl", args...); err != nil {
		return err
	}
	return h.applyFirewall()
}

// firewallRules 只匹配车友的 UID，不使用 conntrack，对其他服务的流量没有影响。
func (h *Helper) firewallRules() string {
	lo, hi := h.cfg.PortBase, h.cfg.PortBase+h.cfg.PortsPerUser*h.cfg.MaxUsers-1
	var b, chains, vmap strings.Builder
	for _, u := range h.sorted() {
		if u.Limits.UpMbit == 0 {
			continue
		}
		kb := u.Limits.UpMbit * 125
		fmt.Fprintf(&chains, " chain u%d {\n  limit rate over %d kbytes/second burst %d kbytes drop\n }\n", u.UID, kb, max(kb/4, 256))
		if vmap.Len() > 0 {
			vmap.WriteString(", ")
		}
		fmt.Fprintf(&vmap, "%d : jump u%d", u.UID, u.UID)
	}
	b.WriteString("table inet carpool\ndelete table inet carpool\ntable inet carpool {\n set ports {\n  type uid . inet_service\n  flags interval\n")
	for i, u := range h.sorted() {
		from, to := h.ports(u)
		b.WriteString([]string{"  elements = { ", ", "}[min(i, 1)])
		fmt.Fprintf(&b, "%d . %d-%d", u.UID, from, to)
	}
	if len(h.reg.Users) > 0 {
		b.WriteString(" }\n")
	}
	b.WriteString(" }\n")
	b.WriteString(chains.String())
	v6Chains, v6Jump := h.v6Rules()
	b.WriteString(v6Chains)
	// 本机回环：只允许 DNS 和车友端口段，挡住只监听 127.0.0.1 的管理接口。
	fmt.Fprintf(&b, ` chain loopback {
  tcp dport != { 53, %d-%d } tcp flags & (syn | ack) == syn reject with tcp reset
  udp sport != %d-%d udp dport != { 53, %d-%d } drop
  ip daddr 127.0.0.0/8 goto own
  ip6 daddr ::1 goto own
  accept
 }
 # 只听 127.0.0.1 的端口通常没有密码（例如 Xray 的 API），所以只能连自己的。
 # 新建 TCP 必须先拦，避免用自己的端口当源端口绕过。
 chain own {
  meta skuid . th dport @ports accept
  th dport 53 accept
  tcp flags & (syn | ack) == syn reject with tcp reset
  meta skuid . tcp sport @ports accept
  meta skuid . udp sport @ports udp dport 32768-60999 udp dport != %d-%d accept
  meta l4proto udp drop
  accept
 }
 chain users {
  oifname "lo" goto loopback
  tcp dport 25 reject with tcp reset
`, lo, hi, lo, hi, lo, hi, lo, hi)
	b.WriteString(v6Jump)
	if vmap.Len() > 0 {
		fmt.Fprintf(&b, "  meta skuid vmap { %s }\n", vmap.String())
	}
	fmt.Fprintf(&b, ` }
 chain output {
  type filter hook output priority 0; policy accept;
  meta skuid %d-%d jump users
 }
}
`, uidMin, uidMax)
	return b.String()
}

func (h *Helper) applyFirewall() error {
	_, err := runIn(h.firewallRules(), nil, "nft", "-f", "-")
	return err
}

func setDiskQuota(u *User) error {
	kb := strconv.Itoa(u.Limits.DiskMB * 1024)
	inodes := strconv.Itoa(max(10000, u.Limits.DiskMB*50))
	_, err := run("setquota", "-u", strconv.Itoa(u.UID), kb, kb, inodes, inodes, "/")
	return err
}

// ---------- 账号 ----------

func accountExists(u *User) bool {
	_, err := run("id", "-u", u.Name)
	return err == nil
}

func addAccount(u *User) error {
	id := strconv.Itoa(u.UID)
	if _, err := run("groupadd", "-g", id, u.Name); err != nil {
		return err
	}
	if _, err := run("useradd", "-m", "-u", id, "-g", id, "-s", "/bin/bash", "-c", "carpool", u.Name); err != nil {
		return err
	}
	if err := os.Chmod("/home/"+u.Name, 0700); err != nil {
		return err
	}
	// 不显示系统默认的登录声明，由 profile.sh 显示用量页。
	if _, err := runIn("", asUser(u), "touch", "/home/"+u.Name+"/.hushlogin"); err != nil {
		return err
	}
	// cron/at 的任务跑在 system.slice，会绕过限额，所以禁用。
	for _, f := range []string{"/etc/cron.deny", "/etc/at.deny"} {
		if err := editLine(f, u.Name, true); err != nil {
			return err
		}
	}
	return nil
}

func editLine(path, line string, add bool) error {
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var keep []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if l != line && l != "" {
			keep = append(keep, l)
		}
	}
	if add {
		keep = append(keep, line)
	}
	if len(keep) == 0 {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	if err := os.WriteFile(path, []byte(strings.Join(keep, "\n")+"\n"), 0644); err != nil {
		return err
	}
	return os.Chmod(path, 0644)
}

func setPassword(name, pw string) error {
	_, err := runIn(name+":"+pw+"\n", nil, "chpasswd")
	return err
}

func killAll(u *User) {
	run("systemctl", "stop", "carpool-auto-"+u.Name+".service")
	run("systemctl", "kill", "-s", "KILL", sliceName(u))
	run("systemctl", "stop", sliceName(u))
	run("pkill", "-KILL", "-U", strconv.Itoa(u.UID))
}

// lockAccount 同时让账号过期，这样 SSH 公钥登录也会被拒绝。
func lockAccount(u *User) error {
	if _, err := run("usermod", "-L", "-e", "1", u.Name); err != nil {
		return err
	}
	killAll(u)
	return nil
}

func unlockAccount(u *User) error {
	_, err := run("usermod", "-U", "-e", "", u.Name)
	return err
}

func removeAccount(u *User) error {
	if accountExists(u) {
		if err := lockAccount(u); err != nil {
			return err
		}
		if _, err := run("userdel", "-r", u.Name); err != nil && accountExists(u) {
			return err
		}
	}
	run("groupdel", u.Name) // userdel 通常已一并删除
	id := strconv.Itoa(u.UID)
	run("find", "/tmp", "/var/tmp", "/dev/shm", "-xdev", "-uid", id, "-delete")
	run("setquota", "-u", id, "0", "0", "0", "0", "/")
	for _, f := range []string{"/etc/cron.deny", "/etc/at.deny"} {
		if err := editLine(f, u.Name, false); err != nil {
			return err
		}
	}
	os.Remove(filepath.Join(infoDir, id))
	run("systemctl", "revert", sliceName(u))
	if err := os.RemoveAll(dropinDir(u)); err != nil {
		return err
	}
	_, err := run("systemctl", "daemon-reload")
	return err
}

// startAutostart 在用户自己的 slice 里运行 ~/autostart.sh，受同样的限额约束。
func startAutostart(u *User) {
	unit := "carpool-auto-" + u.Name
	run("systemctl", "reset-failed", unit+".service")
	if _, err := run("systemd-run", "--quiet", "--collect", "--no-block", "--unit="+unit, "--slice="+sliceName(u),
		"-p", "User="+u.Name, "-p", "WorkingDirectory=/home/"+u.Name,
		"-p", "Type=oneshot", "-p", "RemainAfterExit=yes", "-p", "NoNewPrivileges=yes",
		"/bin/sh", "-c", "[ ! -f autostart.sh ] || exec /bin/bash -l autostart.sh"); err != nil {
		log.Printf("自启动 %s: %v", u.Name, err)
	}
}

// 家目录由用户控制，因此以用户身份读写，避免 root 被符号链接骗去写别处。
func asUser(u *User) *syscall.Credential {
	return &syscall.Credential{Uid: uint32(u.UID), Gid: uint32(u.UID)}
}

func readKeys(u *User) (string, error) {
	return runIn("", asUser(u), "timeout", "5", "sh", "-c", `cd "$1" && [ -f .ssh/authorized_keys ] || exit 0; head -c 16000 .ssh/authorized_keys`, "sh", "/home/"+u.Name)
}

func writeKeys(u *User, keys string) error {
	_, err := runIn(keys, asUser(u), "timeout", "5", "sh", "-c",
		`set -e; umask 077; cd "$1"; mkdir -p .ssh; cat > .ssh/.carpool.tmp; mv -f .ssh/.carpool.tmp .ssh/authorized_keys`, "sh", "/home/"+u.Name)
	return err
}

// ---------- 用量 ----------

const infoDir = "/run/carpool/users"

// infoText 是登录欢迎页的数据来源，只含该用户自己的信息。
func (h *Helper) infoText(u *User) string {
	from, to := h.ports(u)
	event := ""
	if n := len(u.Events); n > 0 {
		e := u.Events[n-1]
		event = strings.Join(strings.Fields(e.Time+" "+e.Proc+" "+e.Reason), " ")
	}
	var end int64
	if d, err := time.ParseInLocation("2006-01-02", u.Expires, zone); err == nil {
		end = d.AddDate(0, 0, 1).Unix()
	}
	return fmt.Sprintf("name=%s\nexpires=%s\nexpires_at=%d\nhost=%s\ndisk_kb=%d\nport_from=%d\nport_to=%d\nmem_mb=%d\ndisk_mb=%d\ntasks=%d\ntraffic_gb=%d\ntraffic=%d\npanel=%s\nevent=%s\nipv6=%s\n",
		u.Name, u.Expires, end, h.cfg.SSHHost, h.usage[u.Name].DiskKB, from, to, u.Limits.MemMB, u.Limits.DiskMB, u.Limits.Tasks, u.Limits.TrafficGB, u.RxBytes+u.TxBytes, h.cfg.PanelURL, event, h.v6Text(u))
}

// writeInfo 写成仅 root 和该用户可读；先写临时文件再改名，登录时不会读到半份。
func (h *Helper) writeInfo(u *User) error {
	if err := errors.Join(os.MkdirAll(infoDir, 0755), os.Chmod(infoDir, 0755)); err != nil {
		return err
	}
	path := filepath.Join(infoDir, strconv.Itoa(u.UID))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(h.infoText(u)), 0600); err != nil {
		return err
	}
	return errors.Join(os.Chown(tmp, 0, u.UID), os.Chmod(tmp, 0640), os.Rename(tmp, path))
}

type stat struct{ mem, tasks, cpu, rx, tx, cache, swap uint64 }

func sliceStats(us []*User) map[int]stat {
	res := map[int]stat{}
	if len(us) == 0 {
		return res
	}
	args := []string{"show", "-p", "Id,MemoryCurrent,TasksCurrent,CPUUsageNSec,IPIngressBytes,IPEgressBytes"}
	for _, u := range us {
		args = append(args, sliceName(u))
	}
	out, err := run("systemctl", args...)
	if err != nil {
		log.Printf("读取用量: %v", err)
	}
	res = parseStats(out)
	for _, u := range us {
		s := res[u.UID]
		m, cache := cgroupMem(userCgroup(u))
		s.mem, s.swap, s.cache = m.used, m.swap, cache
		res[u.UID] = s
	}
	return res
}

// splitMemory 把内存拆成实际占用和可回收缓存。shmem（/tmp、/dev/shm 里的文件）
// 虽然记在 file 里，但没有 swap 时无法回收，算作实际占用。
func splitMemory(current uint64, memStat string) (used, cache uint64) {
	m := map[string]uint64{}
	for _, l := range strings.Split(memStat, "\n") {
		k, v, _ := strings.Cut(l, " ")
		m[k], _ = strconv.ParseUint(v, 10, 64)
	}
	if m["file"] > m["shmem"] {
		cache = min(m["file"]-m["shmem"], current)
	}
	return current - cache, cache
}

func parseStats(out string) map[int]stat {
	res := map[int]stat{}
	for _, block := range strings.Split(out, "\n\n") {
		var s stat
		uid := 0
		for _, l := range strings.Split(block, "\n") {
			k, v, _ := strings.Cut(l, "=")
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil || n == ^uint64(0) { // "[not set]" 或无数据
				n = 0
			}
			switch k {
			case "Id":
				uid, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(v, "user-"), ".slice"))
			case "MemoryCurrent":
				s.mem = n
			case "TasksCurrent":
				s.tasks = n
			case "CPUUsageNSec":
				s.cpu = n / 1000
			case "IPIngressBytes":
				s.rx = n
			case "IPEgressBytes":
				s.tx = n
			}
		}
		if uid != 0 {
			res[uid] = s
		}
	}
	return res
}

func diskUsage() map[int]uint64 {
	out, _ := run("repquota", "-un", "/")
	return parseRepquota(out)
}

func parseRepquota(out string) map[int]uint64 {
	res := map[int]uint64{}
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) < 3 || !strings.HasPrefix(f[0], "#") {
			continue
		}
		uid, err := strconv.Atoi(f[0][1:])
		if err != nil {
			continue
		}
		res[uid], _ = strconv.ParseUint(f[2], 10, 64)
	}
	return res
}

func hostInfo() Host {
	h := Host{CPUs: runtime.NumCPU()}
	b, _ := os.ReadFile("/proc/meminfo")
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		n, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "MemTotal:":
			h.MemTotalMB = n / 1024
		case "MemAvailable:":
			h.MemAvailMB = n / 1024
		case "SwapTotal:":
			h.SwapMB = n / 1024
		case "SwapFree:":
			h.SwapUsedMB = h.SwapMB - n/1024
		}
	}
	if real, _ := zramStats(); real > 0 {
		h.ZramRealMB = int(real >> 20)
	}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		h.Load = strings.Join(strings.Fields(string(b))[:3], " ")
	}
	var st syscall.Statfs_t
	if syscall.Statfs("/", &st) == nil {
		h.DiskMB = int(st.Blocks * uint64(st.Bsize) >> 20)
		h.DiskFreeMB = int(st.Bavail * uint64(st.Bsize) >> 20)
	}
	return h
}
