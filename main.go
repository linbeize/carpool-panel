// carpool: 小内存 VPS 拼车面板。
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"
)

const (
	uidMin = 20000
	uidMax = 29999
)

// 到期日按北京时间当天结束计算。
var zone = time.FixedZone("CST", 8*3600)

// writeJSON 先写临时文件再改名，断电也不会留下半个文件。
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// version 由 build.sh 写入。
var version = "dev"

const usageText = `用法:
  carpool master                        主控网页，以普通用户运行
  carpool passwd                        从标准输入设置主控管理员密码，并关闭其两步验证（先停主控）
  carpool helper                        车辆上的 root 后台，只接受固定操作
  carpool join <面板网址> <接入码>      把这台车接入主控
  carpool set 键=值 ...                 修改 /etc/carpool/config.json
  carpool check-ipv6 [前缀]             实测能否给每人分配独立 IPv6`

func main() {
	log.SetFlags(0)
	cmd, args := "", []string{}
	if len(os.Args) > 1 {
		cmd, args = os.Args[1], os.Args[2:]
	}
	var err error
	switch {
	case cmd == "helper" && len(args) == 0:
		runHelper(loadConfig())
	case cmd == "master" && len(args) == 0:
		runMaster(loadConfig())
	case cmd == "passwd" && len(args) == 0:
		err = setAdminPassword(loadConfig())
	case cmd == "join" && len(args) == 2:
		err = join(args[0], args[1])
	case cmd == "set" && len(args) > 0:
		err = setConfig(args)
	case cmd == "check-ipv6" && len(args) <= 1:
		err = checkIPv6(append(args, "")[0])
	default:
		fmt.Fprintln(os.Stderr, usageText)
		os.Exit(2)
	}
	if err != nil {
		log.Fatal(err)
	}
}
