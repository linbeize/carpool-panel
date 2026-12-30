package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strings"
	"time"
)

// 独享 IPv6：把每个车友自己的地址加到网卡上，再按 UID 选路，让他的出站流量默认用这个地址。
// 不用 NAT、网桥和 conntrack。IPv4 不受影响。

const (
	rulePref  = 9000
	v6Marker  = 0xca // 面板分配的地址都带这个标记，清理时只动带标记的
	maxUserID = uidMax - uidMin + 1
)

func (c Config) dedicated() bool { return c.IPv6Mode == "dedicated" }

func parsePrefix(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is6() || p.Addr().Is4In6() || p.Bits() < 32 || p.Bits() > 112 {
		return p, errors.New("IPv6 前缀须为 /32 到 /112，例如 2001:db8:1:2::/64")
	}
	return p.Masked(), nil
}

// v6For 由前缀和编号算出地址。/64 及更大：前缀:ca::编号；更小的前缀用最后 16 位。
func v6For(p netip.Prefix, id int) netip.Addr {
	b := p.Addr().As16()
	if p.Bits() <= 64 {
		b[9] = v6Marker
	} else {
		id += v6Marker << 8
	}
	b[14], b[15] = byte(id>>8), byte(id)
	return netip.AddrFrom16(b)
}

// UID 从不重复使用，所以地址也不会分给第二个人。
func userV6(p netip.Prefix, uid int) netip.Addr { return v6For(p, uid-uidMin+1) }

// isPanelV6 判断地址是否由面板分配。
func isPanelV6(p netip.Prefix, a netip.Addr) bool {
	if !p.Contains(a) {
		return false
	}
	b := a.As16()
	id := int(b[14])<<8 | int(b[15])
	if p.Bits() > 64 {
		id -= v6Marker << 8
	}
	return id >= 1 && id <= maxUserID && v6For(p, id) == a
}

// fieldAfter 返回 key 后面的那个词，例如 "via"。
func fieldAfter(f []string, key string) string {
	for i := 0; i+1 < len(f); i++ {
		if f[i] == key {
			return f[i+1]
		}
	}
	return ""
}

type netView struct{ addrs, rules, routes string } // ip 命令的输出

// planNet 比较现状和目标，返回要执行的 ip 命令；已经一致时返回空。
func planNet(cfg Config, p netip.Prefix, gw string, uids []int, v netView) [][]string {
	var cmds [][]string
	add := func(a ...string) { cmds = append(cmds, append([]string{"-6"}, a...)) }
	want := map[netip.Addr]bool{}
	tables := map[string]bool{}
	for _, uid := range uids {
		want[userV6(p, uid)] = true
		tables[fmt.Sprint(uid)] = true
	}
	have := map[netip.Addr]bool{}
	for _, l := range strings.Split(v.addrs, "\n") {
		x, err := netip.ParsePrefix(fieldAfter(strings.Fields(l), "inet6"))
		if err != nil {
			continue
		}
		have[x.Addr()] = true
		if isPanelV6(p, x.Addr()) && !want[x.Addr()] {
			add("addr", "del", x.String(), "dev", cfg.IPv6Iface)
		}
	}
	rules := map[string]bool{}
	for _, l := range strings.Split(v.rules, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || f[0] != fmt.Sprintf("%d:", rulePref) {
			continue
		}
		t := fieldAfter(f, "lookup")
		if r := fieldAfter(f, "uidrange"); tables[t] && r == t+"-"+t && !rules[t] {
			rules[t] = true
		} else if r != "" {
			add("rule", "del", "pref", fmt.Sprint(rulePref), "uidrange", r, "lookup", t)
			add("route", "flush", "table", t)
		}
	}
	routes := map[string]string{}
	for _, l := range strings.Split(v.routes, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == "default" {
			routes[fieldAfter(f, "table")] = strings.Join([]string{fieldAfter(f, "via"), fieldAfter(f, "dev"), fieldAfter(f, "src")}, " ")
		}
	}
	for _, uid := range uids {
		a, t := userV6(p, uid).String(), fmt.Sprint(uid)
		if !have[userV6(p, uid)] {
			// preferred_lft 0：系统其他服务不会拿它当出口地址。
			add("addr", "add", a+"/128", "dev", cfg.IPv6Iface, "nodad", "preferred_lft", "0")
		}
		if routes[t] != strings.Join([]string{gw, cfg.IPv6Iface, a}, " ") {
			r := []string{"route", "replace", "default"}
			if gw != "" {
				r = append(r, "via", gw)
			}
			r = append(r, "dev", cfg.IPv6Iface)
			if gw != "" {
				r = append(r, "onlink")
			}
			add(append(r, "src", a, "table", t)...)
		}
		if !rules[t] {
			add("rule", "add", "pref", fmt.Sprint(rulePref), "uidrange", t+"-"+t, "lookup", t)
		}
	}
	return cmds
}

