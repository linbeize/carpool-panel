#!/bin/bash
# 拼车面板安装 / 升级 / 修改设置。以 root 运行，可重复执行。
set -euo pipefail
cd "$(dirname "$0")"
usage() { cat <<'H'
用法: bash carpool-setup.sh master|agent [选项]
首次安装时，没给出的选项会逐项询问；升级时没给出的设置保持不变。
不写 master 或 agent 时，升级本机已装的部分。一台 VPS 可以两样都装。

master  主控网页，管理所有车
  --url 网址              面板网址，例如 https://panel.example.com
  --listen 地址:端口      监听地址（默认 127.0.0.1:8088，由你自己的 HTTPS 反代转发）
  --https                 不用反代：直接申请证书并监听公网 443

agent   一辆车。面板里“添加车辆”会给出现成的命令
  --master 网址           主控的网址
  --code 接入码           一次性接入码
  --host 地址             给车友看的域名或 IP
  --ipv6 shared|dedicated 共享主 IPv6，或每位车友独享一个
  --ipv6-prefix 网段      独享时用的网段（默认自动检测），例如 2001:db8:1:2::/64
  --pool MB               车友合计内存上限（默认为总内存的 55%）
  --proc-group 组         仍可看到全部进程的用户组（给监控程序用）

  -y                      不询问，没给出的用默认值
H
}
die() { echo "错误: $*" >&2; exit 1; }
mode='' url='' listen='' https='' code='' host='' ipv6='' prefix='' pool='' group='' yes=''
case ${1:-} in master | agent) mode=$1; shift ;; esac
while [ $# -gt 0 ]; do
  case $1 in
    --url | --listen | --master | --code | --host | --ipv6 | --ipv6-prefix | --pool | --proc-group) [ $# -ge 2 ] || die "$1 缺少值" ;;&
    --url | --master) url=${2%/}; shift 2 ;;
    --listen) listen=$2; shift 2 ;;
    --code) code=$2; shift 2 ;;
    --host) host=$2; shift 2 ;;
    --ipv6) ipv6=$2; shift 2 ;;
    --ipv6-prefix) prefix=$2; shift 2 ;;
    --pool) pool=$2; shift 2 ;;
    --proc-group) group=$2; shift 2 ;;
    --https) https=1; shift ;;
    -y) yes=1; shift ;;
    -h | --help) usage; exit 0 ;;
    *) usage; die "未知选项 $1" ;;
  esac
done
case $ipv6 in '' | shared | dedicated) ;; *) die "--ipv6 只能是 shared 或 dedicated" ;; esac

# ---------- 通用 ----------
[ "$(id -u)" = 0 ] || die "需要 root"
command -v apt-get >/dev/null && [ -d /run/systemd/system ] || die "只支持使用 systemd 的 Debian 系统"
case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) die "不支持的架构 $(uname -m)" ;; esac
bin=./carpool-$arch
[ -f "$bin" ] || die "安装包里没有 $arch 程序"
chmod +x "$bin"
conf=/etc/carpool/config.json
units=/etc/systemd/system
do_master='' do_agent=''
case $mode in
  master) do_master=1 ;;
  agent) do_agent=1 ;;
  *)
    if [ -f $units/carpool-master.service ]; then do_master=1; fi
    if [ -f $units/carpool-helper.service ]; then do_agent=1; fi
    [ -n "$do_master$do_agent" ] || { usage; die "首次安装请写明 master 或 agent"; } ;;
