#!/bin/bash
# 车友登录时显示的欢迎信息，也可随时运行 usage 查看。Logo 在 /etc/carpool/logo.txt。
# 全程只用 bash 内建命令、不启动子进程：进程数用满时仍能秒开。
LC_ALL=C.UTF-8
declare -A v=() C=()
while IFS='=' read -r k x; do [ -n "$k" ] && v[$k]=$x; done 2>/dev/null < "/run/carpool/users/$UID"
[ -n "${v[name]}" ] || { echo "暂时读不到账号信息，请稍后再试"; exit 0; }

R='' B=''
if [ -t 1 ] && [ "${TERM:-dumb}" != dumb ] && [ -z "$NO_COLOR" ]; then
  R=$'\e[0m' B=$'\e[1m'
  for k in 33 39 42 43 44 45 48 84 203 220 238 245; do C[$k]=$'\e[38;5;'$k'm'; done
fi

human() { # 字节数 -> $H
  if (($1 >= 1073741824)); then printf -v H '%d.%02dG' $(($1 / 1073741824)) $(($1 % 1073741824 * 100 / 1073741824))
  elif (($1 >= 1048576)); then printf -v H '%d.%dM' $(($1 / 1048576)) $(($1 % 1048576 * 10 / 1048576))
  else H=$(($1 / 1024))K; fi
}
bar() { # 标签 已用 上限 显示文字
  local pct=0 n w=30 col=42 i f='' e=''
  (($3 > 0)) && pct=$(($2 * 100 / $3))
  ((pct >= 60)) && col=220
  ((pct >= 85)) && col=203
  n=$((pct * w / 100))
  ((n > w)) && n=$w
  ((n == 0 && $2 > 0)) && n=1
  for ((i = 0; i < w; i++)); do if ((i < n)); then f+=━; else e+=─; fi; done
  printf '   %s  %s%s%s%s%s %3d%%  %s\n' "${C[245]}$1$R" "${C[$col]}" "$f" "${C[238]}" "$e" "$R" "$pct" "${C[245]}$4$R"
}
row() { printf '   %s  %s\n' "${C[245]}$1$R" "$2"; }
title() { printf '\n %s\n' "${C[43]}▍$R$B$1$R"; }

echo
grad=(33 39 45 44 43 42 48 84)
while IFS= read -r l; do
  o=' '
  for ((i = 0; i < ${#l}; i += 5)); do g=$((i / 5 > 7 ? 7 : i / 5)); o+=${C[${grad[g]}]}${l:i:5}; done
  printf '%s\n' "$o$R"
done 2>/dev/null < /etc/carpool/logo.txt

cg=/sys/fs/cgroup/user.slice/user-$UID.slice mem=0 pids=0 file=0 shmem=0
read -r mem 2>/dev/null < "$cg/memory.current"
# 扣掉可回收的文件缓存，只显示实际占用
while read -r k x; do case $k in file) file=$x ;; shmem) shmem=$x ;; esac; done 2>/dev/null < "$cg/memory.stat"
((file > shmem)) && ((mem -= file - shmem))
((mem < 0)) && mem=0
read -r pids 2>/dev/null < "$cg/pids.current"

title 账号
row 用户 "$B${v[name]}$R"
if [ -n "${v[expires]}" ]; then
  printf -v now '%(%s)T' -1
  left=$(((v[expires_at] - now) / 86400)) col=42
  ((left < 0)) && left=0
  ((left <= 7)) && col=220
  ((left <= 2)) && col=203
  row 到期 "${v[expires]}  ${C[$col]}剩 $left 天$R"
else row 到期 不限; fi
row 端口 "${v[port_from]}–${v[port_to]}"

[ -z "${v[ipv6]}" ] || row IPv6 "${v[ipv6]}"

title 用量
human "$mem"; bar 内存 "$mem" $((v[mem_mb] * 1048576)) "$H / ${v[mem_mb]}M"
read -r swap 2>/dev/null < "$cg/memory.swap.current"
((${swap:-0} >= 1048576)) && { human "$swap"; row 压缩 "$H（不常用的内存已压缩）"; }
human $((v[disk_kb] * 1024)); bar 磁盘 "${v[disk_kb]}" $((v[disk_mb] * 1024)) "$H / ${v[disk_mb]}M"
bar 进程 "$pids" "${v[tasks]}" "$pids / ${v[tasks]}"
human "${v[traffic]}"
if ((v[traffic_gb] > 0)); then bar 流量 "${v[traffic]}" $((v[traffic_gb] * 1073741824)) "$H / ${v[traffic_gb]}G 本月"
else row 流量 "本月已用 $H，不限量"; fi

title 提示
[ -z "${v[event]}" ] || row 注意 "${C[203]}${v[event]}$R"
[ -z "${v[panel]}" ] || row 面板 "${C[43]}${v[panel]}$R"
row 应用 "输入 ${B}3xui$R 一键安装或管理 3x-ui"
row 转发 "输入 ${B}zf$R 设置端口转发（realm）"
row 自启 "把启动命令写进 ~/autostart.sh"
row 命令 "输入 ${B}usage$R 可再次查看本页"
echo
