package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"log"
	"os"
	"syscall"
)

// 路由跟踪要发原始包。权限只给程序文件，不给车友账号，他们不能用它抓别人的包。
const nexttrace = "/usr/local/bin/nexttrace"

// rawCap 是 cap_net_raw+ep 的文件属性格式（VFS_CAP_REVISION_2，带生效位）。
func rawCap() []byte {
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, [5]uint32{0x02000001, 1 << 13})
	return b.Bytes()
}

// grantRaw 给程序加上 cap_net_raw；没装就跳过，已有则不动。程序升级后属性会丢，所以定期检查。
func grantRaw(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	// 别人能改写的文件绝不能加权限
	if st := fi.Sys().(*syscall.Stat_t); !fi.Mode().IsRegular() || st.Uid != 0 || fi.Mode().Perm()&0022 != 0 && (st.Gid != 0 || fi.Mode().Perm()&0002 != 0) {
		return errors.New(path + " 不是只有 root 能修改的文件，没有加权限")
	}
	buf := make([]byte, 64)
	if n, err := syscall.Getxattr(path, "security.capability", buf); err == nil && bytes.Equal(buf[:n], rawCap()) {
		return nil
	}
	if err := syscall.Setxattr(path, "security.capability", rawCap(), 0); err != nil {
		return err
	}
	log.Printf("已给 %s 路由跟踪权限", path)
	return nil
}
