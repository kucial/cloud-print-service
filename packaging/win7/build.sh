#!/usr/bin/env bash
# Builds Windows 7 / Server 2008 R2+ compatible cps-agent.exe and cps-agent-gui.exe
# using the go-legacy-win7 toolchain (Go 1.26 runtime patched to fall back from
# ProcessPrng to RtlGenRandom/BCryptGenRandom).
#
#   packaging/win7/build.sh [version]     default: git describe
#
# Output:
#   dist/cps-agent-<version>-windows-win7-amd64.zip
#
# Set GO_WIN7_BIN to an existing go-legacy-win7 `go` binary to skip downloading.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
version=${1:-$(git -C "$root" describe --tags --always --dirty 2>/dev/null | sed 's/^agent-//')}

GO_WIN7_VER="${GO_WIN7_VER:-1.26.11-1}"

resolve_go_win7() {
	if [[ -n "${GO_WIN7_BIN:-}" ]]; then
		echo "$GO_WIN7_BIN"
		return 0
	fi
	local os arch
	case "$(uname -s)" in
	Darwin) os=darwin ;;
	Linux)  os=linux ;;
	*) echo "unsupported host OS: $(uname -s)" >&2; return 1 ;;
	esac
	case "$(uname -m)" in
	arm64|aarch64) arch=arm64 ;;
	x86_64|amd64)  arch=amd64 ;;
	*) echo "unsupported host arch: $(uname -m)" >&2; return 1 ;;
	esac

	local cache_dir="${XDG_CACHE_HOME:-$HOME/.cache}/cps-go-win7/v${GO_WIN7_VER}-${os}_${arch}"
	local gobin="$cache_dir/go-legacy-win7/bin/go"
	if [[ ! -x "$gobin" ]]; then
		local url="https://github.com/thongtech/go-legacy-win7/releases/download/v${GO_WIN7_VER}/go-legacy-win7-${GO_WIN7_VER}.${os}_${arch}.tar.gz"
		echo "downloading go-legacy-win7 v${GO_WIN7_VER} (${os}_${arch})..." >&2
		mkdir -p "$cache_dir"
		curl -fSL "$url" | tar -xz -C "$cache_dir"
	fi
	echo "$gobin"
}

GO_BIN=$(resolve_go_win7)
GOROOT_WIN7=$(cd "$(dirname "$GO_BIN")/.." && pwd)

name="cps-agent-${version}-windows-win7-amd64"
stage="$root/dist/$name"
rm -rf "$stage" "$root/dist/${name}.zip"
mkdir -p "$stage"

GOROOT="$GOROOT_WIN7" GOTOOLCHAIN=local GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
	"$GO_BIN" build -C "$root" -trimpath \
	-ldflags="-s -w -X main.version=${version}" \
	-o "$stage/cps-agent.exe" ./agent/cmd/cps-agent

GOROOT="$GOROOT_WIN7" GOTOOLCHAIN=local GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
	"$GO_BIN" build -C "$root" -trimpath -tags gui \
	-ldflags="-H=windowsgui -s -w -X main.version=${version}" \
	-o "$stage/cps-agent-gui.exe" ./agent/cmd/cps-agent

cat > "$stage/README.txt" <<EOF
cps-agent ${version} (windows/amd64 — Windows 7 SP1 / Server 2008 R2 / Windows 8 / 10 / 11)

Desktop (no command line):
  Double-click cps-agent-gui.exe, enter the server address and one-time token in the page
  that opens. Right-click the tray icon for Start at login. Use either this or the service
  below, not both.

Windows Service (elevated Administrator prompt):
  1. On the server:  cpsctl agent enroll --site <site> --id <pc-name>
  2. On this PC:
       set CPS_AGENT_SERVER=http://<server>:8080
       cps-agent.exe -enroll <token> -site <site> -install
     Config: %ProgramData%\cps-agent\agent.json
     Log:    %ProgramData%\cps-agent\agent.log
  3. Remove:         cps-agent.exe -uninstall
EOF

(cd "$root/dist" && zip -qr "${name}.zip" "$name")
rm -rf "$stage"
echo "built dist/${name}.zip"
