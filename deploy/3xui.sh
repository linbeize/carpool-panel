#!/bin/bash
# 3x-ui 一键安装和管理，装在自己的家目录，不需要 root。改自 http://3x.linbei.de/install.sh
# 用法: 3xui [install|info|start|stop|restart|account|update|log|uninstall]
set -uo pipefail
umask 077
. /usr/local/lib/carpool/app.sh

app=$HOME/x-ui data=$HOME/x-ui-data logs=$HOME/x-ui-log db=$HOME/x-ui-data/x-ui.db
export XUI_DB_FOLDER=$data XUI_LOG_FOLDER=$logs XUI_BIN_FOLDER=$app/bin XUI_MAIN_FOLDER=$app XRAY_VMESS_AEAD_FORCED=false

installed() { [ -x "$app/x-ui" ] && [ -f "$db" ]; }
need() { installed || die "还没有安装 3x-ui，请先运行 3xui"; }
running() { pgrep -u "$UID" -x x-ui >/dev/null; }
sql() { sqlite3 -cmd '.timeout 5000' "$db" "$1"; }
setting() { sql "SELECT value FROM settings WHERE key='$1' LIMIT 1"; }
put() { sql "DELETE FROM settings WHERE key='$1'; INSERT INTO settings(key,value) VALUES('$1','$2')"; }
hex() { od -An -N"$1" -tx1 /dev/urandom | tr -d ' \n'; }

# Xray 的内部接口默认用 62789，不在车友的端口段里，这里换成自己的端口。
template() {
  cat <<J
{"log":{"access":"none","error":"none","loglevel":"warning","dnsLog":false},
"api":{"tag":"api","services":["HandlerService","LoggerService","StatsService"]},
"inbounds":[{"tag":"api","listen":"127.0.0.1","port":$1,"protocol":"dokodemo-door","settings":{"address":"127.0.0.1"}}],
"outbounds":[{"tag":"direct","protocol":"freedom","settings":{"domainStrategy":"UseIP"}},{"tag":"blocked","protocol":"blackhole","settings":{}}],
"policy":{"levels":{"0":{"statsUserDownlink":true,"statsUserUplink":true}},"system":{"statsInboundDownlink":true,"statsInboundUplink":true,"statsOutboundDownlink":true,"statsOutboundUplink":true}},
"routing":{"domainStrategy":"AsIs","rules":[{"type":"field","inboundTag":["api"],"outboundTag":"api"},{"type":"field","outboundTag":"blocked","ip":["geoip:private"]},{"type":"field","outboundTag":"blocked","protocol":["bittorrent"]}]},
"stats":{}}
J
}

fetch() { # 下载并解压到 ~/.x-ui.new
  local arch
  case $(uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) die "不支持的架构 $(uname -m)" ;; esac
  [ -n "${v[panel]}" ] || die "这台车还没有接入面板，无法下载"
  if ((v[disk_mb] * 1024 - v[disk_kb] < 170 * 1024)); then
    die "磁盘空间不够：安装需要 170 MB，你还剩 $(((v[disk_mb] * 1024 - v[disk_kb]) / 1024)) MB"
  fi
  rm -rf "$HOME/.x-ui.new"; mkdir "$HOME/.x-ui.new" || exit 1
  say "下载 3x-ui（约 55 MB）..."
  if ! curl -fSL --progress-bar -m 900 "${v[panel]}/3xui/x-ui-linux-$arch.tar.gz" | tar -xz --no-same-owner -C "$HOME/.x-ui.new" ||
    [ ! -s "$HOME/.x-ui.new/x-ui/bin/xray-linux-$arch" ] || [ ! -s "$HOME/.x-ui.new/x-ui/x-ui" ]; then
    rm -rf "$HOME/.x-ui.new"; die "下载或解压失败，请检查磁盘空间后重试，或联系车主"
  fi
  chmod 700 "$HOME/.x-ui.new/x-ui/x-ui" "$HOME/.x-ui.new/x-ui/bin/xray-linux-$arch"
}

start() {
  need
  if running; then say "3x-ui 已经在运行"; return; fi
  # 在网页里把 Xray 配置恢复默认后，内部接口会变回 62789 而启动失败，这里自动改回来
  if [ -z "$(setting xrayTemplateConfig)" ]; then free_port "$to" "$from" -1; put xrayTemplateConfig "$(template "$REPLY")"
  elif [[ $(setting xrayTemplateConfig) == *62789* ]]; then
    free_port "$to" "$from" -1; sql "UPDATE settings SET value=replace(value,'62789','$REPLY') WHERE key='xrayTemplateConfig'"
  fi
  mkdir -p "$logs"
  (cd "$app" && exec setsid nohup ./x-ui) >"$logs/x-ui.log" 2>&1 </dev/null 9>&- & # 不带着锁
  local port i
  port=$(setting webPort)
  for ((i = 0; i < 40; i++)); do
    sleep 0.5
    if used "$port"; then say "${green}3x-ui 已启动${plain}"; return; fi
    running || break
  done
  say "${red}3x-ui 没有启动成功，最后的日志：${plain}"; tail -n 8 "$logs/x-ui.log"; return 1
}
stop() {
  local i
  pkill -TERM -u "$UID" -x x-ui
  for ((i = 0; i < 20; i++)); do running || break; sleep 0.25; done
  pkill -KILL -u "$UID" -x x-ui
  pkill -KILL -u "$UID" -f "^$app/bin/xray-linux-"
  return 0
}

