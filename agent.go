package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// 车辆这一侧：主动连到主控，只执行 Helper.handle 里的固定操作和开终端。
// 主控断开时，限额、到期和内存清理照常由本机执行。

func join(url, code string) error {
	if !urlRE.MatchString(url) {
		return errors.New("面板网址应形如 https://panel.example.com")
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://127.0.0.1") {
		return errors.New("面板网址必须是 https，否则车辆钥匙会明文传输")
	}
	cfg := loadConfig()
	b, _ := json.Marshal(map[string]string{"code": code})
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Post(url+"/api/enroll", "application/json", bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("连不上主控: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != 200 {
		return fmt.Errorf("主控拒绝接入（%d）: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct{ Key, Name string }
	if json.Unmarshal(body, &out) != nil || out.Key == "" {
		return errors.New("主控返回的内容不对，请检查网址")
	}
	tmp := cfg.AgentKey + ".tmp"
	os.Remove(tmp)
	if err := errors.Join(os.WriteFile(tmp, []byte(out.Key+"\n"), 0600), os.Rename(tmp, cfg.AgentKey), setConfig([]string{"panel_url=" + url})); err != nil {
		return err
	}
	fmt.Println(out.Name)
	return nil
}

func (h *Helper) runAgent(ctx context.Context) {
	b, err := os.ReadFile(h.cfg.AgentKey)
	if err != nil || h.cfg.PanelURL == "" {
		log.Print("尚未接入主控，只在本机执行限额")
		return
	}
	key, wait := strings.TrimSpace(string(b)), time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		err := h.agentOnce(ctx, key)
		if ctx.Err() != nil {
			return
		}
		if time.Since(start) > time.Minute {
			wait = time.Second
		}
		log.Printf("与主控的连接断开，%v 后重连: %v", wait, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 15*time.Second)
	}
}

func (h *Helper) dial(path, key string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, h.cfg.PanelURL+path, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + key}}})
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			return nil, errors.New("主控不认识这台车的钥匙，可能已被移除")
		}
		return nil, err
	}
	ws.SetReadLimit(256 << 10)
	return ws, nil
}

func (h *Helper) agentOnce(parent context.Context, key string) error {
	ws, err := h.dial("/api/agent", key)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	log.Printf("已连上主控 %s", h.cfg.PanelURL)
	send := func(f frame) error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return wsjson.Write(ctx, ws, f)
	}
	status := func() error {
		res := h.serve("agent", Request{Op: "list"})
		return send(frame{Res: &res})
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-parent.Done():
			ws.Close(websocket.StatusGoingAway, "车辆停止")
		case <-stop:
		}
	}()
	go func() { // 心跳独立进行，不受正在执行的操作影响
		t := time.NewTicker(beatEvery)
		defer t.Stop()
		for send(frame{}) == nil {
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
		ws.CloseNow()
	}()
	go status()
	slots := make(chan struct{}, 8)
	for {
		ctx, cancel := context.WithTimeout(parent, beatLost)
		var f frame
		err := wsjson.Read(ctx, ws, &f)
		cancel()
		if err != nil {
			return err
		}
		if f.Req == nil {
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			send(frame{ID: f.ID, Res: &Response{Error: "车辆正忙，请稍后再试"}})
			continue
		}
		go func() {
			defer func() { <-slots }()
			var res Response
			switch f.Req.Op {
			case "tty":
				if err := h.startTTY(key, *f.Req); err != nil {
					res.Error = err.Error()
				}
			case "list", "getkeys":
				res = h.serve("master", *f.Req)
			default:
				res = h.serve("master", *f.Req)
				status() // 先更新状态再回结果，面板刷新出来就是新的
			}
			send(frame{ID: f.ID, Res: &res})
		}()
	}
}
