# 3xui 和 zf 共用的函数，由它们 source。以车友身份运行。
red=$'\e[31m' green=$'\e[32m' yellow=$'\e[33m' bold=$'\e[1m' dim=$'\e[2m' plain=$'\e[0m'
say() { printf '%s\n' "$*"; }
die() { say "${red}$*${plain}" >&2; exit 1; }
ask() { local r; read -r -p "$1" r || return 1; REPLY=$r; }

[ "$UID" -ge 20000 ] && [ "$UID" -le 29999 ] || die "这个命令只给拼车账号使用"
declare -A v=()
while IFS='=' read -r k x; do [ -n "$k" ] && v[$k]=$x; done < "/run/carpool/users/$UID" || die "读不到账号信息，请稍后再试"
from=${v[port_from]} to=${v[port_to]}
host=${v[host]}; [[ $host == *:* ]] && host="[$host]"
cd "$HOME" || die "进不了家目录"
auto=$HOME/autostart.sh

used() { ss -Hltn "sport = :$1" | grep -q .; }
used_udp() { ss -Hlun "sport = :$1" | grep -q .; }
free_port() { # 起点 终点 步进 -> $REPLY
  local p
  for ((p = $1; p != $2 + $3; p += $3)); do used "$p" || used_udp "$p" || { REPLY=$p; return; }; done
  die "你的端口 $from–$to 都被占用了，请先停掉几个程序"
}
lock() { # 同一个程序只能开一个；后台启动的程序要用 9>&- 放开锁
  exec 9>"$HOME/.$1.lock"
  flock -n 9 || die "另一个 $1 正在运行"
}
autostart_on() { # 名称 命令；已有同名标记就不动
  if [ -f "$auto" ]; then
    ! grep -q "^# >>> $1" "$auto" || return 0
    cp -p "$auto" "$auto.bak"
  else printf '#!/bin/bash\n' >"$auto"; fi
  # 放在开头：用户自己的脚本可能以 exec 结尾，后面的内容不会执行
  local body first
  first=$(head -n 1 "$auto") body=$(tail -n +2 "$auto")
  if [[ $first != '#!'* ]]; then body=$first$'\n'$body first='#!/bin/bash'; fi
  printf '%s\n# >>> %s（由 %s 命令管理）\n/usr/local/bin/%s start\n# <<< %s\n%s\n' "$first" "$1" "$2" "$2" "$1" "$body" >"$auto.tmp" && chmod 700 "$auto.tmp" && mv "$auto.tmp" "$auto"
}
autostart_off() { [ ! -f "$auto" ] || sed -i "/^# >>> $1/,/^# <<< $1/d" "$auto"; }
