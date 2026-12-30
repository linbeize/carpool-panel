package main

import (
	"fmt"
	"time"
)

// 页面用到的小型数据结构。图形用 SVG 属性画，不需要放开内联样式。

type meter struct {
	Pct   int
	Width string // SVG 宽度
	Level string // ""、warn、bad
	Note  string // 配合颜色的文字，不只靠颜色区分
}

func newMeter(used, limit uint64) meter {
	if limit == 0 {
		return meter{Width: "0%"}
	}
	p := float64(used) / float64(limit) * 100
	m := meter{Pct: int(p)}
	w := min(p, 100)
	if used > 0 {
		w = max(w, 1)
	}
	m.Width = fmt.Sprintf("%.1f%%", w)
	switch {
	case p >= 85:
		m.Level, m.Note = "bad", "快满了"
	case p >= 60:
		m.Level, m.Note = "warn", "偏高"
	}
	return m
}

type segment struct {
	Name, X, Width string
	Color          string // 图例和色块共用的类名，跟着人走，别人用量变化时不换色
	Bytes          uint64
}

// poolSegments 把每个人的实际占用依次排进内存池。
func poolSegments(us []UserView, poolMB int) (segs []segment, used uint64) {
	total := float64(uint64(poolMB) << 20)
	for i, u := range us {
		if u.Usage.MemBytes == 0 {
			continue
		}
		x := min(float64(used)/total*100, 100)
		used += u.Usage.MemBytes
		color := "c0" // 可区分的颜色只有 8 种，之后的都用灰色，靠图例和悬停看名字
		if i < 8 {
			color = fmt.Sprintf("c%d", i+1)
		}
		segs = append(segs, segment{u.Name, fmt.Sprintf("%.2f%%", x), fmt.Sprintf("%.2f%%", min(float64(u.Usage.MemBytes)/total*100, 100-x)), color, u.Usage.MemBytes})
	}
	return segs, used
}

// daysLeft 是到期日结束前剩余的整天数；没有到期日返回 -1，已过期返回 0。
func daysLeft(d string, now time.Time) int {
	t, err := time.ParseInLocation("2006-01-02", d, zone)
	if err != nil {
		return -1
	}
	return max(0, int(t.AddDate(0, 0, 1).Sub(now).Hours()/24))
}
