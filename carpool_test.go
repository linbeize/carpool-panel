package main

import (
	"strings"
	"testing"
	"time"
)

var okLimits = Limits{MemMB: 64, DiskMB: 512, Tasks: 64, CPUWeight: 100}

func TestValidation(t *testing.T) {
	h := &Helper{cfg: Config{PoolMB: 256}, reg: registry{Users: map[string]*User{}}}
	for _, n := range []string{"", "ab", "Root", "../etc", "a b c", "-rf", "abc\nroot", "abc;id"} {
		if _, err := h.handle(Request{Op: "create", Name: n, Limits: okLimits}); err == nil || !strings.Contains(err.Error(), "用户名") {
			t.Errorf("接受了用户名 %q: %v", n, err)
		}
	}
	// 未登记的系统用户不能被操作
	for _, op := range []string{"delete", "password", "suspend", "setkeys"} {
		if _, err := h.handle(Request{Op: op, Name: "root"}); err == nil || err.Error() != "用户不存在" {
			t.Errorf("%s root: %v", op, err)
		}
	}
	if passRE.MatchString("goodpassword\nroot:x") {
		t.Error("密码可注入换行")
	}
	for _, k := range []string{"command=\"id\" ssh-ed25519 AAAA", "ssh-ed25519", "hello"} {
		if _, err := cleanKeys(k); err == nil {
			t.Errorf("接受了公钥 %q", k)
		}
	}
	if k, err := cleanKeys("ssh-ed25519 AAAAC3Nz me@pc\r\n\r\n"); err != nil || k != "ssh-ed25519 AAAAC3Nz me@pc\n" {
		t.Error(k, err)
	}
}

func TestBlockReason(t *testing.T) {
	end := time.Date(2026, 12, 31, 23, 59, 59, 0, zone)
	u := User{Expires: "2026-12-31", Limits: Limits{TrafficGB: 1}}
	if r := u.blockReason(end); r != "" {
		t.Error("当天应可用:", r)
	}
	if r := u.blockReason(end.Add(time.Second)); r != "已到期" {
		t.Error(r)
	}
	u.RxBytes = 1 << 30
	if r := u.blockReason(end); r != "流量用尽" {
		t.Error(r)
	}
}

func TestParsers(t *testing.T) {
	s := parseStats("Id=user-20000.slice\nMemoryCurrent=1024\nTasksCurrent=3\nCPUUsageNSec=5000\nIPIngressBytes=7\nIPEgressBytes=[no data]\n\nId=user-20001.slice\nMemoryCurrent=[not set]\nIPIngressBytes=18446744073709551615\n")
	if s[20000] != (stat{mem: 1024, tasks: 3, cpu: 5, rx: 7}) || s[20001] != (stat{}) {
		t.Error(s)
	}
	if d := parseRepquota("User used\n#0 -- 100 0 0 5 0 0\n#20000 +- 2048 1 1 3 0 0\n"); d[20000] != 2048 {
		t.Error(d)
	}
	if delta(5, 10) != 5 || delta(10, 4) != 6 {
		t.Error("delta")
	}
}

func TestInfoText(t *testing.T) {
	h := &Helper{cfg: Config{PortBase: 10000, PortsPerUser: 20, PanelURL: "https://example.com"}}
	got := h.infoText(&User{Name: "alice", Slot: 1, Limits: okLimits, RxBytes: 2, TxBytes: 3})
	for _, w := range []string{"name=alice\n", "expires=\nexpires_at=0\n", "port_from=10020\nport_to=10039\n", "traffic=5\n", "panel=https://example.com\n"} {
		if !strings.Contains(got, w) {
			t.Errorf("缺少 %q: %s", w, got)
		}
	}
}

func TestBindRules(t *testing.T) {
	if r := bindRules(10020, 10039); r != "SocketBindDeny=1-10019\nSocketBindDeny=10040-65535\n" {
		t.Error(r)
	}
	if r := bindRules(65516, 65535); r != "SocketBindDeny=1-65515\n" {
		t.Error(r)
	}
}

func TestSplitMemory(t *testing.T) {
	if u, c := splitMemory(1000, "anon 500\nfile 400\nshmem 100\n"); u != 700 || c != 300 {
		t.Error(u, c)
	}
	if u, c := splitMemory(100, "file 400\nshmem 0\n"); u != 0 || c != 100 { // 两次读取之间有变化
		t.Error(u, c)
	}
}
