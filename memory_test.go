package main

import "testing"

func TestOver(t *testing.T) {
	const m = 1 << 20
	for _, c := range []struct {
		used, swap, free uint64
		want             bool
	}{
		{120 * m, 0, 200 * m, false}, // 还有 swap 可用
		{125 * m, 50 * m, 100 * m, true},
		{120 * m, 0, 0, true}, // zram 已满，额度只剩内存
		{38 * m, 0, 0, false},
	} {
		if got := over(memUse{c.used, c.swap}, 128*m, 64*m, c.free, 90); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestPickVictim(t *testing.T) {
	use := map[string]memUse{"a": {30, 0}, "b": {50, 30}, "c": {70, 0}}
	if v := pickVictim(use, 40); v != "b" {
		t.Error(v)
	}
	if v := pickVictim(use, 100); v != "" {
		t.Error("保底内的用户不应被选中:", v)
	}
}

func TestSafeProcName(t *testing.T) {
	if s := safeProcName("x\\n=\x1b[31m<b>-1"); s != "xn31mb-1" {
		t.Error(s)
	}
	if safeProcName("中文") != "unknown" {
		t.Error("空名")
	}
}

func TestStartID(t *testing.T) {
	s := "12 (a) b (c) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 777 20 21"
	if id := startID(12, s); id != "12-777" {
		t.Error(id)
	}
	if startID(1, "1 (x) S 1") != "" {
		t.Error("不完整的内容应返回空")
	}
}

func TestPoolTightAndZramStat(t *testing.T) {
	const m = 1 << 20
	// 2 位车友各 64M swap、内存池 256M、系统 zram 256M：
	// 池子用到 240M + 110M swap 时已超过 90% * (256+128)，应触发整机紧张。
	if !poolTight(memUse{240 * m, 110 * m}, 256, 256*m, 146*m, 100*m, 64*m, 2, 90) {
		t.Error("人少时内存池与车友 swap 已接近上限，应判为紧张")
	}
	if poolTight(memUse{100 * m, 20 * m}, 256, 256*m, 200*m, 100*m, 64*m, 2, 90) {
		t.Error("宽裕时不应判为紧张")
	}
	// zram 撞 mem_limit 后 swapFree 被置 0，可用内存不足应触发。
	if !poolTight(memUse{100 * m, 0}, 256, 256*m, 0, 20*m, 64*m, 2, 90) {
		t.Error("低可用内存且无剩余 swap 应判为紧张")
	}
	used, lim := parseZramStat("1000 500 120000000 134217728 120000000 0 0 0\n")
	if used != 120000000 || lim != 134217728 {
		t.Errorf("mm_stat 解析不对: %d %d", used, lim)
	}
}
