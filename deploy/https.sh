#!/bin/bash
# 由 install.sh --https 调用：申请证书并把面板开放到公网 443。
# 不向证书机构提供邮箱。使用即表示接受 Let's Encrypt 服务条款。
set -euo pipefail
cd "$(dirname "$0")"
domain=${1:?域名}
[[ $domain =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])$ && $domain == *[a-z]* && $domain == *.* ]] || { echo "证书需要域名，$domain 不是"; exit 1; }
if ss -Htlnp '( sport = :443 or sport = :80 )' | grep -v '"carpool"' | grep .; then echo "80 或 443 已被占用"; exit 1; fi
if [ ! -x /usr/local/sbin/carpool-lego ]; then
  ver=5.10.3
  case $(uname -m) in
    x86_64) arch=amd64 sum=7cc659e72831edb002a772269b8c23eddb258f620ab2b3406bda52ea3223aa24 ;;
    aarch64) arch=arm64 sum=0332bfe7917da3799c1d0e0cba9e4720bdcb757cd7bd2d25495580079be42999 ;;
  esac
  echo "下载证书工具 lego $ver ..."
  if command -v curl >/dev/null; then get=(curl -fsSL -m 180 -o); else get=(wget -q -T 60 -O); fi
  # 下载到安装包的临时目录，安装结束后随之清理
  "${get[@]}" lego.tgz "https://github.com/go-acme/lego/releases/download/v$ver/lego_v${ver}_linux_$arch.tar.gz" || { echo "下载失败"; exit 1; }
  echo "$sum  lego.tgz" | sha256sum -c --quiet || { echo "校验值不符，已停止"; exit 1; }
  tar --no-same-owner -xzf lego.tgz lego
  install -m 0755 lego /usr/local/sbin/carpool-lego
fi
install -d -m 0750 -g carpool-master /etc/carpool/tls
cat > /etc/systemd/system/carpool-cert.service <<U
[Unit]
Description=Carpool panel certificate renewal
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
Environment=GOMEMLIMIT=48MiB
StateDirectory=carpool-cert
StateDirectoryMode=0700
ExecStart=/usr/local/sbin/carpool-lego run --accept-tos --path /var/lib/carpool-cert --account-id carpool --domains $domain --http
ExecStart=/bin/sh -ec 'cd /var/lib/carpool-cert/certificates; cmp -s $domain.crt /etc/carpool/tls/cert.pem && exit 0; install -m 0640 -g carpool-master $domain.key /etc/carpool/tls/key.pem.new && mv /etc/carpool/tls/key.pem.new /etc/carpool/tls/key.pem; install -m 0640 -g carpool-master $domain.crt /etc/carpool/tls/cert.pem.new && mv /etc/carpool/tls/cert.pem.new /etc/carpool/tls/cert.pem'
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
ReadWritePaths=/etc/carpool/tls
MemoryMax=128M
U
cat > /etc/systemd/system/carpool-cert.timer <<'U'
[Unit]
Description=Check carpool panel certificate twice a day

[Timer]
OnCalendar=*-*-* 04,16:17:00
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
U
systemctl daemon-reload
echo "申请证书 ..."
systemctl start carpool-cert.service || { journalctl -u carpool-cert -n 20 --no-pager -o cat; exit 1; }
/usr/local/sbin/carpool set "panel_url=https://$domain" trust_proxy=false listen=:443 tls_cert=/etc/carpool/tls/cert.pem tls_key=/etc/carpool/tls/key.pem
systemctl enable -q --now carpool-cert.timer
systemctl restart carpool-master
