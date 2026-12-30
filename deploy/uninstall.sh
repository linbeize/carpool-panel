#!/bin/bash
# 移除本机的主控和 / 或车辆部分。车友账号必须先在面板里删除。
set -euo pipefail
units=/etc/systemd/system
if getent passwd | awk -F: '$3>=20000 && $3<=29999 && $5=="carpool"{f=1} END{exit !f}'; then
  echo "还有车友账号，请先在面板里删除"; exit 1
fi
rm -f /usr/local/sbin/carpool-uninstall
if [ -f $units/carpool-master.service ]; then
  systemctl disable --now carpool-cert.timer 2>/dev/null || true
  systemctl disable --now carpool-master || true
  rm -rf $units/carpool-cert.{service,timer} $units/carpool-master.service /usr/local/sbin/carpool-lego /var/lib/carpool-cert /var/lib/carpool-master /usr/local/share/carpool /usr/local/sbin/carpool-3xui-sync
  userdel carpool-master 2>/dev/null || true
fi
if [ -f $units/carpool-helper.service ]; then # 只有车辆才改过整机设置
  systemctl disable --now carpool-helper || true
  nft delete table inet carpool 2>/dev/null || true
  quotaoff -u / 2>/dev/null || true
  mount -o remount,usrjquota= / || true
  rm -f /aquota.user
  mount -o remount,hidepid=off,gid=0 /proc
  for d in $(zramctl -no NAME,MOUNTPOINT 2>/dev/null | awk '$2=="[SWAP]"{print $1}'); do
    [ "$(blkid -s LABEL -o value "$d")" = carpool ] && swapoff "$d" && zramctl -r "$d"
  done
  sysctl -qw vm.page-cluster=3 vm.swappiness=60 vm.oom_dump_tasks=1 kernel.printk="7 4 1 7"
  sysctl -qw kernel.unprivileged_userns_clone=1
  rm -f $units/user.slice.d/50-carpool.conf $units/user-0.slice.d/50-carpool.conf
  rmdir $units/user.slice.d $units/user-0.slice.d 2>/dev/null || true
  rm -rf /run/systemd/system.control/user.slice.d $units/carpool-helper.service
  rm -rf /usr/local/lib/carpool
  rm -f /usr/local/bin/3xui /usr/local/bin/zf /usr/local/bin/usage /etc/profile.d/zz-carpool.sh
  rm -rf /var/lib/carpool /run/carpool
fi
rm -f /usr/local/sbin/carpool
rm -rf /etc/carpool
systemctl daemon-reload
echo "已卸载（quota、nftables 软件包保留）"
