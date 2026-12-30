# 小内存 VPS 拼车面板

用 Linux 用户 + cgroup v2 切分 VPS，没有容器、虚拟机和 NAT。一个 Go 程序分两种角色：

- **主控**：网页，管理所有车，以普通用户运行。
- **车辆（agent）**：每台 VPS 上的 root 后台，主动连到主控，只接受固定操作（开通、限额、停用、改密等）和打开车友终端，不能执行任意命令。

主控停机时，车上的限额、到期和内存清理照常生效，只是暂时不能在网页上操作。

## 要求
- 车辆：Debian 12/13、KVM VPS（不支持 LXC/OpenVZ）、systemd、cgroup v2、ext4 根分区、amd64 或 arm64。目前只在 Debian 13 amd64 上测试过。不需要开放额外端口。
- 主控：使用 systemd 的 Debian，加一个域名。可以和车辆装在同一台。

## 安装主控
```bash
./build.sh                                                   # 生成 dist/carpool-setup.sh（单文件）
bash carpool-setup.sh master --url https://panel.example.com --https      # 自己申请证书，占用 80 和 443
bash carpool-setup.sh master --url https://panel.example.com --listen 127.0.0.1:18600   # 放在已有的 HTTPS 反代后面
```
反代要支持 WebSocket，读超时大于 60 秒，关掉缓存，并设置 `Host` 和 `X-Forwarded-For`（登录限速用；只信反代写的最后一项）。