info() {
  need
  local s
  s=$("$app/x-ui" setting -show 2>/dev/null)
  say
  say " ${bold}3x-ui$(running && echo "  ${green}运行中" || echo "  ${red}已停止")${plain}"
  say " 地址    ${green}http://$host:$(setting webPort)$(setting webBasePath)${plain}"
  say " 用户名  $(sed -n 's/^username: *//p' <<<"$s")"
  say " 密码    $(sed -n 's/^userpasswd: *//p' <<<"$s")"
  say
  say " ${yellow}添加入站时，端口只能填 $from–$to 里没用过的${plain}，面板随机给的端口用不了。"
  say " 地址是 http，密码会明文传输。有证书的话，请在 3x-ui 的面板设置里填上。"
  say " 再次查看或管理：输入 ${bold}3xui${plain}"
  say
}

install_() {
  if installed; then info; return; fi
  if [ -e "$app" ] || [ -e "$data" ]; then die "~/x-ui 或 ~/x-ui-data 已存在，但不是完整的 3x-ui。请先改名或删除"; fi
  say; say " ${bold}安装 3x-ui${plain}"; say " 装到你的家目录，约占 150 MB 磁盘；开机和重启进程后会自动运行。"
  if ((v[mem_mb] < 96)); then say " ${yellow}你的内存是 ${v[mem_mb]} MB，低于建议的 96 MB，可能会因超限被结束。${plain}"; fi
  ask " 现在安装吗？[Y/n] " || exit 1
  case $REPLY in '' | y | Y | yes) ;; *) say " 已取消"; return ;; esac
  fetch
  local web api sub p
  free_port "$from" "$to" 1; web=$REPLY
  free_port "$to" "$from" -1; api=$REPLY
  [ "$web" != "$api" ] || die "至少需要两个空闲端口"
  sub=''
  for ((p = api - 1; p >= from; p--)); do
    [ "$p" != "$web" ] && ! used "$p" && ! used_udp "$p" && { sub=$p; break; }
  done
  sub=${sub:-$api}
  mkdir -p "$data" "$logs" && mv "$HOME/.x-ui.new/x-ui" "$app" && rmdir "$HOME/.x-ui.new" || die "安装失败"
  say "初始化 ..."
  if ! { "$app/x-ui" setting -username "u$(hex 4)" -password "$(hex 8)" -port "$web" >/dev/null 2>&1 &&
    put webBasePath "/$(hex 6)/" && put subPort "$sub" && put xrayTemplateConfig "$(template "$api")"; }; then
    rm -rf "$app" "$data" "$logs"; die "初始化失败，已还原"
  fi
  # 以前手工写过 x-ui 启动命令的就不重复加
  grep -qs 'x-ui' "$auto" || autostart_on 3x-ui 3xui
  start && info
}

update() {
  need; fetch
  stop
  rm -rf "$HOME/.x-ui.old"
  mv "$app" "$HOME/.x-ui.old" && mv "$HOME/.x-ui.new/x-ui" "$app" && rmdir "$HOME/.x-ui.new" || die "替换失败"
  cp -p "$db" "$db.bak"
  "$app/x-ui" migrate >/dev/null 2>&1
  if start; then rm -rf "$HOME/.x-ui.old"; say "${green}已更新到 $("$app/x-ui" -v)${plain}"; return; fi
  say "新版没有启动成功，换回旧版 ..."
  stop; rm -rf "$app"; mv "$HOME/.x-ui.old" "$app"; cp -p "$db.bak" "$db"; start
}

account() {
  need
  local u p
  ask "新用户名（留空随机）: " || return 1; u=${REPLY:-u$(hex 4)}
  ask "新密码（留空随机）: " || return 1; p=${REPLY:-$(hex 8)}
  [[ $u =~ ^[A-Za-z0-9_.@-]+$ && $p =~ ^[[:graph:]]{6,}$ ]] || die "用户名只能用字母数字和 _ . @ -；密码至少 6 位，不能有空格"
  "$app/x-ui" setting "-username=$u" "-password=$p" >/dev/null 2>&1 || die "修改失败"
  info
}

uninstall_() {
  [ -e "$app" ] || [ -e "$data" ] || die "没有安装 3x-ui"
  ask "会删除 3x-ui 和全部入站、客户数据，无法恢复。输入 yes 确认: " || return 1
  [ "$REPLY" = yes ] || { say "已取消"; return; }
  stop
  rm -rf "$app" "$data" "$logs"
  if [ -f "$auto" ]; then
    autostart_off 3x-ui
    if grep -q 'x-ui' "$auto"; then say "~/autostart.sh 里还有手写的 x-ui 启动命令，请自己删掉"; fi
  fi
  say "${green}已卸载${plain}"
}

menu() {
  while :; do
    info
    say " 1 启动   2 停止   3 重启   4 改用户名和密码   5 更新   6 看日志   7 卸载   0 退出"
    ask " 请选择: " || return
    case $REPLY in
      1) start ;; 2) stop; say "已停止" ;; 3) stop; start ;; 4) account; continue ;; 5) update ;;
      6) tail -n 40 "$logs/x-ui.log" ;; 7) uninstall_; installed || return ;; 0 | '') return ;; *) say "没有这个选项" ;;
    esac
    ask " 按回车继续 " || return
  done
}

lock 3xui
case ${1:-} in
  '') if installed; then menu; else install_; fi ;;
  install) install_ ;; info) info ;; start) start ;; stop) stop; say "已停止" ;; restart) stop; start ;;
  account) account ;; update) update ;; log) need; tail -n 60 "$logs/x-ui.log" ;; uninstall) uninstall_ ;;
  *) sed -n '3s/^# //p' "$0"; exit 2 ;;
esac
