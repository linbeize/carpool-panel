package main

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

type Limits struct {
	MemMB     int `json:"mem_mb"`
	DiskMB    int `json:"disk_mb"`
	Tasks     int `json:"tasks"`
	CPUWeight int `json:"cpu_weight"`
	CPUQuota  int `json:"cpu_quota"`  // 百分比，0 = 不设硬上限
	UpMbit    int `json:"up_mbit"`    // 出站限速，0 = 不限
	TrafficGB int `json:"traffic_gb"` // 每月双向流量，0 = 不限
	IOMB      int `json:"io_mb"`      // 磁盘读、写各自的上限 MB/s，0 = 不限
}

type User struct {
	Name      string  `json:"name"`
	UID       int     `json:"uid"`
	Slot      int     `json:"slot"`
	Limits    Limits  `json:"limits"`
	Expires   string  `json:"expires"` // YYYY-MM-DD，空 = 不过期
	Suspended bool    `json:"suspended"`
	Locked    bool    `json:"locked"` // 系统账号实际是否已锁定
	Month     string  `json:"month"`
	RxBytes   uint64  `json:"rx_bytes"`
	TxBytes   uint64  `json:"tx_bytes"`
	Events    []Event `json:"events,omitempty"`
}

type Usage struct {
	MemBytes uint64  `json:"mem_bytes"` // 不含可回收的文件缓存
	MemCache uint64  `json:"mem_cache"`
	MemSwap  uint64  `json:"mem_swap"`
	Tasks    uint64  `json:"tasks"`
	CPUPct   float64 `json:"cpu_pct"`
	DiskKB   uint64  `json:"disk_kb"`
}

type UserView struct {
	User
	Usage    Usage  `json:"usage"`
	PortFrom int    `json:"port_from"`
	PortTo   int    `json:"port_to"`
	IPv6     string `json:"ipv6"`   // 独享地址，空 = 共享
	Reason   string `json:"reason"` // 停用原因，空 = 正常
}

type Host struct {
	MemTotalMB int      `json:"mem_total_mb"`
	MemAvailMB int      `json:"mem_avail_mb"`
	SwapMB     int      `json:"swap_mb"`
	SwapUsedMB int      `json:"swap_used_mb"`
	ZramRealMB int      `json:"zram_real_mb"` // zram 压缩后实际占用
	DiskMB     int      `json:"disk_mb"`
	DiskFreeMB int      `json:"disk_free_mb"`
	Load       string   `json:"load"`
	CPUs       int      `json:"cpus"`
	Warnings   []string `json:"warnings"`

	// 车辆自身的设置，供主控展示
	SSHHost     string `json:"ssh_host"`
	SSHPort     int    `json:"ssh_port"`
	PoolMB      int    `json:"pool_mb"`
	GuaranteeMB int    `json:"guarantee_mb"`
	IPv6Mode    string `json:"ipv6_mode"`
	AgentVer    string `json:"agent_ver"`
}

type Request struct {
	Op       string `json:"op"`
	Name     string `json:"name"`
	Password string `json:"password,omitempty"`
	Limits   Limits `json:"limits"`
	Expires  string `json:"expires,omitempty"`
	Keys     string `json:"keys,omitempty"`
	TTY      string `json:"tty,omitempty"` // 终端编号
	Cols     int    `json:"cols,omitempty"`
	Rows     int    `json:"rows,omitempty"`
	Run      string `json:"run,omitempty"` // 终端打开后先运行的程序，只能是 ttyApps 里的
}

type Response struct {
	Error string     `json:"error,omitempty"`
	Users []UserView `json:"users,omitempty"`
	Host  Host       `json:"host"`
	Keys  string     `json:"keys,omitempty"`
}

var (
	nameRE = regexp.MustCompile(`^[a-z][a-z0-9]{2,15}$`)
	passRE = regexp.MustCompile(`^[\x21-\x7e]{10,72}$`)
	keyRE  = regexp.MustCompile(`^(ssh-ed25519|ssh-rsa|ecdsa-sha2-nistp(256|384|521)|sk-ssh-ed25519@openssh\.com|sk-ecdsa-sha2-nistp256@openssh\.com) [A-Za-z0-9+/]+={0,3}( [^\x00-\x1f\x7f]*)?$`)
)

func (l Limits) validate(poolMB int) error {
	in := func(v, lo, hi int) bool { return v >= lo && v <= hi }
	switch {
	case !in(l.MemMB, 32, poolMB):
		return errors.New("内存须在 32MB 到内存池大小之间")
	case !in(l.DiskMB, 50, 10_000_000):
		return errors.New("磁盘至少 50MB")
	case !in(l.Tasks, 16, 10000):
		return errors.New("进程数须在 16–10000 之间")
	case !in(l.CPUWeight, 1, 10000):
		return errors.New("CPU 权重须在 1–10000 之间")
	case l.CPUQuota != 0 && !in(l.CPUQuota, 5, 10000):
		return errors.New("CPU 上限须为 0，或至少 5%")
	case !in(l.UpMbit, 0, 100000):
		return errors.New("限速数值不合法")
	case l.IOMB != 0 && !in(l.IOMB, 1, 10000):
		return errors.New("磁盘限速须为 0，或 1–10000 MB/s")
	case !in(l.TrafficGB, 0, 1000000):
		return errors.New("流量数值不合法")
	}
	return nil
}

func validDate(s string) error {
	if s == "" {
		return nil
	}
	if _, err := time.Parse("2006-01-02", s); err != nil {
		return errors.New("到期日格式应为 YYYY-MM-DD")
	}
	return nil
}

func cleanKeys(s string) (string, error) {
	if len(s) > 16000 {
		return "", errors.New("公钥内容太长")
	}
	var out strings.Builder
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r", ""), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if !keyRE.MatchString(l) {
			return "", errors.New("有一行不是合法的 SSH 公钥")
		}
		out.WriteString(l + "\n")
	}
	return out.String(), nil
}

// blockReason 返回账号此刻应当停用的原因。
func (u User) blockReason(now time.Time) string {
	if u.Suspended {
		return "已停用"
	}
	if u.Expires != "" {
		d, err := time.ParseInLocation("2006-01-02", u.Expires, zone)
		if err != nil || !now.Before(d.AddDate(0, 0, 1)) {
			return "已到期"
		}
	}
	if u.Limits.TrafficGB > 0 && u.RxBytes+u.TxBytes >= uint64(u.Limits.TrafficGB)<<30 {
		return "流量用尽"
	}
	return ""
}