`--https` 会下载 [lego](https://github.com/go-acme/lego) 申请 Let's Encrypt 证书，每天检查两次续期，新证书自动生效。

重设管理员密码（会同时关闭管理员的两步验证）：
```bash
systemctl stop carpool-master
printf %s '新密码' | setpriv --reuid carpool-master --regid carpool-master --clear-groups carpool passwd
systemctl start carpool-master
```
备份只需要 `/var/lib/carpool-master/state.json`（车辆、账号、车位；密码和钥匙只存哈希，两步验证密钥是明文）。

## 添加车辆
面板里点“添加车辆”，在新 VPS 上用 root 运行生成的命令。接入码 1 小时内有效，只能用一次。安装时会询问地址、IPv6 方式和内存池；不想被询问就在命令末尾加选项，例如 `-y --host vps.example.com --ipv6 dedicated`。

每辆车有自己的钥匙（`/etc/carpool/agent.key`）。在“车辆设置”里移除车辆或重新接入，旧钥匙立即作废。移除车辆不会动车上的账号和文件。

升级：把新的 `carpool-setup.sh` 传到主控和每辆车上直接运行。没给出的设置保持不变，`--help` 查看全部选项，`carpool-uninstall` 卸载。

## 账号和车位
- “账号”页汇总每个人在各辆车上的车位，可以开通、加车位、重置密码、关闭两步验证、在所有车停用或删除；单辆车的限额在车辆页改。
- 一个账号可以在多辆车上有车位，用户名相同。给已有账号加车位要勾选确认，避免把两个重名的人当成同一个。
- 改面板密码会同步到所有在线车辆的 SSH；离线的车会列出来，仍是旧密码。
- 账号的最后一个车位删除后，面板账号一起删除。
- 车上有、但没关联面板账号的用户，可以在“管理”里关联。

## 网页终端
以车友自己的账号打开，在他自己的 slice 里，受同样的限额和端口约束。车友只能开自己的，管理员可以开任意车友的；没有 root 终端。每人最多 4 个、每车最多 12 个，30 分钟没有输入会断开，输出限 1 MB/s。

关掉网页会结束前台程序；tmux、nohup 等后台进程会继续运行。打开和关闭记录在 `journalctl -u carpool-master` 和 `-u carpool-helper`。

## 3x-ui 一键安装
车友在面板点“安装或管理 3x-ui”，或在 SSH 里输入 `3xui`。脚本以车友身份运行，装在家目录（`~/x-ui`、`~/x-ui-data`、`~/x-ui-log`），自动选用自己端口段里的端口，并在 `~/autostart.sh` 里加上自启。

安装包由主控通过 HTTPS 提供，存放在主控的 `/usr/local/share/carpool/3xui`。来源（默认 `http://3x.linbei.de`）更新后，在主控上运行：
```bash
carpool-3xui-sync              # 或 carpool-3xui-sync 其他网址
```
来源是 HTTP、没有校验，脚本会显示新旧 SHA256，更新前请核对。

## 端口转发（realm）
车友在面板点“设置转发”，或在 SSH 里输入 `zf`。精简自 [realm-xwPF](https://github.com/zywe03/realm-xwPF)，不需要 root。

保留：TCP/UDP 转发、多目标分摊（轮流或按来源固定）、TLS 加密隧道的入口和出口（与 xwPF 的“TLS 自签证书”互通，两边伪装域名要一致）、单条启停、目标测试。
去掉：WebSocket、故障转移、权重、MPTCP、Proxy Protocol、网卡绑定、流量统计脚本和测速，它们多数需要 root。

规则在 `~/realm/rules`。realm 程序由车辆安装包统一装在 `/usr/local/lib/carpool/realm`，不占车友的磁盘额度；版本和校验值写在 `build.sh`。

## 路由跟踪
VPS 上装了 `/usr/local/bin/nexttrace` 时，车辆程序会自动给它 `cap_net_raw`，车友可以直接使用；升级 nexttrace 后约 15 秒内自动补上。权限只在这个文件上，车友自己复制的程序没有。

## IPv6 共享 / 独享
| 方式 | 效果 |
|---|---|
| `shared`（默认） | 车友共用本机主 IPv6 |
| `dedicated` | 每人一个固定 IPv6，出站默认使用，入站用自己的端口段 |

独享需要商家给出 /112 或更大的网段，并放行主地址以外的地址。安装脚本会实测，不通就用共享。随时可以切换，对所有车友生效：
```bash
bash carpool-setup.sh agent --ipv6 dedicated     # 或 shared；网段检测不对时加 --ipv6-prefix
```
地址由网段和 UID 算出（`网段:ca::编号`），删除账号后不会再分给别人。IPv4 不变。车友不能用别人的地址，也不能用主地址新建对外连接。

## 登录欢迎页
车友 SSH 登录时会看到自己的到期日、端口和用量，也可以随时运行 `usage`。Logo 改 `/etc/carpool/logo.txt`（纯文本，升级不覆盖）。

## 安装时改动的整机设置
- 所有登录用户（包括 root 的 SSH 会话）共用 `pool_mb` 内存池，root 会话有 48M 保护
- 启用 zram，并设 `vm.swappiness=100`、`vm.page-cluster=0`
- 内核日志不再打印到控制台（仅错误级别以上），避免串口慢的 VPS 在内存超限时整机卡顿；journal 里仍有
- 根分区开启用户配额（不改 fstab，由车辆程序启动时开启）
- `/proc` 隐藏他人进程；关闭非特权 user namespace
- 增加 nftables 表 `inet carpool`，只匹配 UID 20000–29999

卸载：先在面板里删除这辆车上的全部车友，再运行 `carpool-uninstall`。

## 内存超卖
每 2 秒检查一次，数值都在 `/etc/carpool/config.json`，改完重启 `carpool-helper`（zram 大小要重启 VPS 才变）：

| 配置 | 默认 | 作用 |
|---|---|---|
| `zram_mb` | 0（内存的一半） | 压缩内存 swap 的大小，-1 不用 |
| `user_swap_mb` | 64 | 每人可用的 swap |
| `kill_pct` | 90 | 用到额度（内存 + 可用 swap，不含缓存）的百分之几开始清理 |
| `guarantee_mb` | 40 | 每人保底 |

- 单人超线持续 10 秒：结束他占用最高的进程
- 整机超线持续 4 秒：从超出保底最多的人开始，每次结束一个进程

原因会显示在面板和登录页。被结束的程序不会自动重启。

## 磁盘读写限速
每人默认读、写各 20 MB/s，另外每秒读写次数限为该数值的 50 倍（至少 200 次）。在面板里改，0 为不限。用的是 cgroup 的 `io.max`，只管系统盘，读缓存和 zram 不受影响。

## 已知限制
- SSH 和网页终端自身的流量（scp、sftp、`ssh -D` 到客户端的一段）不计流量，也不受上传限速
- 下载方向不限速；流量统计包含本机回环，每 15 秒采样一次，注销前最后几秒可能漏计
- 车友只能指定自己端口段里的端口，但程序可以用系统随机分配的高位端口
- cron 和 at 对车友禁用，开机自启动用 `~/autostart.sh`
- 所有人共用一个内核和 IP；车友能读取机器上权限为"所有人可读"的文件
- 主控没有离线推送通知，只在页面上显示；状态在打开页面时才向车辆读取
- 主控重启后，网页会话和打开的终端会断开，需要重新登录
