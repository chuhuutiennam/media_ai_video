#!/usr/bin/env bash
# Trích một luồng video H264 (MF → gateway) từ pcap do gateway ghi (pcap.enabled) và đóng thành MP4
# không mã hoá lại (ffmpeg -c copy), kèm report.json, để kiểm tra video MF gửi sang có đúng không.
# Hướng dẫn: docs/video-testing.md, mục "Kiểm tra đầu vào video MF từ pcap".
set -euo pipefail

usage() {
  cat <<'HELP'
Usage:
  scripts/pcap-to-mp4.sh --list [--json] [--split-gap 2s] FILE...
  scripts/pcap-to-mp4.sh (--stream N | --port P [--at TIME]) [--out DIR] [--split-gap 2s] FILE...

FILE              ingress-*.pcap do gateway ghi; các file bị chia nhỏ được nối theo thời gian
  --list          Liệt kê các luồng RTP (mỗi cuộc gọi một dòng) rồi thoát
  --json          Với --list: in JSON
  --stream N      Chọn luồng theo IDX của --list
  --port P        Chọn theo cổng đích (tcore_video_rtp_port gateway trả trong ANSWER)
  --at TIME       Với --port khi cổng có nhiều cuộc gọi: dán trường ts của log gateway (RFC3339),
                  hoặc HH:MM:SS theo múi giờ máy chạy script (đổi bằng TZ=..., ví dụ TZ=Asia/Ho_Chi_Minh)
  --split-gap D   Khoảng lặng tách hai cuộc gọi trên cùng flow (mặc định 2s; 0 = không tách)
  --out DIR       Thư mục kết quả (mặc định ${TMPDIR:-/tmp}/pcap-to-mp4-<thời gian>)
  --bin FILE      Dùng pcap-video-extract đã build sẵn thay vì go build
Không có --bin: trong mã nguồn (có go.mod) thì go build; trên server (không có go.mod) thì dùng
pcap-video-extract build sẵn đặt cạnh script, ở thư mục cha của scripts/, hoặc trong PATH.
Kết quả: DIR/stream.h264, DIR/output.mp4, DIR/report.json (mục "mp4": ffprobe, số dòng lỗi giải mã).
Cần: Go (trong mã nguồn, khi không có --bin), ffmpeg, ffprobe, python3.
HELP
}

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
LIST=0 OUT="" BIN="" SPLIT=2s
TOOL_ARGS=() FILES=()
while (( $# )); do
  case "$1" in
    --list) LIST=1 ;;
    --json) TOOL_ARGS+=(--json) ;;
    --stream|--port|--at|--split-gap|--out|--bin)
      [[ $# -ge 2 ]] || { echo "$1 needs a value" >&2; exit 2; }
      case "$1" in
        --split-gap) SPLIT=$2 ;;
        --out) OUT=$2 ;;
        --bin) BIN=$2 ;;
        *) TOOL_ARGS+=("$1" "$2") ;;
      esac
      shift ;;
    -h|--help) usage; exit 0 ;;
    -*) echo "unknown option: $1" >&2; usage >&2; exit 2 ;;
    *) FILES+=("$1") ;;
  esac
  shift
