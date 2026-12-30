package main

import (
	"os"
	"strings"
	"testing"
)

func TestLogoSVG(t *testing.T) {
	b, err := os.ReadFile("deploy/logo.txt")
	if err != nil {
		t.Fatal(err)
	}
	if s := string(logoSVG(string(b))); !strings.Contains(s, `viewBox="0 0 400 120"`) {
		t.Fatalf("自带的字符画没有转成功: %.200s", s)
	}
	for _, bad := range []string{"", "\n \n", "HELLO", "██<script>", strings.Repeat("█", 121)} {
		if s := logoSVG(bad); s != "" {
			t.Errorf("%q 应按文字显示，得到 %s", bad, s)
		}
	}
}

func TestLoginPage(t *testing.T) {
	r := newRig(t)
	b := r.browser()
	code, body := b.do("/login", map[string][]string{"name": {`x"><b>`}, "password": {"wrong"}})
	if code != 401 || !strings.Contains(body, "用户名或密码不对") {
		t.Fatal(code, body)
	}
	if strings.Contains(body, `"><b>`) || !strings.Contains(body, `value="x&#34;&gt;&lt;b&gt;"`) {
		t.Fatal("输错后应保留用户名并转义", body)
	}
	if strings.Contains(body, "wrong") {
		t.Fatal("页面里不能带回密码")
	}
	if strings.Count(body, "autofocus") != 1 {
		t.Fatal("只应有一个自动聚焦")
	}
}
