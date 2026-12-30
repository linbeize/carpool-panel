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
