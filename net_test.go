package main

import (
	"net/netip"
	"strings"
	"testing"
)

func TestV6Address(t *testing.T) {
	for pre, want := range map[string]string{
		"2001:db8:1:2::/64": "2001:db8:1:2:ca::3",
		"2001:db8:1::/48":   "2001:db8:1:0:ca::3",
		"2001:db8::5:0/112": "2001:db8::5:ca03",
	} {
		p, err := parsePrefix(pre)
		if err != nil {
			t.Fatal(err)
		}
		a := userV6(p, 20002)
		if a.String() != want || !isPanelV6(p, a) {
			t.Error(pre, a)
		}
		if isPanelV6(p, p.Addr().Next().Next()) {
			t.Error("误认系统地址", pre)
		}
		if b := userV6(p, uidMax); !p.Contains(b) || !isPanelV6(p, b) {
			t.Error("最后一个地址越界", b)
		}
	}
	for _, bad := range []string{"", "1.2.3.0/24", "2001:db8::/120", "2001:db8::1/128"} {
		if _, err := parsePrefix(bad); err == nil {
			t.Error("接受了", bad)
		}
	}
}

func TestPlanNet(t *testing.T) {
	p, _ := parsePrefix("2001:db8:1:2::/64")
	cfg := Config{IPv6Iface: "eth0"}
	sys := "    inet6 2001:db8:1:2::2/64 scope global \n    inet6 fe80::1/64 scope link \n"
	join := func(c [][]string) string {
		var l []string
		for _, x := range c {
			l = append(l, strings.Join(x, " "))
		}
		return strings.Join(l, "\n")
	}
	got := join(planNet(cfg, p, "fe80::9", []int{20002}, netView{addrs: sys, rules: "0:\tfrom all lookup local\n"}))
	want := `-6 addr add 2001:db8:1:2:ca::3/128 dev eth0 nodad preferred_lft 0
-6 route replace default via fe80::9 dev eth0 onlink src 2001:db8:1:2:ca::3 table 20002
-6 rule add pref 9000 uidrange 20002-20002 lookup 20002`
	if got != want {
		t.Error(got)
	}
	cur := netView{
		addrs:  sys + "    inet6 2001:db8:1:2:ca::3/128 scope global deprecated \n",
		rules:  "9000:\tfrom all uidrange 20002-20002 lookup 20002\n",
		routes: "default via fe80::9 dev eth0 table 20002 src 2001:db8:1:2:ca::3 metric 1024 onlink pref medium\ndefault via fe80::9 dev eth0 metric 1024\n",
	}
	if c := planNet(cfg, p, "fe80::9", []int{20002}, cur); len(c) != 0 {
		t.Error("已一致仍要修改:", join(c))
	}
	got = join(planNet(cfg, p, "", nil, cur)) // 切回共享
	if strings.Contains(got, "::2/64") || !strings.Contains(got, "addr del 2001:db8:1:2:ca::3/128") || !strings.Contains(got, "rule del pref 9000 uidrange 20002-20002") {
		t.Error(got)
	}
}

func TestV6Rules(t *testing.T) {
	h := &Helper{cfg: Config{PortBase: 10000, PortsPerUser: 20, MaxUsers: 10}, reg: registry{Users: map[string]*User{
		"a": {Name: "a", UID: 20000}, "b": {Name: "b", UID: 20001, Slot: 1}}}}
	if strings.Contains(h.firewallRules(), "panel6") {
		t.Error("共享模式不应有源地址规则")
	}
	if !strings.Contains(h.firewallRules(), "elements = { 20000 . 10000-10019, 20001 . 10020-10039 }") {
		t.Error("缺少每人的回环端口:", h.firewallRules())
	}
	if e := (&Helper{cfg: h.cfg}); strings.Contains(e.firewallRules(), "elements") {
		t.Error("没有用户时不应有空集合")
	}
	h.v6 = map[int]netip.Addr{20000: netip.MustParseAddr("2001:db8::a")}
	r := h.firewallRules()
	if !strings.Contains(r, "chain v20000") || strings.Contains(r, "v20001") {
		t.Error("未生效的用户不应被限制:", r)
	}
	if !strings.Contains(r, "udp sport != 10000-10019 drop") {
		t.Error("独享 IPv6 UDP 应只放行自己的端口段:", r)
	}
	// own 链必须先拦新建 TCP 连接，再按源端口放行回包，防止指定自己端口连别人。
	own := r[strings.Index(r, "chain own {"):]
	synIdx := strings.Index(own, "tcp flags & (syn | ack) == syn reject")
	sportIdx := strings.Index(own, "meta skuid . tcp sport @ports accept")
	if synIdx < 0 || sportIdx < 0 || synIdx > sportIdx {
		t.Error("own 链规则顺序可被源端口绕过:", own)
	}
}
