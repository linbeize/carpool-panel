#!/bin/bash
# 测试、编译两种架构，并打包成单个自解压安装文件。中间文件在 dist/stage，每次覆盖。
set -euo pipefail
cd "$(dirname "$0")"
go vet ./... && go test ./...
mkdir -p dist/stage
ver=$(date +%Y%m%d.%H%M)
files=(install.sh https.sh uninstall.sh usage.sh app.sh 3xui.sh 3xui-sync.sh zf.sh profile.sh logo.txt carpool-helper.service carpool-master.service)
for f in "${files[@]}"; do cp "deploy/$f" dist/stage/; done
for a in amd64 arm64; do CGO_ENABLED=0 GOARCH=$a go build -trimpath -ldflags "-s -w -X main.version=$ver" -o dist/stage/carpool-$a .; done
# realm 用官方静态版，固定版本和校验值，下载一次后放在 dist/cache
realm=v2.9.6
mkdir -p dist/cache
while read -r a t sum; do
  f=dist/cache/realm-$realm-$a.tar.gz
  [ -f "$f" ] || { curl -fsSL -m 120 -o "$f.tmp" "https://github.com/zhboner/realm/releases/download/$realm/realm-$t-unknown-linux-musl.tar.gz" && mv "$f.tmp" "$f"; }
  echo "$sum  $f" | sha256sum -c --quiet
  tar -xzOf "$f" realm > dist/stage/realm-$a
done <<'R'
amd64 x86_64 b1cc335547bea8bb2a88178bef12ec7f2363e36200e7ea1d4e1e67627929bf65
arm64 aarch64 f4c0318dd86854da483dcb7645b4f39cae2cc3f91c688fef969d53220b949488
R
{
  cat <<'H'
#!/bin/bash
# 拼车面板安装包。用法: bash carpool-setup.sh [--help]
set -euo pipefail
t=$(mktemp -d /root/.carpool-setup.XXXXXX) || { echo "需要 root"; exit 1; }
trap 'rm -rf -- "${t:?}"' EXIT
sed '1,/^__DATA__$/d' "$0" | tar -C "$t" --no-same-owner -xz
rc=0; CARPOOL_SETUP=$(readlink -f "$0") bash "$t/install.sh" "$@" || rc=$?
exit $rc
__DATA__
H
  tar -C dist/stage --owner=0 --group=0 -cz "${files[@]}" carpool-amd64 carpool-arm64 realm-amd64 realm-arm64
} > dist/carpool-setup.sh
ls -lh dist/carpool-setup.sh
