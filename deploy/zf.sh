#!/bin/bash
# 端口转发（realm），以车友身份运行。精简自 https://github.com/zywe03/realm-xwPF
# 用法: zf [list|add|start|stop|restart|test|clear]
set -uo pipefail
umask 077
. /usr/local/lib/carpool/app.sh

bin=/usr/local/lib/carpool/realm dir=$HOME/realm
rules=$dir/rules conf=$dir/config.json logf=$dir/realm.log
sni_default=www.tesla.com
# 每条规则一行：开关|端口|类型|SNI|均衡方式|目标（空格分隔）|备注
# 类型 plain 直接转发，in 加密隧道入口，out 加密隧道出口
target_re='^([A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?|\[[0-9A-Fa-f:.]+\]):([0-9]{1,5})$'

[ -x "$bin" ] || die "这台车还没有 realm，请联系车主升级"
load() { list=(); [ ! -f "$rules" ] || mapfile -t list <"$rules"; }
save() { mkdir -p "$dir" && { [ ${#list[@]} -eq 0 ] || printf '%s\n' "${list[@]}"; } >"$rules.tmp" && mv "$rules.tmp" "$rules"; }
parse() { IFS='|' read -r on port type sni lb targets note <<<"$1"; }
running() { pgrep -u "$UID" -f "^$bin -c $conf" >/dev/null; }
enabled() { local r; for r in "${list[@]}"; do [ "${r%%|*}" = 1 ] && return; done; return 1; }
good_target() { [[ $1 =~ $target_re ]] && ((10#${BASH_REMATCH[3]} >= 1 && 10#${BASH_REMATCH[3]} <= 65535)); }

config() {
  local r t i any='[::]' sep='' out='{"log":{"level":"off"},"network":{"no_tcp":false,"use_udp":true},"endpoints":['
  [ -e /proc/net/if_inet6 ] || any=0.0.0.0
  for r in "${list[@]}"; do
    parse "$r"
    [ "$on" = 1 ] || continue
    read -ra t <<<"$targets"
    out+="$sep{\"listen\":\"$any:$port\",\"remote\":\"${t[0]}\"" sep=','
    if ((${#t[@]} > 1)); then
      out+=',"extra_remotes":['
      for ((i = 1; i < ${#t[@]}; i++)); do ((i > 1)) && out+=','; out+="\"${t[i]}\""; done
      out+="],\"balance\":\"$lb: $(printf '1, %.0s' "${t[@]}" | sed 's/, $//')\""
    fi
    case $type in
      in) out+=",\"remote_transport\":\"tls;sni=$sni;insecure\"" ;;
      out) out+=",\"listen_transport\":\"tls;servername=$sni\"" ;;
    esac
    out+='}'
  done
  printf '%s]}\n' "$out" >"$conf.tmp" && mv "$conf.tmp" "$conf"
}

stop() {
  local i
  pkill -TERM -u "$UID" -f "^$bin -c $conf"
  for ((i = 0; i < 20; i++)); do running || return 0; sleep 0.1; done
  pkill -KILL -u "$UID" -f "^$bin -c $conf"
  return 0
}
start() {
  load
  if ! enabled; then autostart_off realm; say "没有启用的转发"; return; fi
  if running; then say "转发已经在运行"; return; fi
  config || die "写入配置失败，请检查磁盘空间"
  autostart_on realm zf
  setsid nohup "$bin" -c "$conf" >"$logf" 2>&1 </dev/null 9>&- &
  local r i bad
  for ((i = 0; i < 20; i++)); do
    sleep 0.2; bad=''
    for r in "${list[@]}"; do parse "$r"; [ "$on" != 1 ] || used "$port" || bad+=" $port"; done
    [ -n "$bad" ] || { running && say "${green}转发已启动${plain}"; return; }
  done
  say "${red}这些端口没有启动成功：$bad${plain}"; tail -n 5 "$logf"; return 1
}
restart() { stop; start; }

show() {
  load
  say; say " ${bold}端口转发${plain}  $(running && echo "${green}运行中${plain}" || echo "${dim}未运行${plain}")"
  if [ ${#list[@]} -eq 0 ]; then say " 还没有转发"; say; return; fi
  local i t
  for i in "${!list[@]}"; do
    parse "${list[i]}"
    case $type in in) t="  加密入口（$sni）" ;; out) t="  加密出口（$sni）" ;; *) t='' ;; esac
    [[ $targets != *' '* ]] || t+=$([ "$lb" = iphash ] && echo "  按来源固定" || echo "  轮流")
    say " $((i + 1)). $([ "$on" = 1 ] && echo "$green开$plain" || echo "$dim停$plain")  ${bold}$host:$port${plain} → ${targets// /, }${dim}$t${note:+  # $note}$plain"
  done
  say
}

pick() { # 提示 -> $n（从 0 开始）
  [ ${#list[@]} -gt 0 ] || { say "还没有转发"; return 1; }
  ask "$1（1–${#list[@]}，回车取消）: " || return 1
  [[ $REPLY =~ ^[0-9]{1,3}$ ]] && ((10#$REPLY >= 1 && 10#$REPLY <= ${#list[@]})) || { [ -z "$REPLY" ] || say "没有这一条"; return 1; }
  n=$((10#$REPLY - 1))
}

reach() { # 目标 -> 能否建立 TCP 连接
  local h=${1%:*} p=${1##*:}
  h=${h#[}; h=${h%]}
  timeout 4 bash -c 'exec 3<>"/dev/tcp/$1/$2"' _ "$h" "$p" 2>/dev/null
}
test_() {
  load; local r t
  [ ${#list[@]} -gt 0 ] || { say "还没有转发"; return; }
  for r in "${list[@]}"; do
    parse "$r"
    for t in $targets; do printf ' %s → %s  ' "$port" "$t"; reach "$t" && say "${green}TCP 能连${plain}" || say "${red}TCP 连不上${plain}"; done
  done
  say " ${dim}目标只用 UDP 时，这里显示连不上是正常的${plain}"
}

add() {
  load
  local type=plain sni='' lb=roundrobin port targets='' note='' t r
  say " 1 直接转发 TCP 和 UDP（默认）"
  say " 2 加密隧道入口：这台收流量，加密发到另一台的出口"
  say " 3 加密隧道出口：解密后发到最终目标"
  ask " 类型: " || return 1
  case $REPLY in '' | 1) ;; 2) type=in ;; 3) type=out ;; *) say "没有这个类型"; return 1 ;; esac
  free_port "$from" "$to" 1; port=$REPLY
  ask " 本机端口，$from–$to [$port]: " || return 1
  port=${REPLY:-$port}
  [[ $port =~ ^[0-9]{1,5}$ ]] && port=$((10#$port)) && ((port >= from && port <= to)) || { say "${red}端口只能在 $from–$to 之间${plain}"; return 1; }
  for r in "${list[@]}"; do [ "$(cut -d'|' -f2 <<<"$r")" != "$port" ] || { say "${red}端口 $port 已经有一条转发${plain}"; return 1; }; done
  if used "$port" || used_udp "$port"; then say "${red}端口 $port 正被你的其他程序占用${plain}"; return 1; fi
  say " 目标写成 地址:端口，IPv6 写成 [地址]:端口；多个用空格隔开会分摊流量"
  ask " $([ $type = in ] && echo "出口机器的地址" || echo "目标地址"): " || return 1
  for t in ${REPLY//,/ }; do
    good_target "$t" || { say "${red}目标写法不对: $t${plain}"; return 1; }
    targets+="${targets:+ }$t"
  done
  [ -n "$targets" ] || { say "没有填目标"; return 1; }
  if [[ $targets == *' '* ]]; then
    ask " 分摊方式：1 轮流（默认） 2 同一来源固定走同一个: " || return 1
    [ "$REPLY" != 2 ] || lb=iphash
  fi
  if [ $type != plain ]; then
    ask " 伪装域名，入口和出口必须一样 [$sni_default]: " || return 1
    sni=${REPLY:-$sni_default}
    [[ $sni =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ ]] || { say "${red}域名写法不对${plain}"; return 1; }
    say " ${yellow}只有 TCP 会加密，UDP 仍是明文转发。${plain}"
  fi
  ask " 备注（可留空）: " || return 1
  note=$(tr -d '|\000-\037\177' <<<"$REPLY"); note=${note:0:30}
  for t in $targets; do reach "$t" || say " ${yellow}提醒：现在用 TCP 连不上 $t，规则仍会保存${plain}"; done
  list+=("1|$port|$type|$sni|$lb|$targets|$note")
  save || { say "${red}保存失败，请检查磁盘空间${plain}"; return 1; }
  restart
}

clear_() {
  ask "会停止转发并删除全部规则。输入 yes 确认: " || return 1
  [ "$REPLY" = yes ] || { say "已取消"; return; }
  stop; autostart_off realm; rm -rf "$dir"; say "已删除"
}

menu() {
  local n
  while :; do
    show
    say " 1 添加   2 删除   3 开启或停用一条   4 测试目标   5 重启   6 全部删除   0 退出"
    ask " 请选择: " || return
    case $REPLY in
      1) add ;;
      2) pick " 删除第几条" && { list=("${list[@]:0:n}" "${list[@]:n+1}"); save && restart; } ;;
      3) pick " 开启或停用第几条" && { parse "${list[n]}"; list[n]=$((1 - on))${list[n]:1}; save && restart; } ;;
      4) test_ ;; 5) restart ;; 6) clear_ ;; 0 | '') return ;; *) say "没有这个选项" ;;
    esac
  done
}

lock zf
case ${1:-} in
  '') menu ;; list) show ;; add) add ;; start) start ;; stop) stop; say "已停止" ;; restart) restart ;; test) test_ ;; clear) clear_ ;;
  *) sed -n '3s/^# //p' "$0"; exit 2 ;;
esac
