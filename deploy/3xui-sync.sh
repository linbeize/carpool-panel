#!/bin/bash
# 在主控上运行：从来源取 3x-ui 安装包，供车友一键安装。用法: carpool-3xui-sync [来源网址]
set -euo pipefail
src=${1:-http://3x.linbei.de} dir=/usr/local/share/carpool/3xui
[ "$(id -u)" = 0 ] || { echo "需要 root"; exit 1; }
install -d -m 0755 "$dir"
t=$(mktemp -d "$dir/.new.XXXXXX")
trap 'rm -rf -- "${t:?}"' EXIT
for a in amd64 arm64; do
  f=x-ui-linux-$a.tar.gz
  echo "下载 $src/$f"
  curl -fsSL -m 600 -o "$t/$f" "$src/$f"
  l=$(tar -tzf "$t/$f")
  grep -qx x-ui/x-ui <<<"$l" && grep -qx "x-ui/bin/xray-linux-$a" <<<"$l" || { echo "$f 内容不对，没有更新"; exit 1; }
  [ ! -f "$dir/$f" ] || echo "  旧 $(sha256sum < "$dir/$f")"
  echo "  新 $(sha256sum < "$t/$f")"
done
chmod 0644 "$t"/*.gz
mv "$t"/*.gz "$dir/"
echo "已更新"
