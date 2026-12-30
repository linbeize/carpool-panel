package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/coder/websocket"
)

// 网页终端：以车友自己的账号、在他自己的 slice 里开一个登录 shell。

const (
	ttyPerUser = 4
	ttyPerCar  = 12
	ttyIdle    = 30 * time.Minute
	ttyRate    = 1 << 20 // 输出上限，字节/秒；避免刷屏占满带宽和浏览器
)

const tiocsptlck = 0x40045431 // syscall 包里没有；amd64 和 arm64 相同

var ttyIDRE = regexp.MustCompile(`^[0-9a-f]{32}$`)

type winsize struct{ Row, Col, X, Y uint16 }

func ioctl(fd uintptr, req uintptr, p unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(p)); e != 0 {
		return e
	}
	return nil
}

// openPTY 返回主端和从端路径。从端先由调用方打开，否则服务启动前主端会读到 EIO。
func openPTY() (*os.File, string, error) {
	fd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, "", err
	}
	var unlock int32
	var n uint32
	if err := errors.Join(ioctl(uintptr(fd), tiocsptlck, unsafe.Pointer(&unlock)), ioctl(uintptr(fd), syscall.TIOCGPTN, unsafe.Pointer(&n))); err != nil {
		syscall.Close(fd)
		return nil, "", err
	}
	return os.NewFile(uintptr(fd), "ptmx"), fmt.Sprintf("/dev/pts/%d", n), nil
}

func resize(f *os.File, cols, rows int) error {
	ws := winsize{Row: uint16(min(max(rows, 2), 500)), Col: uint16(min(max(cols, 2), 1000))}
	c, err := f.SyscallConn() // 不用 Fd()，它会把文件改回阻塞模式
	if err != nil {
		return err
	}
	var e error
	err = c.Control(func(fd uintptr) { e = ioctl(fd, syscall.TIOCSWINSZ, unsafe.Pointer(&ws)) })
	return errors.Join(err, e)
}

// ttyApps 是网页按钮可以直接打开的程序，都以车友身份运行。
var ttyApps = map[string]string{"3xui": "/usr/local/bin/3xui", "zf": "/usr/local/bin/zf"}

func ttyArgs(u *User, unit, pts, app string) []string {
	args := []string{"--quiet", "--collect", "--no-ask-password", "--unit=" + unit, "--slice=" + sliceName(u), "--description=网页终端 " + u.Name}
	for _, p := range []string{"Type=exec", "User=" + u.Name, "WorkingDirectory=/home/" + u.Name, "UMask=0022",
		"StandardInput=tty-force", "StandardOutput=tty", "StandardError=tty", "TTYPath=" + pts,
		// 关掉网页后，tmux、nohup 等后台进程可以继续跑；此时服务仍算运行中，
		// slice 不会被回收，端口和限额约束一直有效。
		"ExitType=cgroup", "SendSIGHUP=yes", "TimeoutStopSec=5"} {
		args = append(args, "-p", p)
	}
	args = append(args, "-E", "TERM=xterm-256color", "-E", "COLORTERM=truecolor", "-E", "LANG=C.UTF-8", "/bin/bash", "-l")
	if path := ttyApps[app]; path != "" { // 程序结束后留在 shell 里，结果不会消失
		args = append(args, "-c", path+"; exec bash -i")
	}
	return args
}

