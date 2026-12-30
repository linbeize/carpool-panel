package main

import (
	"strings"
	"testing"
	"time"
)

func TestMeter(t *testing.T) {
	for _, c := range []struct {
		u, l  uint64
		w, lv string
	}{{0, 100, "0.0%", ""}, {1, 1000, "1.0%", ""}, {70, 100, "70.0%", "warn"}, {150, 100, "100.0%", "bad"}, {5, 0, "0%", ""}} {
		if m := newMeter(c.u, c.l); m.Width != c.w || m.Level != c.lv {
			t.Errorf("%+v: %+v", c, m)
		}
	}
}

func TestPoolSegments(t *testing.T) {
	us := []UserView{{User: User{Name: "a"}, Usage: Usage{MemBytes: 50 << 20}}, {User: User{Name: "b"}}, {User: User{Name: "c"}, Usage: Usage{MemBytes: 80 << 20}}}
	s, used := poolSegments(us, 100)
	if len(s) != 2 || used != 130<<20 || s[1].X != "50.00%" || s[1].Color != "c3" || s[1].Width != "50.00%" {
		t.Error(s, used)
	}
}

func TestDaysLeft(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, zone)
	if daysLeft("2026-12-29", now) != 0 || daysLeft("2026-12-31", now) != 2 || daysLeft("", now) != -1 || daysLeft("2026-01-01", now) != 0 {
		t.Error("天数不对")
	}
}

func TestIOPropsAndMigrate(t *testing.T) {
	if s := strings.Join(ioProps(Limits{IOMB: 20}), ";"); s != "IOReadBandwidthMax=/ 20M;IOWriteBandwidthMax=/ 20M;IOReadIOPSMax=/ 1000;IOWriteIOPSMax=/ 1000" {
		t.Error(s)
	}
	if !strings.Contains(ioProps(Limits{})[0], "infinity") {
		t.Error("0 应为不限")
	}
	h := &Helper{reg: registry{Users: map[string]*User{"a": {}}}}
	h.migrate()
	if h.reg.Users["a"].Limits.IOMB != defaultIOMB {
		t.Error("旧用户没有补上限速")
	}
	h.reg.Users["a"].Limits.IOMB = 0
	h.migrate()
	if h.reg.Users["a"].Limits.IOMB != 0 {
		t.Error("手动设为不限后不应被改回")
	}
}
