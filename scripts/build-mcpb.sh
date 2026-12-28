#!/usr/bin/env bash
# 构建 reins-mcp 的 MCPB 安装包(.mcpb)。
#
# MCPB(MCP Bundle)是一个 zip:manifest.json + 预编译的服务器。支持它的桌面客户端(如 Claude Desktop)
# 双击即可安装,不用手改 JSON 配置。它也是 Go 版 reins-mcp 进目录站点的入口——官方 MCP Registry
# (registryType: mcpb)和 Smithery 都只认挂在 GitHub Release 上的 .mcpb;官方 Registry 的包来源里
# 没有 Go 模块(规范见 github.com/modelcontextprotocol/registry 的 docs/reference/server-json)。
#
# 产物(都放在 <out-dir>):
#   reins-mcp-<ver>-x64.mcpb      win32-x64 / linux-x64 / darwin-x64 三份二进制
#   reins-mcp-<ver>-arm64.mcpb    win32-arm64 / linux-arm64 / darwin-arm64
#   reins-mcp-<ver>.sha256        上面两个包的 SHA256(官方 Registry 的 fileSha256 取自这里)
#   reins-mcp-<ver>.server.json   官方 Registry 的登记文件(发布命令见 docs/mcp.md)
# MCPB 的 platform_overrides 只区分操作系统、不区分 CPU 架构,所以架构要拆成两个包。
#
# 用法(仓库根目录;需要 Go、Node/npx):
#   scripts/build-mcpb.sh <version> <out-dir>           全量
#   scripts/build-mcpb.sh <version> <out-dir> --smoke   冒烟(CI 用,Linux):只打 x64 包,解包后用仓里的
#                                                    introspection 会话跑包里的 linux 二进制
# <version> 不带 v(与 ldflags 的 main.version 一致,如 5.0.1);tag 约定为 v<version>。
#
# 打包工具固定版本、不用 latest:发版产物不该取决于打包工具当天发布了什么。
# 打包工具打印的 shasum 不是 SHA-256——server.json 要的 fileSha256 在这里用 sha256sum 自己算。
set -euo pipefail

VERSION="${1:?usage: build-mcpb.sh <version> <out-dir> [--smoke]}"
OUT="${2:?usage: build-mcpb.sh <version> <out-dir> [--smoke]}"
MODE="${3:-full}"
MCPB_CLI="@anthropic-ai/mcpb@2.1.2"
REPO="V-T-V/reins"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

case "$VERSION" in
  ''|*[!0-9A-Za-z.-]*) echo "[ERROR] 版本号只能含字母数字和 . - : '$VERSION'" >&2; exit 2 ;;
esac

mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# 交叉编译一份 reins-mcp(纯静态;ldflags 与 goreleaser 的一致)
build_one() { # goos arch dest
  CGO_ENABLED=0 GOOS="$1" GOARCH="$2" go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$3" ./cmd/reins-mcp
}

# 组装一个架构的扩展目录:三份二进制 + 由模板生成的 manifest.json
# 包名与目录沿用 MCPB 生态的习惯写法 x64;Go 的架构名是 amd64
fill_ext() { # arch dir
  local arch="$1" dir="$2" os goos name goarch
  goarch="$arch"; [ "$arch" = x64 ] && goarch=amd64
  for os in win32 linux darwin; do
    goos="$os"; [ "$os" = win32 ] && goos=windows
    name="reins-mcp"; [ "$os" = win32 ] && name="reins-mcp.exe"
    mkdir -p "$dir/server/$os-$arch"
    build_one "$goos" "$goarch" "$dir/server/$os-$arch/$name"
  done
  # 替换文本只有版本号和架构名(上面已限定字符集),不含会破坏 s/// 的字符
  sed -e "s/__VERSION__/$VERSION/g" -e "s/__ARCH__/$arch/g" scripts/mcpb/manifest.template.json > "$dir/manifest.json"
}

# 打包工具的输出先收进日志,失败时再打出来(成功时保持安静)
mcpb() {
  local log="$WORK/mcpb.log"
  if ! npx -y "$MCPB_CLI" "$@" > "$log" 2>&1; then cat "$log" >&2; return 1; fi
}

# 官方 Registry 的登记文件里的一条包记录:identifier 是它在 Release 上的下载地址
pkg_entry() { # arch sha256
  cat <<EOF
    {
      "registryType": "mcpb",
      "identifier": "https://github.com/$REPO/releases/download/v$VERSION/reins-mcp-$VERSION-$1.mcpb",
      "fileSha256": "$2",
      "transport": { "type": "stdio" }
    }
EOF
}

# 官方 Registry 的登记文件:$1 是各架构包记录拼成的 JSON 片段(包之间用逗号隔开)
write_server_json() { # file packages-json
  cat > "$1" <<EOF
{
  "\$schema": "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json",
  "name": "io.github.V-T-V/reins-mcp",
  "title": "Reins",
  "description": "Operate real Windows/Linux machines from your AI client through a self-hosted Reins relay.",
  "version": "$VERSION",
  "websiteUrl": "https://v-t-v.github.io/reins/",
  "repository": {
    "url": "https://github.com/$REPO",
    "source": "github"
  },
  "packages": [
$2
  ]
}
EOF
}

# 冒烟只打 x64 一个包;全量打两个架构
ARCHES="x64 arm64"
[ "$MODE" = "--smoke" ] && ARCHES="x64"
echo "[mcpb] version=$VERSION mode=${MODE#--} arches=$(echo $ARCHES) out=$OUT"

for arch in $ARCHES; do
  EXT="$WORK/$arch"
  fill_ext "$arch" "$EXT"
  mcpb validate "$EXT/manifest.json"
  mcpb pack "$EXT" "$OUT/reins-mcp-$VERSION-$arch.mcpb"
  chmod 644 "$OUT/reins-mcp-$VERSION-$arch.mcpb"
done

# 校验和逐行拼:sha256sum 的输出格式随平台变(Git Bash 是二进制模式的「哈希 *文件名」,Linux 是两个空格),
# 这里统一成与 SHA256SUMS.txt 相同的「小写十六进制 + 两个空格 + 文件名」(纯 ASCII + LF)
: > "$OUT/reins-mcp-$VERSION.sha256"
ENTRIES=""
for arch in $ARCHES; do
  sha="$(sha256sum "$OUT/reins-mcp-$VERSION-$arch.mcpb" | cut -d' ' -f1)"
  printf '%s  %s\n' "$sha" "reins-mcp-$VERSION-$arch.mcpb" >> "$OUT/reins-mcp-$VERSION.sha256"
  ENTRIES="${ENTRIES:+$ENTRIES,$'\n'}$(pkg_entry "$arch" "$sha")"
done
write_server_json "$OUT/reins-mcp-$VERSION.server.json" "$ENTRIES"

if [ "$MODE" = "--smoke" ]; then
  # 解包后跑包里的 linux 二进制:确认打进包里的东西真能启动、能应答 introspection
  mcpb unpack "$OUT/reins-mcp-$VERSION-x64.mcpb" "$WORK/unpacked"
  ( cd "$WORK/unpacked/server/linux-x64" && timeout 60 ./reins-mcp < "$ROOT/e2e/mcp-image/introspect.jsonl" > "$WORK/out.jsonl" 2> "$WORK/err.log" )
  node "$ROOT/e2e/mcp-image/check.cjs" "$WORK/out.jsonl" "$WORK/err.log"
fi

echo "[mcpb] done:"
ls -l "$OUT" | sed 's/^/  /'