// startTTY 在 shell 启动并连上主控后返回；之后的转发在后台进行。
func (h *Helper) startTTY(key string, r Request) error {
	if !ttyIDRE.MatchString(r.TTY) {
		return errors.New("终端编号不对")
	}
	if r.Run != "" && ttyApps[r.Run] == "" {
		return errors.New("这辆车不支持该程序，请先升级车辆")
	}
	unit := "carpool-tty-" + r.TTY[:12]
	ptmx, pid, err := h.spawnTTY(r, unit)
	if err != nil {
		log.Printf("终端 user=%q: %v", r.Name, err)
		return err
	}
	release := func() {
		ptmx.Close() // 相当于挂断，前台程序和 shell 会收到 SIGHUP
		h.mu.Lock()
		if h.ttys[r.Name]--; h.ttys[r.Name] <= 0 {
			delete(h.ttys, r.Name)
		}
		h.mu.Unlock()
	}
	ws, err := h.dial("/api/agent/tty/"+r.TTY, key)
	if err != nil {
		release()
		return errors.New("终端没有连上主控")
	}
	log.Printf("终端打开 user=%s unit=%s", r.Name, unit)
	go func() {
		start := time.Now()
		why := pumpTTY(ws, ptmx, pid)
		release()
		ws.Close(websocket.StatusNormalClosure, reason(why))
		log.Printf("终端关闭 user=%s unit=%s 时长=%s: %s", r.Name, unit, time.Since(start).Round(time.Second), why)
	}()
	return nil
}

// spawnTTY 全程持锁，避免与停用、删除账号交错。
func (h *Helper) spawnTTY(r Request, unit string) (*os.File, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	u := h.reg.Users[r.Name]
	if u == nil {
		return nil, "", errors.New("用户不存在")
	}
	if why := u.blockReason(time.Now()); why != "" || u.Locked {
		return nil, "", errors.New("账号" + orElse(why, "已停用") + "，不能打开终端")
	}
	total := 0
	for _, n := range h.ttys {
		total += n
	}
	if h.ttys[r.Name] >= ttyPerUser || total >= ttyPerCar {
		return nil, "", errors.New("打开的终端太多，请先关掉几个")
	}
	ptmx, pts, err := openPTY()
	if err != nil {
		return nil, "", err
	}
	slave, err := os.OpenFile(pts, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		ptmx.Close()
		return nil, "", err
	}
	defer slave.Close()
	if r.Cols == 0 || r.Rows == 0 {
		r.Cols, r.Rows = 80, 24
	}
	resize(ptmx, r.Cols, r.Rows)
	if _, err := run("systemd-run", ttyArgs(u, unit, pts, r.Run)...); err != nil {
		ptmx.Close()
		return nil, "", fmt.Errorf("终端启动失败: %w", err)
	}
	pid, _ := run("systemctl", "show", "-p", "MainPID", "--value", unit+".service")
	h.ttys[r.Name]++
	return ptmx, strings.TrimSpace(pid), nil
}

func orElse(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// pumpTTY 转发数据，返回结束原因。
func pumpTTY(ws *websocket.Conn, ptmx *os.File, pid string) string {
	end := make(chan string, 4)
	var input atomic.Int64
	input.Store(time.Now().Unix())
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, err := ptmx.Read(buf)
			if n > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				werr := ws.Write(ctx, websocket.MessageBinary, buf[:n])
				cancel()
				if werr != nil {
					end <- "连接已断开"
					return
				}
				time.Sleep(time.Duration(n) * time.Second / ttyRate)
			}
			if err != nil {
				end <- "终端已退出"
				return
			}
		}
	}()
	go func() {
		for {
			t, b, err := ws.Read(context.Background())
			if err != nil {
				end <- "连接已断开"
				return
			}
			if t == websocket.MessageText {
				var s struct{ Cols, Rows int }
				if json.Unmarshal(b, &s) == nil && s.Cols > 0 && s.Rows > 0 {
					resize(ptmx, s.Cols, s.Rows)
				}
				continue
			}
			input.Store(time.Now().Unix())
			if _, err := ptmx.Write(b); err != nil {
				end <- "终端已退出"
				return
			}
		}
	}()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case why := <-end:
			return why
		case <-t.C:
			if time.Now().Unix()-input.Load() > int64(ttyIdle/time.Second) {
				return "30 分钟没有操作，已自动断开"
			}
			// shell 已退出，但留下的后台进程还占着终端
			if pid != "" && pid != "0" {
				if _, err := os.Stat("/proc/" + pid); os.IsNotExist(err) {
					return "终端已退出"
				}
			}
		}
	}
}
