package main

import (
	"strings"
	"testing"
)

func TestMergeConfig(t *testing.T) {
	out, err := mergeConfig([]byte(`{"listen":":443","pool_mb":255}`), []string{"ipv6_mode=dedicated", "ipv6_prefix=2001:db8::/64", "ipv6_iface=eth0", "ssh_port=2222"})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{`":443"`, `"pool_mb": 255`, `"ssh_port": 2222`, `"dedicated"`} {
		if !strings.Contains(string(out), w) {
			t.Errorf("缺少 %s: %s", w, out)
		}
	}
	for _, bad := range []string{"nope=1", "ssh_port=abc", "ipv6_mode=dedicated", "ipv6_mode=x", "pool_mb=1"} {
		if _, err := mergeConfig(nil, []string{bad}); err == nil {
			t.Error("接受了", bad)
		}
	}
}