// defaultRoute 返回系统默认 IPv6 出口的网关和网卡。
func defaultRoute(iface string) (gw, dev string, err error) {
	args := []string{"-6", "route", "show", "default"}
	if iface != "" {
		args = append(args, "dev", iface)
	}
	out, err := run("ip", args...)
	if err != nil {
		return "", "", err
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	f := strings.Fields(line)
	if len(f) == 0 || f[0] != "default" {
		return "", "", errors.New("没有 IPv6 默认路由")
	}
	if dev = fieldAfter(f, "dev"); dev == "" { // 指定 dev 查询时输出里会省略它
		dev = iface
	}
	return fieldAfter(f, "via"), dev, nil
}

// syncNet 让系统状态与目标一致。每轮采样都会调用，网络服务重启清掉设置后能自动补回。
func (h *Helper) syncNet() error {
	if h.cfg.IPv6Prefix == "" || h.cfg.IPv6Iface == "" {
		return nil
	}
	p, err := parsePrefix(h.cfg.IPv6Prefix)
	if err != nil {
		return err
	}
	var uids []int
	gw := ""
	if h.cfg.dedicated() {
		if gw, _, err = defaultRoute(h.cfg.IPv6Iface); err != nil {
			return h.setV6(nil, err)
		}
		for _, u := range h.sorted() {
			uids = append(uids, u.UID)
		}
	}
	var v netView
	var e1, e2 error
	v.addrs, e1 = run("ip", "-6", "addr", "show", "dev", h.cfg.IPv6Iface)
	v.rules, e2 = run("ip", "-6", "rule", "show")
	if err := errors.Join(e1, e2); err != nil {
		return h.setV6(nil, err)
	}
	v.routes, _ = run("ip", "-6", "route", "show", "table", "all")
	for _, c := range planNet(h.cfg, p, gw, uids, v) {
		if _, err := run("ip", c...); err != nil && c[2] != "flush" {
			return h.setV6(nil, fmt.Errorf("ip %s: %w", strings.Join(c, " "), err))
		}
	}
	ok := map[int]netip.Addr{}
	for _, uid := range uids {
		ok[uid] = userV6(p, uid)
	}
	return h.setV6(ok, nil)
}

// setV6 记录实际生效的地址，有变化时更新防火墙。没生效的用户继续共享，不会断网。
func (h *Helper) setV6(m map[int]netip.Addr, err error) error {
	same := len(m) == len(h.v6)
	for k, a := range m {
		same = same && h.v6[k] == a
	}
	h.v6 = m
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg != h.v6Err {
		h.v6Err = msg
		if msg != "" {
			log.Printf("独享 IPv6 未生效: %s", msg)
		}
	}
	if !same {
		return errors.Join(err, h.applyFirewall())
	}
	return err
}

// v6Rules 生成源地址检查：车友不能冒用别人的地址，也不能绕过自己的地址往外连。
func (h *Helper) v6Rules() (chains, vmap string) {
	if len(h.v6) == 0 {
		return "", ""
	}
	var all, jumps []string
	var b strings.Builder
	for _, u := range h.sorted() {
		a, ok := h.v6[u.UID]
		if !ok {
			continue
		}
		from, to := h.ports(u)
		all = append(all, a.String())
		jumps = append(jumps, fmt.Sprintf("%d : jump v%d", u.UID, u.UID))
		// 从共享地址进来的连接仍可正常回包，所以只拦新建连接。
		fmt.Fprintf(&b, ` chain v%d {
  ip6 saddr { %s, fe80::/10 } return
  ip6 saddr @panel6 drop
  tcp flags & (syn | ack) == syn reject with tcp reset
  udp sport != %d-%d drop
 }
`, u.UID, a, from, to)
	}
	set := fmt.Sprintf(" set panel6 {\n  type ipv6_addr\n  elements = { %s }\n }\n", strings.Join(all, ", "))
	return set + b.String(), "  meta nfproto ipv6 meta skuid vmap { " + strings.Join(jumps, ", ") + " }\n"
}

// checkIPv6 供安装脚本使用：找出网卡和前缀，并实测额外地址能否上网。成功时输出 "网卡 前缀"。
func checkIPv6(want string) error {
	_, dev, err := defaultRoute("")
	if err != nil {
		return err
	}
	out, err := run("ip", "-6", "addr", "show", "dev", dev, "scope", "global")
	if err != nil {
		return err
	}
	var p netip.Prefix
	if want != "" {
		if p, err = parsePrefix(want); err != nil {
			return err
		}
	} else {
		for _, l := range strings.Split(out, "\n") {
			if x, err := parsePrefix(fieldAfter(strings.Fields(l), "inet6")); err == nil && !x.Addr().IsPrivate() {
				p = x
				break
			}
		}
		if !p.IsValid() {
			return errors.New("网卡上只有单个 IPv6 地址，找不到可分配的网段（商家给了网段的话，用 --ipv6-prefix 指定）")
		}
	}
	a := v6For(p, maxUserID+1)
	if strings.Contains(out, a.String()+"/") {
		return fmt.Errorf("测试地址 %s 已被占用", a)
	}
	if _, err := run("ip", "-6", "addr", "add", a.String()+"/128", "dev", dev, "nodad", "preferred_lft", "0"); err != nil {
		return err
	}
	defer run("ip", "-6", "addr", "del", a.String()+"/128", "dev", dev)
	for i := 0; i < 3; i++ {
		for _, t := range []string{"[2606:4700:4700::1111]:443", "[2001:4860:4860::8888]:443"} {
			d := net.Dialer{Timeout: 3 * time.Second, LocalAddr: &net.TCPAddr{IP: a.AsSlice()}}
			if c, err := d.Dial("tcp", t); err == nil {
				c.Close()
				fmt.Println(dev, p)
				return nil
			}
		}
	}
	return errors.New("额外的 IPv6 地址无法上网，商家可能只放行了主地址")
}
