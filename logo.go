package main

import (
	"fmt"
	"html/template"
	"strings"
)

// logoSVG 把方块字符画转成矢量图。直接显示文字的话，不同系统的等宽字体会让行间出现缝隙或错位。
// 含有不认识的字符时返回空，由页面按文字显示。
func logoSVG(text string) template.HTML {
	const cw, ch, maxW, maxH = 10, 20, 120, 24
	// 双线框字符画成一条细线，四个方向依次为上、右、下、左
	arms := map[rune]string{'═': "rl", '║': "ud", '╔': "rd", '╗': "ld", '╚': "ur", '╝': "ul"}
	lines := strings.Split(strings.Trim(strings.ReplaceAll(text, "\r", ""), "\n"), "\n")
	var solid, thin strings.Builder
	w := 0
	for y, line := range lines {
		row := []rune(strings.TrimRight(line, " "))
		w = max(w, len(row))
		for x := 0; x < len(row); x++ {
			px, py := x*cw, y*ch
			if row[x] == ' ' {
				continue
			}
			if row[x] == '█' { // 相邻方块并成一条，避免拼缝
				n := x
				for n < len(row) && row[n] == '█' {
					n++
				}
				fmt.Fprintf(&solid, "M%d %dh%dv%dh-%dz", px, py, (n-x)*cw, ch, (n-x)*cw)
				x = n - 1
				continue
			}
			a := arms[row[x]]
			if a == "" {
				return ""
			}
			for _, d := range a {
				fmt.Fprintf(&thin, "M%d %d", px+cw/2, py+ch/2)
				switch d {
				case 'u':
					fmt.Fprintf(&thin, "v-%d", ch/2)
				case 'd':
					fmt.Fprintf(&thin, "v%d", ch/2)
				case 'l':
					fmt.Fprintf(&thin, "h-%d", cw/2)
				case 'r':
					fmt.Fprintf(&thin, "h%d", cw/2)
				}
			}
		}
	}
	if w == 0 || w > maxW || len(lines) > maxH {
		return ""
	}
	return template.HTML(fmt.Sprintf(`<svg class="logo" viewBox="0 0 %d %d" aria-hidden="true"><defs><linearGradient id="lg" gradientUnits="userSpaceOnUse" x1="0" y1="0" x2="%d" y2="0"><stop offset="0" stop-color="#0284c7"/><stop offset=".55" stop-color="#0ea5e9"/><stop offset="1" stop-color="#10b981"/></linearGradient></defs><path fill="url(#lg)" shape-rendering="crispEdges" d="%s"/><path fill="none" stroke="url(#lg)" stroke-width="2" stroke-linecap="square" opacity=".55" d="%s"/></svg>`,
		w*cw, len(lines)*ch, w*cw, solid.String(), thin.String()))
}
