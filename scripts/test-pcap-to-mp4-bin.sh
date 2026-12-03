#!/usr/bin/env bash
# Test cách scripts/pcap-to-mp4.sh chọn pcap-video-extract. Không cần Go, pcap hay ffmpeg: dùng binary
# giả (in tên và tham số) và lệnh go giả (ghi log, tạo binary giả ở -o).
#   - Trong mã nguồn (có go.mod): go build như cũ, kể cả khi có binary cũ nằm sẵn; --bin luôn được ưu tiên.
#   - Trên server (chỉ có binary + scripts, không go.mod): dùng bản build sẵn cạnh script, rồi ở thư mục
#     gốc, rồi trong PATH; không có thì báo lỗi kèm lệnh build; có mà chưa chmod +x thì báo.
# Chạy: bash scripts/test-pcap-to-mp4-bin.sh
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
SUT="$SCRIPT_DIR/pcap-to-mp4.sh"
if command -v pcap-video-extract > /dev/null; then
  echo "pcap-video-extract có trong PATH ($(command -v pcap-video-extract)): bỏ khỏi PATH rồi chạy lại" >&2
  exit 2
fi
WORK=$(mktemp -d "${TMPDIR:-/tmp}/pcap-to-mp4-bin-test.XXXXXX")
trap 'rm -rf "$WORK"' EXIT
FAILS=0

stub() { # stub FILE NAME: binary giả in "STUB:NAME <tham số>"
  printf '#!/bin/sh\necho "STUB:%s $*"\n' "$2" > "$1"
  chmod +x "$1"
}

mkdir -p "$WORK/fakego"
cat > "$WORK/fakego/go" <<'EOF'
#!/bin/sh
echo "go $*" >> "$GO_LOG"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = -o ]; then out=$2; shift; fi
  shift
done
printf '#!/bin/sh\necho "STUB:built $*"\n' > "$out"
chmod +x "$out"
EOF
chmod +x "$WORK/fakego/go"

# setup NAME [gomod]: CASE/rtpgw/scripts/pcap-to-mp4.sh (bản đang test), go.mod nếu là mã nguồn.
setup() {
  CASE="$WORK/$1"
  mkdir -p "$CASE/rtpgw/scripts" "$CASE/pathbin"
  CASE=$(cd "$CASE" && pwd) ROOT=$(cd "$CASE/rtpgw" && pwd)
  cp "$SUT" "$ROOT/scripts/pcap-to-mp4.sh"
  if [[ ${2:-} == gomod ]]; then echo "module example" > "$ROOT/go.mod"; fi
  : > "$CASE/ingress.pcap"
  GO_LOG="$CASE/go.log"
  : > "$GO_LOG"
}

# check NAME WANT_RC WANT_STDOUT STDERR_PATTERNS WANT_GO ARGS...
#   STDERR_PATTERNS: các chuỗi cách nhau bởi '|'; "x" = stderr phải chứa x, "!x" = không được chứa x.
#   WANT_GO: yes/no — lệnh go build có được gọi không.
check() {
  local name=$1 want_rc=$2 want_out=$3 want_err=$4 want_go=$5
  shift 5
  local rc=0 out err why="" go_called=no pat pats=()
  out=$(cd "$CASE" && GO_LOG="$GO_LOG" PATH="$CASE/pathbin:$WORK/fakego:$PATH" \
    bash rtpgw/scripts/pcap-to-mp4.sh "$@" 2> "$CASE/stderr") || rc=$?
  err=$(cat "$CASE/stderr")
  [[ $rc == "$want_rc" ]] || why+=" rc=$rc (want $want_rc);"
  [[ $out == "$want_out" ]] || why+=" stdout='$out' (want '$want_out');"
  if [[ -n $want_err ]]; then IFS='|' read -ra pats <<< "$want_err"; fi
  for pat in "${pats[@]}"; do
    if [[ $pat == '!'* ]]; then
      [[ $err != *"${pat#!}"* ]] || why+=" stderr has '${pat#!}';"
    else
      [[ $err == *"$pat"* ]] || why+=" stderr lacks '$pat';"
    fi
  done
  if [[ -s $GO_LOG ]]; then go_called=yes; fi
  [[ $go_called == "$want_go" ]] || why+=" go build called=$go_called (want $want_go);"
  if [[ -z $why ]]; then
    echo "PASS $name"
  else
    echo "FAIL $name:$why"
    sed 's/^/  stderr: /' "$CASE/stderr"
    FAILS=$((FAILS + 1))
  fi
}

LIST="--list --split-gap 2s ingress.pcap"

setup src_builds gomod
stub "$ROOT/pcap-video-extract" stale
check "mã nguồn: go build, bỏ qua binary cũ trong thư mục gốc" 0 "STUB:built $LIST" "!using prebuilt" yes \
  --list ingress.pcap

setup src_bin_flag gomod
stub "$CASE/my-extract" flag
check "mã nguồn: --bin được ưu tiên, không go build" 0 "STUB:flag $LIST" "!using prebuilt" no \
  --bin "$CASE/my-extract" --list ingress.pcap

setup server_script
stub "$ROOT/scripts/pcap-video-extract" scripts
stub "$ROOT/pcap-video-extract" root
stub "$CASE/pathbin/pcap-video-extract" path
check "server: binary cạnh script được chọn trước" 0 "STUB:scripts $LIST" \
  "using prebuilt $ROOT/scripts/pcap-video-extract" no --list ingress.pcap

setup server_root
stub "$ROOT/pcap-video-extract" root
stub "$CASE/pathbin/pcap-video-extract" path
check "server: binary ở thư mục gốc trước PATH; thông báo chỉ ở stderr" 0 "STUB:root $LIST" \
  "using prebuilt $ROOT/pcap-video-extract" no --list ingress.pcap

setup server_path
stub "$CASE/pathbin/pcap-video-extract" path
check "server: binary trong PATH" 0 "STUB:path $LIST" "using prebuilt $CASE/pathbin/pcap-video-extract" no \
  --list ingress.pcap

setup server_none
check "server: không có binary → báo lỗi kèm lệnh build" 1 "" \
  "no go.mod|CGO_ENABLED=0 GOOS=linux|go build|--bin|!using prebuilt" no --list ingress.pcap

setup server_noexec
printf 'not a program\n' > "$ROOT/pcap-video-extract"
chmod -x "$ROOT/pcap-video-extract"
stub "$CASE/pathbin/pcap-video-extract" path
check "server: binary chưa chmod +x → báo lỗi, không lấy bản khác" 1 "" \
  "chmod +x $ROOT/pcap-video-extract|!using prebuilt" no --list ingress.pcap

setup server_bin_flag
stub "$ROOT/pcap-video-extract" root
stub "$CASE/my-extract" flag
check "server: --bin được ưu tiên hơn binary build sẵn" 0 "STUB:flag $LIST" "!using prebuilt" no \
  --bin "$CASE/my-extract" --list ingress.pcap

if (( FAILS )); then
  echo "$FAILS case(s) FAILED"
  exit 1
fi
echo "ALL PASS"