done
(( ${#FILES[@]} )) || { usage >&2; exit 2; }

if [[ -z "$BIN" && -f "$ROOT/go.mod" ]]; then
  # Trong mã nguồn: build từ mã hiện tại (không dùng binary build sẵn có thể đã cũ).
  command -v go > /dev/null || { echo "go not found: install Go or pass --bin" >&2; exit 1; }
  BIN="${TMPDIR:-/tmp}/pcap-video-extract-$$"
  trap 'rm -f "$BIN"' EXIT
  (cd "$ROOT" && CGO_ENABLED=0 go build -o "$BIN" ./cmd/pcap-video-extract)
elif [[ -z "$BIN" ]]; then
  # Không có mã nguồn (server chỉ có binary gateway + scripts): dùng pcap-video-extract build sẵn.
  for candidate in "$SCRIPT_DIR/pcap-video-extract" "$ROOT/pcap-video-extract" \
      "$(command -v pcap-video-extract || true)"; do
    [[ -n "$candidate" && -f "$candidate" ]] || continue
    [[ -x "$candidate" ]] || { echo "$candidate is not executable: chmod +x $candidate" >&2; exit 1; }
    BIN=$candidate
    break
  done
  if [[ -z "$BIN" ]]; then
    cat >&2 <<EOF
no go.mod in $ROOT (not a source checkout) and no prebuilt pcap-video-extract found
(looked in $SCRIPT_DIR, $ROOT, PATH). Build it where the source is:
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o pcap-video-extract ./cmd/pcap-video-extract
then copy it to $ROOT and chmod +x it, or pass --bin FILE.
EOF
    exit 1
  fi
  echo "using prebuilt $BIN" >&2
fi

if (( LIST )); then
  "$BIN" --list --split-gap "$SPLIT" "${TOOL_ARGS[@]}" "${FILES[@]}"
  exit 0
fi

for tool in ffmpeg ffprobe python3; do
  command -v "$tool" > /dev/null || { echo "$tool is required" >&2; exit 1; }
done
OUT=${OUT:-${TMPDIR:-/tmp}/pcap-to-mp4-$(date +%Y%m%d-%H%M%S)}
"$BIN" "${TOOL_ARGS[@]}" --split-gap "$SPLIT" --out "$OUT" "${FILES[@]}"
OUT=$(cd "$OUT" && pwd) # đường dẫn tuyệt đối trong report.json và các dòng in ra

H264="$OUT/stream.h264" MP4="$OUT/output.mp4" REPORT="$OUT/report.json"
[[ -s "$H264" ]] || { echo "stream.h264 rỗng: không có frame nào để đóng MP4, xem $REPORT" >&2; exit 1; }
# Raw H264 không mang thời gian: MP4 dùng fps đo từ RTP timestamp (report: timing.fps); nhịp thật
# của từng frame, kể cả các khoảng hở, nằm trong report.json (timing.gaps).
FPS=$(python3 -c 'import json, sys; t = json.load(open(sys.argv[1]))["timing"]; print(t["fps"] if t["fps"] > 0 else 15)' "$REPORT")
if ! ffmpeg -hide_banner -loglevel error -nostdin -y -fflags +genpts -f h264 -framerate "$FPS" -i "$H264" \
    -c copy -movflags +faststart "$MP4"; then
  echo "ffmpeg không đóng được MP4 từ $H264; xem notes trong $REPORT" >&2
  exit 1
fi
ffprobe -v error -select_streams v:0 -count_frames \
  -show_entries stream=codec_name,profile,level,width,height,pix_fmt,nb_read_frames -of json "$MP4" > "$OUT/ffprobe.json"
ffmpeg -hide_banner -nostdin -v error -i "$MP4" -f null - 2> "$OUT/decode-errors.log" || true

python3 - "$REPORT" "$OUT/ffprobe.json" "$OUT/decode-errors.log" "$MP4" "$FPS" <<'PY'
import json
import sys

report_path, probe_path, errors_path, mp4, fps = sys.argv[1:]
with open(report_path, encoding='utf-8') as f:
    report = json.load(f)
with open(probe_path, encoding='utf-8') as f:
    streams = json.load(f).get('streams', [])
probe = streams[0] if streams else {}
with open(errors_path, encoding='utf-8', errors='replace') as f:
    errors = [line for line in f.read().splitlines() if line.strip()]
report['mp4'] = {'file': mp4, 'fps_used': float(fps), 'ffprobe': probe,
                 'decode_error_lines': len(errors), 'decode_errors_log': errors_path}
with open(report_path, 'w', encoding='utf-8') as f:
    json.dump(report, f, indent=2, ensure_ascii=False)
    f.write('\n')
print(f"MP4: {mp4}")
print(f"  {probe.get('codec_name')} {probe.get('profile')} level {probe.get('level')}, "
      f"{probe.get('width')}x{probe.get('height')}, giải mã được {probe.get('nb_read_frames')} frame "
      f"(stream.h264 có {report['h264']['frames']} frame), fps khi đóng gói {fps}")
print(f"  lỗi giải mã: {len(errors)} dòng" + (f", xem {errors_path}" if errors else ""))
PY
