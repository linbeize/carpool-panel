package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
)

type Config struct {
	PanelURL    string `json:"panel_url"`   // 面板网址：车辆连它，也展示给车友
	Listen      string `json:"listen"`      // 主控监听地址
	TLSCert     string `json:"tls_cert"`    // 可选：主控证书路径
	TLSKey      string `json:"tls_key"`     // 可选：主控私钥路径
	TrustProxy  bool   `json:"trust_proxy"` // 主控放在反代后面时设为 true，从 X-Forwarded-For 取访客地址
	MasterState string `json:"master_state"`
	AgentKey    string `json:"agent_key"` // 车辆钥匙文件，仅 root 可读

	SSHHost      string `json:"ssh_host"`       // 展示给车友的地址
	SSHPort      int    `json:"ssh_port"`       // 展示给车友的端口
	PoolMB       int    `json:"pool_mb"`        // 所有登录用户合计内存上限
	ZramMB       int    `json:"zram_mb"`        // zram 大小；0 = 内存的一半，-1 = 不用
	UserSwapMB   int    `json:"user_swap_mb"`   // 每人可用的 swap
	GuaranteeMB  int    `json:"guarantee_mb"`   // 每人保底，未超过时整机紧张也不会被清理
	KillPct      int    `json:"kill_pct"`       // 用到额度的百分之几开始清理
	IPv6Mode     string `json:"ipv6_mode"`      // shared = 共用主地址；dedicated = 每人一个
	IPv6Prefix   string `json:"ipv6_prefix"`    // 独享时用来分配的网段
	IPv6Iface    string `json:"ipv6_iface"`     // 独享时地址加在哪块网卡
	PortBase     int    `json:"port_base"`      // 车友端口段起点
	PortsPerUser int    `json:"ports_per_user"` // 每人端口数
	MaxUsers     int    `json:"max_users"`
	ProcGroup    string `json:"proc_group"` // 可选：仍能看到全部进程的用户组（监控程序用）
	Socket       string `json:"socket"`
	HelperState  string `json:"helper_state"`
}

func defaultConfig() Config {
	return Config{
		Listen: "127.0.0.1:8088", SSHHost: "localhost", SSHPort: 22, PoolMB: 256, UserSwapMB: 64, GuaranteeMB: 40, KillPct: 90,
		IPv6Mode: "shared", PortBase: 10000, PortsPerUser: 20, MaxUsers: 100,
		Socket:      "/run/carpool/helper.sock",
		HelperState: "/var/lib/carpool/users.json",
		MasterState: "/var/lib/carpool-master/state.json",
		AgentKey:    "/etc/carpool/agent.key",
	}
}

// 网址会写进接入命令，只允许不需要转义的字符。
var urlRE = regexp.MustCompile(`^https?://([A-Za-z0-9.-]+|\[[0-9a-fA-F:]+\])(:[0-9]+)?$`)

func (c Config) check() error {
	if c.PanelURL != "" && !urlRE.MatchString(c.PanelURL) {
		return errors.New("panel_url 应形如 https://panel.example.com，末尾不带斜杠")
	}
	if c.PortBase < 1024 || c.PortsPerUser < 1 || c.MaxUsers < 1 || c.PortBase+c.PortsPerUser*c.MaxUsers > 65536 {
		return errors.New("端口范围或人数不合法")
	}
	if c.PoolMB < 64 || c.UserSwapMB < 0 || c.GuaranteeMB < 0 || c.KillPct < 50 || c.KillPct > 100 {
		return errors.New("内存相关设置不合法")
	}
	switch c.IPv6Mode {
	case "shared":
	case "dedicated":
		if _, err := parsePrefix(c.IPv6Prefix); err != nil {
			return err
		}
		if c.IPv6Iface == "" {
			return errors.New("独享 IPv6 需要设置 ipv6_iface")
		}
	default:
		return errors.New("ipv6_mode 只能是 shared 或 dedicated")
	}
	return nil
}

func configPath() string {
	if p := os.Getenv("CARPOOL_CONFIG"); p != "" {
		return p
	}
	return "/etc/carpool/config.json"
}

func loadConfig() Config {
	c := defaultConfig()
	b, err := os.ReadFile(configPath())
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err == nil {
		err = c.check()
	}
	if err != nil {
		log.Fatalf("配置 %s: %v", configPath(), err)
	}
	return c
}

// mergeConfig 只改动给出的项，其余保持原样；结果不合法时不写入。
func mergeConfig(old []byte, pairs []string) ([]byte, error) {
	raw := map[string]any{}
	if len(old) > 0 {
		if err := json.Unmarshal(old, &raw); err != nil {
			return nil, err
		}
	}
	known := map[string]any{}
	b, _ := json.Marshal(defaultConfig())
	json.Unmarshal(b, &known)
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		def, exists := known[k]
		if !ok || !exists {
			return nil, fmt.Errorf("未知配置项 %q", p)
		}
		if _, isStr := def.(string); isStr {
			raw[k] = v
			continue
		}
		var x any
		if err := json.Unmarshal([]byte(v), &x); err != nil {
			return nil, fmt.Errorf("%s 的值不对: %q", k, v)
		}
		raw[k] = x
	}
	out, err := json.MarshalIndent(raw, "", " ")
	if err != nil {
		return nil, err
	}
	c := defaultConfig()
	if err := json.Unmarshal(out, &c); err != nil {
		return nil, err
	}
	return append(out, '\n'), c.check()
}

func setConfig(pairs []string) error {
	old, err := os.ReadFile(configPath())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	out, err := mergeConfig(old, pairs)
	if err != nil {
		return err
	}
	tmp := configPath() + ".tmp"
	if err := os.WriteFile(tmp, out, 0644); err != nil {
		return err
	}
	return errors.Join(os.Chmod(tmp, 0644), os.Rename(tmp, configPath()))
}
