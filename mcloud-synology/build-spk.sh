#!/usr/bin/env bash
# 构建 mcloud-sync 的 Synology DSM 7 套件（.spk）
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
VERSION="$(awk -F'"' '/^version=/{print $2}' "$ROOT/spk/INFO")"
OUT="${ROOT}/dist"
STAGE="${ROOT}/.stage"

rm -rf "$STAGE" "$OUT"
mkdir -p "$STAGE/target/bin" "$STAGE/target/etc" "$STAGE/target/ui" "$OUT"

echo "==> 编译静态二进制 (linux/amd64)"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
  go build -trimpath -ldflags "-s -w" \
  -o "$STAGE/target/bin/mcloud-syncd" ./cmd/mcloud-syncd

cp "$ROOT/spk/etc/config.example.json" "$STAGE/target/etc/"

# 主菜单入口：ui/config + 图标 + 跳转页（DSM 会把 target/ui 软链到 webman/3rdparty）
cp -a "$ROOT/spk/ui/." "$STAGE/target/ui/"


echo "==> 打包 package.tgz"
( cd "$STAGE/target" && tar -czf "$STAGE/package.tgz" --owner=0 --group=0 bin etc ui )

echo "==> 修正脚本权限（防止编辑器把 postinst 写成 644 导致装完起不来）"
chmod +x "$ROOT"/spk/scripts/* 2>/dev/null || true

echo "==> 组装 spk"
cp -a "$ROOT/spk/INFO" "$ROOT/spk/PACKAGE_ICON.PNG" "$ROOT/spk/PACKAGE_ICON_256.PNG" \
      "$ROOT/spk/scripts" "$ROOT/spk/conf" "$ROOT/spk/WIZARD_UIFILES" "$STAGE/"
[ -f "$ROOT/spk/PACKAGE_ICON_72.PNG" ] && cp "$ROOT/spk/PACKAGE_ICON_72.PNG" "$STAGE/"

SPK="${OUT}/mcloud-sync_${VERSION}_x86_64.spk"
( cd "$STAGE" && tar -cf "$SPK" \
    INFO package.tgz \
    PACKAGE_ICON.PNG PACKAGE_ICON_256.PNG \
    scripts conf WIZARD_UIFILES )

echo "==> 完成: $SPK"
ls -lh "$SPK"