esac
ask() { # 提示 默认值 -> $REPLY
  REPLY=$2
  if [ -z "$yes" ] && { : </dev/tty; } 2>/dev/null; then
    read -r -p "$1${2:+ [$2]}: " REPLY </dev/tty || REPLY=''
    REPLY=${REPLY:-$2}
  fi
}
get() { grep -oP "\"$1\": \"?\K[^\",]+" $conf 2>/dev/null || true; }
common() {
  install -m 0755 "$bin" /usr/local/sbin/carpool.new && mv /usr/local/sbin/carpool.new /usr/local/sbin/carpool
  install -m 0755 uninstall.sh /usr/local/sbin/carpool-uninstall
  install -d -m 0755 /etc/carpool
  [ -f /etc/carpool/logo.txt ] || install -m 0644 logo.txt /etc/carpool/logo.txt
}
put() { [ $# -eq 0 ] || /usr/local/sbin/carpool set "$@"; }

# ---------- 主控 ----------
install_master() {
  local settings=() newpw=''
  if [ ! -f $units/carpool-master.service ] && [ -z "$url" ]; then ask "面板网址，例如 https://panel.example.com" ""; url=${REPLY%/}; fi
  if [ -n "$url" ]; then
    [[ $url =~ ^https:// ]] || die "面板网址须以 https:// 开头"
    settings+=("panel_url=$url")
  elif [ -z "$(get panel_url)" ]; then die "需要 --url"; fi
  if [ -n "$listen" ]; then settings+=("listen=$listen" trust_proxy=true tls_cert= tls_key=)
  elif [ -z "$https" ] && [ ! -f $units/carpool-master.service ]; then settings+=(trust_proxy=true); fi
  id carpool-master >/dev/null 2>&1 || useradd -r -U -M -d /nonexistent -s /usr/sbin/nologin carpool-master
  common
  install -m 0644 carpool-master.service $units/
  # 供新车下载
  install -d -m 0755 /usr/local/share/carpool
  if [ -n "${CARPOOL_SETUP:-}" ] && [ ! "$CARPOOL_SETUP" -ef /usr/local/share/carpool/carpool-setup.sh ]; then
    install -m 0644 "$CARPOOL_SETUP" /usr/local/share/carpool/carpool-setup.sh.new
    mv /usr/local/share/carpool/carpool-setup.sh.new /usr/local/share/carpool/carpool-setup.sh
  fi
  install -m 0755 3xui-sync.sh /usr/local/sbin/carpool-3xui-sync
  [ -f /usr/local/share/carpool/3xui/x-ui-linux-amd64.tar.gz ] || carpool-3xui-sync || echo "3x-ui 安装包没有取到，车友暂时不能一键安装。之后可运行 carpool-3xui-sync 重试"
  put "${settings[@]}"
  install -d -m 0700 -o carpool-master -g carpool-master /var/lib/carpool-master
  if [ ! -f /var/lib/carpool-master/state.json ]; then
    newpw=$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')
    printf %s "$newpw" | setpriv --reuid carpool-master --regid carpool-master --clear-groups /usr/local/sbin/carpool passwd
  fi
  systemctl daemon-reload
  systemctl enable -q carpool-master
  systemctl restart carpool-master
  if [ -n "$https" ]; then bash ./https.sh "$(get panel_url | sed 's|^https://||')" || die "HTTPS 没有配置成功，处理好后用 master --https 重试"; fi
  sleep 1
  systemctl is-active -q carpool-master || die "主控没有启动，请看: journalctl -u carpool-master"
  echo
  echo "主控已就绪: $(get panel_url)   卸载: carpool-uninstall"
  [ -n "$(get tls_cert)" ] || echo "请把 HTTPS 反代指向 $(get listen | sed 's/^$/127.0.0.1:8088/')，需支持 WebSocket，并传递 Host 和 X-Forwarded-For"
  [ -z "$newpw" ] || echo "管理员: admin   密码: $newpw （请登录后修改，并开启两步验证）"
}

# ---------- 车辆 ----------
install_agent() {
  local first='' settings=() v total ip name found
  if v=$(systemd-detect-virt -c 2>/dev/null); then die "这是 $v 容器，无法设置配额和内核参数，请用 KVM VPS"; fi
  [ "$(stat -fc %T /sys/fs/cgroup)" = cgroup2fs ] || die "需要 cgroup v2"
  [ "$(findmnt -no FSTYPE /)" = ext4 ] || die "目前只支持 ext4 根分区"
  [ -f $units/carpool-helper.service ] || first=1
  [ -z "$code" ] || [ -n "$url" ] || die "--code 要和 --master 一起用"
  [ -z "$url" ] || [ -n "$code" ] || die "--master 要和 --code 一起用"
  if [ -n "$first" ]; then
    total=$(awk '/MemTotal/{print int($2/1024)}' /proc/meminfo)
    if [ -z "$host" ]; then
      ip=$(ip -4 route get 1.1.1.1 2>/dev/null | grep -oP 'src \K\S+' || true)
      ask "给车友看的域名或 IP" "${ip:-$(hostname -f 2>/dev/null || hostname)}"; host=$REPLY
    fi
    if [ -z "$ipv6" ]; then
      echo "IPv6 分配方式:"
      echo "  1) 共享: 所有车友共用本机的 IPv6"
      echo "  2) 独享: 每位车友一个独立 IPv6（需要商家给整段并放行）"
      ask "请选择" 1
      case $REPLY in 1 | shared) ipv6=shared ;; 2 | dedicated) ipv6=dedicated ;; *) die "请输入 1 或 2" ;; esac
    fi
    if [ -z "$pool" ]; then ask "车友合计内存上限 MB（本机共 ${total}MB）" $((total * 55 / 100)); pool=$REPLY; fi
  fi
  [ -z "$host" ] || [[ $host =~ ^[A-Za-z0-9.:-]+$ ]] || die "地址不对: $host"
  [ -z "$pool" ] || [[ $pool =~ ^[0-9]+$ ]] || die "内存上限须为整数"
  export DEBIAN_FRONTEND=noninteractive
  if ! command -v setquota >/dev/null || ! command -v nft >/dev/null || ! command -v sqlite3 >/dev/null || ! command -v curl >/dev/null; then
    echo "安装 quota、nftables、sqlite3 和 curl ..."
    { apt-get update -q && apt-get install -yq --no-install-recommends quota nftables sqlite3 curl; } >/var/log/carpool-apt.log 2>&1 || { tail -20 /var/log/carpool-apt.log; die "软件包安装失败"; }
  fi

  if [ "$ipv6" = dedicated ]; then
    echo "实测独享 IPv6 是否可用 ..."
    if found=$("$bin" check-ipv6 ${prefix:+"$prefix"}); then
      settings+=("ipv6_mode=dedicated" "ipv6_iface=${found% *}" "ipv6_prefix=${found#* }")
      echo "可用，网段 ${found#* }，网卡 ${found% *}"
    elif [ -n "$first" ]; then
      echo "独享 IPv6 不可用（原因见上），改为共享。以后可以用 --ipv6 dedicated 重试。"
      settings+=("ipv6_mode=shared")
    else die "独享 IPv6 不可用，现有设置没有改动"; fi
  elif [ "$ipv6" = shared ]; then settings+=("ipv6_mode=shared")
  elif [ -n "$prefix" ]; then die "--ipv6-prefix 要和 --ipv6 dedicated 一起用"; fi
  [ -z "$host" ] || settings+=("ssh_host=$host")
  [ -z "$pool" ] || settings+=("pool_mb=$pool")
  [ -z "$group" ] || settings+=("proc_group=$group")
  [ -z "$first" ] || settings+=("ssh_port=$(sshd -T 2>/dev/null | awk '$1=="port"{print $2; exit}' | grep -E '^[0-9]+$' || echo 22)")
  common
  install -m 0644 carpool-helper.service $units/
  install -m 0755 usage.sh /usr/local/bin/usage
  install -m 0755 3xui.sh /usr/local/bin/3xui
  install -m 0755 zf.sh /usr/local/bin/zf
  install -d -m 0755 /usr/local/lib/carpool
  install -m 0644 app.sh /usr/local/lib/carpool/app.sh
  # 先放新文件再改名：正在运行的转发不受影响
  install -m 0755 "realm-$arch" /usr/local/lib/carpool/realm.new && mv /usr/local/lib/carpool/realm.new /usr/local/lib/carpool/realm
  install -m 0644 profile.sh /etc/profile.d/zz-carpool.sh
  put "${settings[@]}"
  if [ -n "$code" ]; then name=$(/usr/local/sbin/carpool join "$url" "$code") || exit 1; fi
  if [ -f $units/carpool-web.service ]; then # 旧版每台车自带网页，现在统一由主控提供
    echo "停用旧版单机面板 ..."
    systemctl disable -q --now carpool-web
    rm -f $units/carpool-web.service
    if [ -f $units/carpool-cert.timer ] && [ ! -f $units/carpool-master.service ]; then
      systemctl disable -q --now carpool-cert.timer
      rm -f $units/carpool-cert.service $units/carpool-cert.timer
    fi
  fi
  systemctl daemon-reload
  systemctl enable -q carpool-helper
  systemctl restart carpool-helper
  sleep 3
  systemctl is-active -q carpool-helper || die "服务没有启动，请看: journalctl -u carpool-helper"
  echo
  echo "车辆已就绪。配置: $conf   卸载: carpool-uninstall"
  if [ ! -f /etc/carpool/agent.key ]; then echo "还没有接入主控。请在面板里“添加车辆”，再运行给出的命令。"
  elif journalctl -u carpool-helper --since -20s -o cat | grep -q 已连上主控; then echo "已连上主控 $(get panel_url)${name:+，车名：$name}"
  else echo "暂时没连上主控，会自动重试。原因: journalctl -u carpool-helper"; fi
}

[ -z "$do_master" ] || install_master
[ -z "$do_agent" ] || install_agent
