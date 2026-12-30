package main

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

func TestGrantRaw(t *testing.T) {
	if h := hex.EncodeToString(rawCap()); h != "0100000200200000000000000000000000000000" {
		t.Error(h)
	}
	p := filepath.Join(t.TempDir(), "x")
	if err := grantRaw(p); err != nil {
		t.Error("没装时应跳过", err)
	}
	os.WriteFile(p, nil, 0755)
	os.Chmod(p, 0777)
	if grantRaw(p) == nil {
		t.Error("给别人能改写的文件加了权限")
	}
	l := p + "l"
	os.Symlink(p, l)
	if grantRaw(l) == nil {
		t.Error("跟随了符号链接")
	}
}
