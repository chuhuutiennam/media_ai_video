# Giải pháp: nhận video MF gửi RTP timestamp 0, không marker (`video.rtp_compat`)

Trạng thái: **đã code + test** (2026-12-03), chưa commit. Liên quan:
[giai-phap-video-rtp-ingest.md](giai-phap-video-rtp-ingest.md) (jitter, số liệu mất gói),
[video-testing.md](video-testing.md) (pcap-video-extract, mock sender).

## 1. Hiện trạng: MF thật không theo RFC 6184

Trace gateway ghi trên server 2026-12-03 15:25 (`ingress-20261203-152510-0001.pcap`, MF → gateway,
8 luồng video cổng 20000–20014, 2 luồng mỗi cuộc gọi):

- PT 96, seq liên tục (0 mất, 0 đảo, 0 trùng); slice luôn là FU-A, 1 slice mỗi frame.
- SPS Baseline 480×640, `pic_order_cnt_type` 2, VUI không có `timing_info`.
- **RTP timestamp luôn 0, không gói nào bật marker.**
- Khoảng cách frame theo giờ nhận gói không đều: luồng 20008 có 92 khoảng 60–65 ms, 124 khoảng > 80 ms,
  66 khoảng < 40 ms (gửi dồn); trung bình 67.2 ms (14.9 fps).

RFC 6184 dùng marker (gói cuối access unit) và RTP timestamp (đổi mỗi frame) để tách frame. Thiếu cả
hai, gateway cũ không ra frame nào.

## 2. Lỗi đã tái hiện (trước khi sửa)

| # | Lỗi | Tái hiện |
| --- | --- | --- |
| F1 | Parser chỉ đóng access unit khi có marker hoặc RTP timestamp đổi → 0 frame, AI không nhận gì, không log lỗi | `TestDecoder_MFZeroTimestampNoMarker` (x264 45 AU: 0 frame), `TestDecoder_MFTraceReplay` (8 luồng trace: 0 frame); E2E: 1192 gói vào, `frames_total` 0 |
| F2 | `timestamp_ms` theo RTP luôn 0 → lấy mẫu `infer_fps` / gesture chỉ cho frame đầu qua | `TestVideoPipeline_ZeroRTPTimestampSampling`: 1 frame |
| F3 | Lấy mẫu đòi mỗi mẫu cách mẫu trước ≥ 1/fps: segmentation so 66.67 ms với timestamp ms nguyên (nguồn 15 fps ra 10 fps); cả ba nhánh (segmentation, nguồn AI Engine, gesture) bỏ frame thứ hai của cặp MF gửi dồn | `TestSamplingKeepsSourceRateUpToFPS` (15 fps): segmentation 30/45, 30/90 với nguồn 30 fps; cặp kiểu MF 23/46 ở cả ba nhánh |
| F4 | Report `pcap-video-extract` chỉ ghi "1 frame hỏng", fps 0, không nói nguyên nhân | `TestReportExplainsConstantTimestampWithoutMarker` |
| F5 | `rtpcapture.H264Streams` đòi gói marker → `mock-video-rtp-sender --inspect/--pcap-stream` không thấy luồng MF, E2E không phát lại được trace | `TestH264StreamsAcceptsStreamWithoutMarker`, `TestCaptureWithoutMarkerIsReplayed` |

## 3. Quyết định đã chốt

| # | Quyết định |
| --- | --- |
| 1 | Decoder đóng access unit khi **slice đầu của frame sau** tới (trễ thêm ~1 frame), chỉ khi luồng **chưa từng gửi gói marker**. |
| 2 | `timestamp_ms` theo **giờ nhận gói** khi RTP timestamp của frame không tăng. Biết trước: MF gửi dồn nên segmentation `infer_fps` 15 ra ~8.4 fps, gesture 30 fps ra ~11.5 fps (trước F3, xem #6). |
| 3 | Cả hai có công tắc `video.rtp_compat.*`, mặc định bật; luồng chuẩn (có marker, timestamp tăng) không bị ảnh hưởng. |
| 4 | Làm kèm F4 (note trong report) và F5 (công cụ đọc pcap, mock sender). |
| 5 | Lượt đầu **không** làm F3; làm riêng sau (#6). |
| 6 | (2026-12-03) F3: lấy mẫu cả ba nhánh theo **tốc độ trung bình** (token bucket), bù tối đa `video.sample_burst` frame (mặc định 2) khi nguồn gửi dồn, chịu sai số 1 ms của timestamp ms nguyên (§4.5). Đổi lại AI có lúc nhận 2 frame cách nhau ~1 ms, và tải AI segmentation tăng: `infer_fps` 15 thực ra 15 fps (trước 10 fps với nguồn chuẩn, ~8.4 fps với MF). |

## 4. Thiết kế

### 4.1 Cấu hình

```yaml
video:
  rtp_compat:
    infer_frame_boundary: true   # luồng chưa có gói marker: đóng frame khi slice đầu frame sau tới
    arrival_timestamp: true      # RTP timestamp không tăng: timestamp_ms theo giờ nhận gói
    merge_parameter_sets: true   # (2026-12-08, §7) frame chỉ có SPS/PPS ghép vào frame sau
```

Có trong 6 file `config/gateway-*video*.yaml` (giải thích đủ ở `gateway-video-ims.yaml`, file server dùng).
Configmap `../deploy/media-ai-config.yaml` không có mục `video` nên dùng mặc định (bật). Không có biến môi
trường cho hai khoá này. Log khởi động `video pipeline enabled` in `rtp_compat_infer_frame_boundary`,
`rtp_compat_arrival_timestamp`. Đường đi: `config.VideoRTPCompatSection` → `coordinator.Config`
(`VideoDisableFrameBoundaryInference`, `VideoDisableArrivalTimestamps`) → `pipeline.VideoSessionConfig`
→ `video.Config.DisableAUBoundaryInference` → C `disable_au_boundary_inference`.

### 4.2 Decoder (`internal/codec/video/h264_rtp_parser.cpp`)

- Slice type 1/2/5 có `first_mb_in_slice` = 0 (bit đầu sau header NAL là 1) tới sau một slice của access
  unit hiện tại thì đóng access unit đó; slice có `first_mb` ≠ 0 (slice sau của cùng picture) không đóng.
- NAL 6–9, 13–18 (SEI, SPS, PPS, AUD…) tới sau slice được giữ chờ: slice kế tiếp quyết định chúng thuộc
  access unit nào (SPS/PPS hợp lệ giữa hai slice của cùng picture). SPS/PPS vẫn được cache ngay. Hàng chờ
  giới hạn bởi `max_access_unit_size`; tràn thì access unit hỏng, chờ IDR.
- Tắt suy ra từ gói marker hợp lệ đầu tiên của luồng (gói payload không hỗ trợ có marker không tính).
- Metric `media_ai_video_decoder_inferred_frame_boundaries_total`; lần đầu mỗi session log INFO
  `pipeline: video: nguồn RTP không bật marker cuối frame, decoder tự đóng frame theo slice header`.

### 4.3 `timestamp_ms` (`sessionVideoPipeline.mediaTimestamp`)

- Bình thường theo RTP timestamp. Frame có timestamp theo RTP không tăng so với frame trước thì session
  **chuyển hẳn** sang giờ nhận gói (log INFO một lần `pipeline: video: RTP timestamp không tăng,
  timestamp_ms lấy theo giờ nhận gói`).
- Mốc chốt lúc chuyển: `ts = max(giờ nhận gói + offset, ts frame trước + 1)`, với `offset` = ts frame
  trước − giờ nhận gói frame trước. Timeline nối tiếp dù RTP trước đó lệch giờ thực; luôn tăng ít nhất
  1 ms (MF gửi dồn nhiều frame trong cùng ms, MediaPipe đòi timestamp tăng).
- Giờ nhận gói là giờ listener nhận gói làm decoder ra frame; khi decoder tự đóng frame đó là gói đầu
  của frame sau, nên khoảng cách giữa các frame vẫn đúng.

### 4.4 Công cụ

- `rtpcapture.StartsPicture(payload)`: gói đơn / mảnh FU-A đầu / STAP-A chứa slice `first_mb` = 0.
  `Stream.Pictures` (JSON `pictures`, sau 8 khoá `--inspect` cũ) đếm các gói đó, không tính gói trùng;
  luồng không có SPS và PPS luôn 0 (gói DTMF phím 1/2/5 trông như slice đầu picture).
  `H264Streams` nhận luồng có SPS, PPS và (`frames` > 0 hoặc `pictures` > 0).
- Chỉ số `--pcap-stream` / `--inspect` vì vậy tính cả luồng không marker, theo thứ tự gói đầu: capture lẫn
  luồng có marker và luồng không marker thì chỉ số của luồng có marker có thể khác trước. Chọn chỉ số theo
  `input.json` (`--inspect`) của chính capture đó.
- `mock-video-rtp-sender`: khoảng phát không có gói marker nào thì cắt trước slice đầu của picture cuối
  (không biết picture đó đủ gói chưa) và `frames` trong kết quả `sent` đếm theo picture; có marker thì cắt
  ở marker cuối như cũ. `--frames-dir` lập chỉ mục frame theo RTP timestamp nên báo lỗi
  `unique RTP timestamp` với luồng timestamp không đổi.
- `pcap-video-extract`: luồng không marker và mọi gói cùng RTP timestamp có note "Luồng không bật marker
  và RTP timestamp không đổi…" kèm số picture, khoảng giờ bắt từ picture đầu tới picture cuối và fps
  (số picture − 1 chia khoảng đó); `h264.frames`, `timing` không dùng được với luồng này.

### 4.5 Lấy mẫu (`frameSampler`, F3)

- `internal/pipeline/frame_sampler.go`, dùng cho segmentation trực tiếp, nguồn AI Engine (`InferFPS`) và
  gesture (`Gesture.FPS`); thay ba phép so cũ (segmentation so 66.67 ms, engine/gesture so ms nguyên).
- Credit (thời gian) cộng theo khoảng `timestamp_ms` từ frame lấy gần nhất, trần `sample_burst` chu kỳ.
  Credit ≥ chu kỳ − 1 ms thì lấy frame, trừ một chu kỳ. Chỉ lúc lấy frame mới đổi trạng thái: frame không
  lấy không để lại credit hay mốc, nên một khoảng thời gian không được tính hai lần. Frame đầu luôn lấy;
  credit khởi đầu một chu kỳ nên không có frame dồn lúc bắt đầu. Tốc độ trung bình không vượt fps: nguồn
  30 fps, lấy mẫu 15 fps vẫn ra 15 fps.
- AI (mediapipe `segmenter.py`, gesture `server.py`, `mockai`) từ chối `timestamp_ms` không tăng chặt, nên
  frame có timestamp ≤ frame lấy trước không được lấy (như code cũ). Chỉ gặp khi tắt `arrival_timestamp`
  mà RTP lặp/lùi: lấy mẫu chờ tới khi timestamp vượt mốc đó, rồi giữ nhịp fps (không xả frame dồn).
- Frame qua bước lấy mẫu mà JPEG lỗi (kể cả frame đầu) coi như chưa gặp: không để lại credit hay mốc,
  giống nguồn nghỉ đúng khoảng đó. Hết lỗi (hay hết khoảng nghỉ) thì credit tích được ra frame dồn trong
  giới hạn token bucket: mọi khoảng T có tối đa `sample_burst` + (T + 1 ms)/chu kỳ frame. Ví dụ nguồn
  30 fps, lấy mẫu 15 fps, burst 2, JPEG lỗi 300–600 ms: gửi 600, 633, 666 ms (lỗi ngắn 300–400 ms cũng
  vậy: 400, 433, 466 ms).
- Cấu hình `video.sample_burst` (1..8, chỉ kiểm khi `video.enabled`; mặc định 2 = `pipeline.DefaultSampleBurst`,
  chung mọi dịch vụ; 1 = không bù dồn, frame cách nhau ≥ 1/fps − 1 ms). Có trong 6 file
  `config/gateway-*video*.yaml`; không có biến môi trường; configmap không có mục `video` nên dùng mặc định.
  Log `video pipeline enabled` in `sample_burst`. Đường đi: `config.VideoSection.SampleBurst` →
  `coordinator.Config.VideoSampleBurst` → `pipeline.VideoSessionConfig.SampleBurst` (≤ 0 → mặc định).
- Mô phỏng trên giờ nhận gói của trace (luồng 20008, 285 frame): segmentation 15 fps 161 → 272–273,
  gesture 30 fps 220 → 285.

## 5. Kết quả kiểm chứng (WSL, CGO, FFmpeg; 2026-12-03)

- `go test ./...` pass. Test mới (giữ làm hồi quy): `au_boundary_test.go`, `mf_rtp_compat_test.go`,
  `video_zero_timestamp_test.go`, `video_arrival_timestamp_test.go`, `config/video_rtp_compat_test.go`,
  `coordinator/video_rtp_compat_test.go`, `rtpcapture/no_marker_test.go`, `mock-video-rtp-sender/no_marker_test.go`,
  `pcap-video-extract/mf_timestamp_test.go`; F3: `pipeline/video_sampling_test.go`,
  `config/video_sample_burst_test.go`, `coordinator/video_sample_burst_test.go`; review lần 4–5:
  `codec/video/rtp_timestamp_test.go` (RTP lùi quá gốc, cả frame ra muộn qua reorder).
- x264 45 AU gửi kiểu MF: 44 frame (frame cuối chờ frame sau), 0 lỗi giải mã. Luồng có marker: 0 lần suy ra.
- Trace (`TestDecoder_MFTraceReplay`; mặc định trace 12-03 và 12-08 trong `data/trace/` — trace 12-08:
  `mkdir -p data/trace/20261208083732_trace && tar -xf data/trace/20261208083732_trace.tar.gz -C
  data/trace/20261208083732_trace`; `MF_TRACE_PCAP` thay, khi đó chỉ ghi log): mọi luồng giải mã đủ số slice từ IDR đầu trừ frame cuối, 0 lỗi giải mã. `corrupted_au` 0–12 bằng đúng số mảnh FU-A lẻ ở đầu trace (bắt giữa slice).

  | Cổng | Gói | Picture | Từ IDR đầu | Giải mã |
  | --- | --- | --- | --- | --- |
  | 20000 | 647 | 155 | 142 | 141 |
  | 20002 | 647 | 154 | 145 | 144 |
  | 20004 | 931 | 219 | 205 | 204 |
  | 20006 | 953 | 218 | 208 | 207 |
  | 20010 | 1120 | 285 | 274 | 273 |
  | 20008 | 1192 | 286 | 286 | 285 |
  | 20014 | 1157 | 277 | 267 | 266 |
  | 20012 | 1211 | 277 | 263 | 262 |

- Công tắc qua coordinator (10 frame kiểu MF): mặc định 9 frame tới AI; tắt `infer_frame_boundary` 0;
  tắt `arrival_timestamp` 1.
- E2E `test-video-e2e.sh` với `gateway-video-ims.yaml` (change_background, `infer_fps` 15), mock AI,
  trace luồng 20008 phát bằng `mock-video-rtp-sender` thật: sender 1190 gói / 285 frame; gateway 1190 gói,
  `decoder_inferred_frame_boundaries_total` 284, `decode_errors_total` 0, 161 frame tới AI, 161 kết quả,
  161 callback (`frame_id` 1..161). Script vẫn báo FAIL, xem §6.
- Sau F3 (`sample_burst` 2), cùng E2E: 1190 gói, inferred 284, `decode_errors_total` 0, **272** frame tới
  AI, 272 kết quả, 272 callback (vượt ngưỡng 171). Qua coordinator (10 frame kiểu MF gửi theo cặp, lấy mẫu
  30 fps): `sample_burst` 2 → 9 frame tới AI, 1 → 5.

## 6. Giới hạn và chưa làm

- **Frame cuối** (khi tự đóng frame) chỉ ra khi slice đầu frame sau tới: trễ thêm ~1 frame; MF ngừng gửi
  thì frame cuối không ra. Chưa có flush theo thời gian.
- Khi tự đóng frame, mất gói ngay trước slice đầu frame N+1 thì mất cả frame N dù N đủ gói.
- Không hỗ trợ ASO, redundant picture, mảnh FU-A đầu không có byte payload.
- Công cụ đếm picture theo slice đầu (`pictures`, `frames` của sender, note F4): video xen kẽ gửi theo field
  (PAFF) đếm mỗi field một picture, gấp đôi số frame. Chưa tái hiện (không có encoder tạo PAFF trong lab);
  Baseline của MF không có video xen kẽ.
- **Lấy mẫu (F3, đã làm, §4.5):** sau khoảng nghỉ của nguồn AI có thể nhận frame dồn: tới `sample_burst`
  frame cách nhau ~1 ms (MF gửi dồn), hay `sample_burst` + 1 frame trong một chu kỳ (nguồn nhanh hơn fps);
  mọi khoảng T tối đa `sample_burst` + (T + 1 ms)/chu kỳ frame. Tải AI segmentation tăng ~1.5–1.7 lần mỗi
  cuộc gọi so với trước F3: cần kiểm `max_streams` của target mediapipe.
- **Tắt `arrival_timestamp` mà RTP timestamp lùi** (có từ trước F3): AI không nhận frame nào, không log, cho
  tới khi `timestamp_ms` vượt frame gửi gần nhất, tức ít nhất bằng độ lùi (lùi 30 s thì dừng ~30 s).
  Lùi xuống dưới frame đầu thì `RtpTimestampTracker` trả 0 cho tới khi RTP vượt lại mốc đó, kể cả khi lùi
  quá mốc 0 của vòng 32 bit (`extended_rtp_timestamp` vẫn là giá trị wire). Trước review lần 4 trường hợp
  này ra `timestamp_ms` ~13 h: tắt `arrival_timestamp` thì AI dừng tới hết cuộc gọi, bật thì AI thấy nhảy
  13 h. Nguồn như vậy cần để `arrival_timestamp` bật (mặc định): timestamp không tăng thì chuyển sang giờ
  nhận gói. Còn một trường hợp không nhận ra: frame trước gốc chờ trong bộ đệm reorder (luồng có B-frame)
  mà trong lúc đó RTP tiến gần 2^32 tick (hai bước ~2^31 tick, mỗi bước ~6.6 h) — vẫn ra ~13 h. Chỉ gặp ở
  luồng có B-frame với timestamp rác; MF dùng Baseline, không có B-frame.
- **RTP timestamp nhảy tới** (có từ trước F3; ví dụ nguồn khởi động lại đồng hồ RTP ở giá trị phía trước,
  < 2^31 tick): `timestamp_ms` nhảy tới theo đúng bước đó, tối đa ~6.6 h (tái hiện: 600 → 22 222 211 ms).
  Frame vẫn tới AI (bật hay tắt `arrival_timestamp`), AI thấy một khoảng trống thời gian như nguồn nghỉ.
  Không sửa: coi bước tiến lớn là gián đoạn cần ngưỡng, mà giữ máy hợp lệ cũng tạo bước tiến lớn. MF gửi
  timestamp 0 nên không gặp.
- **JPEG lỗi liên tục** (có từ trước F3): mỗi frame nguồn đều thử lại, nên log Warn `jpeg encode failed`
  (nhánh segmentation) và `decode_errors_total` tăng theo tốc độ nguồn, không theo fps lấy mẫu: tối đa 1
  mỗi nhánh đang bật (segmentation/engine, gesture) cho mỗi frame nguồn (cả hai nhánh: 60/s với nguồn
  30 fps). Chỉ xảy ra khi frame có kích thước ≤ 0 hoặc > 65535 px; decoder không trả frame như vậy.
- **Callback mang `rtp_timestamp` 0** (giá trị MF gửi) và không có trường thời gian khác: phía nhận không
  dùng `rtp_timestamp` để khớp mask với frame được.
- **E2E với trace MF:** `test-video-e2e.sh` kiểm độ phủ theo RTP timestamp của mask (≥ 75% thời lượng),
  nên FAIL dù luồng chạy đúng. Ngưỡng mặc định 60% × `infer_fps` × thời lượng (171 với trace này) đã đạt
  sau F3 (272). Lab xuất video (`--frames-dir`, MF render) cũng cần RTP timestamp riêng mỗi frame.
- **`merge_parameter_sets` (§7):** chỉ AU gồm SPS/PPS được ghép. AU chỉ có SEI/AUD/end of sequence… (có
  marker, không slice) vẫn ra decoder riêng: libavcodec vẫn in `no frame!` cho chúng — chưa gặp ở MF. Nếu AU
  kế tiếp có NAL khác AUD là AU như vậy (vd. SPS, PPS rồi SEI đều có marker, trước IDR) thì SPS/PPS đi cùng AU
  đó chứ không cùng frame sau; decoder vẫn nhận SPS/PPS trước frame (x264: 45/45 frame như khi tắt ghép).
  Tương tự với end of sequence (review lượt 3 R2: SPS, PPS rồi EOS có marker ra AU `7 8 10`). SPS/PPS không
  đọc được id (cụt) thì AU ra decoder như cũ và không vào cache. AU chỉ có SPS/PPS ở cuối luồng không ra decoder.
- **Thứ tự SPS/PPS ghép từ cache:** mọi SPS rồi mọi PPS, trong mỗi loại theo lần đến đầu của id — không theo
  thứ tự đến tuyệt đối (review lượt 3 R3: SPS 1 tới sau PPS 0 vẫn đứng trước). Không ảnh hưởng giải mã với
  FFmpeg 8.1.3: SPS đổi không xoá PPS đã nhận (`h264_ps.c`, đoạn xoá PPS theo SPS nằm trong `#if 0`).
- **AU đưa decoder có thể lớn hơn `max_access_unit_size`** (review lượt 3 R4): SPS/PPS ghép từ cache không
  tính vào giới hạn (lượt 2 F2), thêm tối đa cỡ cache (tổng cache ≤ `max_access_unit_size`).
- **Cache SPS/PPS đầy** (review lượt 4 N1, N2; chỉ khi tổng SPS/PPS gần `max_access_unit_size` — mặc định 8 MiB,
  YAML không đặt được; encoder thật không tới): SPS/PPS id mới không vào cache — gửi lúc chờ IDR thì bị bỏ, IDR
  sau mất gói thiếu nó (giới hạn 64 byte: IDR có 14 PPS, thiếu PPS 19); bản mới lớn hơn của id đã có không thay
  được bản cũ, IDR sau mất gói nhận bản cũ (SPS 0 5 byte thay vì 9). Không sửa.
- **Cache giữ mọi id tới hết cuộc gọi** (lượt 4 N3): nguồn đổi id (x264 `sps-id` 0 → 1) thì IDR sau mất gói
  nhận cả SPS/PPS id cũ (`7 7 8 8 5`); giải mã không ảnh hưởng (60/60 frame, 0 lỗi, không log
  `non-existing SPS`). Mỗi IDR của MF có một lần cache được ghép vào AU PPS rồi bỏ cùng AU đó (lượt 4 N4: trace
  12-08 88 lần × 28 byte). Không sửa.
- Review lượt 2 nêu nhưng **không tái hiện được** nên không sửa: (1) frame B/đổi bộ đệm sắp xếp lại làm
  luồng chuẩn chuyển sang giờ nhận gói — x264 2–3 B-frame, có/không pyramid, có/không
  `bitstream_restriction`: 0 lần timestamp ra khỏi decoder không tăng (libavcodec bỏ frame đến muộn chứ
  không trả sai thứ tự); (2) test coordinator phụ thuộc thời gian — `-race -count=20`, 12 nhân bận: pass.

## 7. Marker trên gói SPS/PPS (`merge_parameter_sets`, trace 2026-12-08)

**Hiện trạng.** Trace server `data/trace/20261208083732_trace/` (`gateway-real-ai.log` +
`ingress-20261207-173844-0001.pcap`, 3 cuộc gọi × 2 leg, cổng 20000–20010): MF nay gửi RTP timestamp đổi
theo frame và marker ở gói cuối mỗi frame (khác trace 12-03), nhưng **gói SPS và PPS đứng riêng trước mỗi
IDR cũng bật marker**, cùng timestamp với IDR:

```
seq61970 ts1615363810 SPS marker | seq61971 PPS marker | seq61972 FU-A IDR start … FU-A end marker
```

**Lỗi đã tái hiện.** Parser đóng access unit theo marker (RFC 6184) nên mỗi IDR sinh hai access unit chỉ có
SPS / chỉ có PPS; libavcodec in `[h264 @ 0x…] no frame!` ra stderr và `decode_errors` tăng 1 mỗi access unit.
Server: 176 dòng, 6 decoder 64/62/14/14/12/10. `TestDecoder_MFTraceReplay` với pcap trên (FFmpeg 8.1.3 như
server) ra đúng 176 dòng, `decode_errors` từng luồng khớp từng số. Không mất frame: số frame giải mã bằng số
slice từ IDR đầu (trừ frame cuối), AI nhận đủ. Cặp đầu luồng không gây lỗi vì lúc đó parser đang chờ IDR,
SPS/PPS chỉ vào cache.

**Thiết kế** (`h264_rtp_parser.cpp`, sau ba lượt review): parser giữ **cache SPS/PPS theo (loại, id)** —
`seq_parameter_set_id` / `pic_parameter_set_id` đọc bằng ue(v), mỗi id bản sau cùng (giữ vị trí lần đến đầu),
≤ 32 SPS + 256 PPS, tổng ≤ `max_access_unit_size`; SPS/PPS không đọc được id (cụt) không vào cache. Cache thay
cache 1 SPS + 1 PPS cũ và dùng cho hai việc: (1) hết chờ IDR (đầu luồng, sau mất gói): IDR được ghép mọi
SPS/PPS trong cache; (2) access unit đóng (theo marker hoặc timestamp đổi) mà không có slice và **chỉ gồm
SPS/PPS đều đã vào cache** không ra decoder (đếm `param_set_merges`); NAL đầu tiên không phải AUD của access
unit sau được ghép trước nó mọi SPS rồi mọi PPS trong cache (PPS tham chiếu SPS): AUD vẫn là NAL đầu; SPS/PPS
riêng của access unit đó (mới hơn) đứng sau nên decoder dùng bản mới. Phần ghép từ cache không tính vào
`max_access_unit_size` (`inserted_bytes`) — cache đã giới hạn riêng. Access unit có NAL khác (AUD, SEI, end of
sequence…), hay có SPS/PPS không vào được cache, ra decoder như cũ. Mất gói / `Reset` chỉ bỏ cờ ghép (chuyển
sang chờ IDR, IDR sau được ghép cả cache); `Reset` xoá cache. Luồng không marker vốn đã giữ NAL như vậy khi suy
ranh giới (§4.2); thay đổi này áp dụng cho mọi luồng.

Bản đầu (trước review) giữ cả byte Annex-B của access unit không slice gồm SPS/PPS/SEI/AUD rồi ghép vào
access unit sau. `/code-review` nêu và đã tái hiện: (1) nhiều access unit như vậy liên tiếp cộng dồn — 4 cặp
SPS/PPS với `max_access_unit_size` 64 làm IDR sau bị bỏ, chờ IDR (tắt ghép: IDR vẫn giải mã); (2) dời
AUD/SEI sai thứ tự — AU `9 6 9 1` (AUD không đứng đầu), SEI gửi sau frame 6000 dính vào frame 9000.
(3) Không có số đếm để biết trên server việc ghép có chạy: thêm metric
`media_ai_video_decoder_param_set_merges_total` (C `param_set_merges` → `video.Stats.ParamSetMerges` →
`pipeline.VideoStats.ParamSetMerges`). Nit thứ tư (test coordinator chờ cố định 500 ms có thể chập chờn)
không tái hiện: 15/15 pass với `-race` khi mọi nhân CPU bận.

Bản thứ hai ghép 1 SPS + 1 PPS từ cache. `/code-review` lượt 2, đã tái hiện: (F1, important) nguồn nhiều PPS id
— x264 thêm gói PPS id 1 có marker sau mỗi PPS 0: bật ghép **0/45 frame**, tắt 30/45 (PPS 0 không bao giờ tới
decoder); (F2) SPS/PPS ghép vào tính vào `max_access_unit_size` — giới hạn 64, IDR 60 byte bị bỏ, chờ IDR;
(F3) SPS, PPS, SEI đều có marker trước IDR: SPS/PPS đi cùng AU SEI — giải mã không đổi (45/45), chỉ sửa
comment; (F4) hàm test `video_h264_parser_probe` nằm trong binary gateway — giữ, để test thứ tự chạy mặc định;
F5 (như nit thứ tư) lại không tái hiện, 15/15. Sửa F1 bằng giữ theo id, F2 bằng `inserted_bytes`.

Bản thứ ba giữ SPS/PPS theo id riêng cho việc ghép, xoá khi mất gói; nhánh chờ IDR vẫn dùng cache 1 SPS + 1
PPS. `/code-review` lượt 3, đã tái hiện: (R1) nhiều PPS id + mất gói ngay sau các access unit SPS, PPS 0, PPS 1
(đã giữ, chưa tới decoder) và trước IDR 2 — bật ghép **15/45 frame**, tắt 30/45 (IDR 2 chỉ được ghép SPS +
PPS 1); cùng nguyên nhân cache 1 bản: mất GOP đầu với nguồn nhiều id ở cả hai chế độ (30/45, có từ trước). Mất
gói giữa GOP thì không tái hiện (decoder đã có PPS 0, 20 = 20 frame). (R5, có từ trước) SPS cụt ghi đè cache:
+1 lỗi decode, không mất frame (36 = 36). Sửa R1 và R5 bằng một cache theo id cho cả hai việc (ở trên).
(R2) EOS, (R3) thứ tự SPS/PPS, (R4) AU vượt giới hạn: chỉ ghi tài liệu (§6); (R6) = F4, giữ; (R7) comment
`config.go` sai, đã sửa; (R8) test phát lại trace đòi `decode_errors` 0 sẽ hỏng với trace mất gói — không tái
hiện: bỏ một gói FU-A giữa frame P cả 6 luồng trace 12-08 vẫn 0 (parser chờ IDR, không đưa AU hỏng).

`/code-review` lượt 4 (8 nit), đã tái hiện: (N5) `merge_parameter_sets: false` không trả về hành vi trước — IDR
đầu `7 8 8 5` (HEAD `7 8 5`), trái quy tắc cấu hình bật/tắt: sửa, tắt dùng lại SPS + PPS cuối cùng (`last_sps_`,
`last_pps_`); phát lại hai trace khi tắt khớp HEAD từng luồng (trace 12-08: 176 dòng `no frame!`, `decode_errors`
12/10/64/62/14/14, cùng số frame). (N6) `TestDecoder_MFTraceReplay` mặc định chỉ phát trace 12-03: nay mặc định
cả hai trace (thiếu thì bỏ qua), `decode_errors` 0 chỉ bắt buộc với trace mặc định, `MF_TRACE_PCAP` thì ghi log.
(N8) comment test đặt sai hàm: sửa. (N1–N4) chỉ ghi tài liệu (§6). (N7) = F4, giữ.

`/code-review` lượt 5: không lỗi code (reviewer so nhánh tắt với HEAD, chạy test WSL); 5 nit, đã tái hiện và sửa:
(M1) `TestDecoder_MFTraceReplay` nay chạy cả chế độ tắt với trace mặc định — cùng số frame, `decode_errors` khi tắt =
`param_set_merges` khi bật — và đòi trace 12-08 có ghép (đột biến bỏ SPS ở nhánh tắt: FAIL, 126/141 frame); (M2)
dòng skip chỉ cách giải nén `data/trace/20261208083732_trace.tar.gz` (tar không nén, file ở gốc archive); (M3)
`TestAUBoundaryPendingOverflowAtSlice` thêm biến thể tắt (IDR 40 byte); (M4) comment đầu `mf_rtp_compat_test.go`;
(M5) graph graphify chưa cập nhật: chạy lại `graphify update .`.

**Công tắc** `video.rtp_compat.merge_parameter_sets` (mặc định `true`; `false` = hành vi trước khi có tính năng,
kể cả nhánh hết chờ IDR: IDR chỉ được ghép SPS + PPS cuối cùng — mọi id, kể cả bản cụt — và chúng tính vào
`max_access_unit_size`; cache theo id chỉ dùng khi bật). Đường đi:
`config.VideoRTPCompatSection.MergeParameterSets` → `coordinator.Config.VideoDisableParamSetMerge` →
`pipeline.VideoSessionConfig.DisableParamSetMerge` → `video.Config.DisableParamSetMerge` → C
`disable_param_set_merge` → `H264RtpParser(…, merge_param_sets)`. Log khởi động in
`rtp_compat_merge_parameter_sets`. Có trong 6 file `config/gateway-*video*.yaml`; configmap
`deploy/k8s/configmap.yaml` và `../deploy/media-ai-config.yaml` không có mục `video` nên dùng mặc định.

**Kiểm chứng** (WSL, CGO, FFmpeg 8.1.3, 2026-12-08):

- Test mới (hồi quy): `TestAUBoundaryParamSetsWithoutSlice` (SPS/PPS có marker; STAP-A SPS/PPS có marker và
  timestamp riêng; không marker, SPS/PPS timestamp riêng; AU chỉ AUD/SEI, SEI sau frame, SPS/PPS kèm SEI, end
  of sequence: không ghép — mỗi trường hợp so bật/tắt và số `ParamSetMerges`), `TestAUBoundaryParamSetCacheLimit`
  (lượt 3: id vượt giới hạn cache không vào cache, AU của nó ra decoder), `TestAUBoundaryWaitIDRParamSetsCountedWhenOff`
  (lượt 4 N5: tắt ghép, SPS + PPS ghép vào IDR tính vào giới hạn như trước),
  `TestAUBoundaryRepeatedParamSetsKeepIDR` (review nit 1: 20 cặp SPS/PPS, `max_access_unit_size` 64 — IDR
  không mất), `TestAUBoundaryInsertedParamSetsNotCountedInLimit` (lượt 2 F2), case SPS cụt không ghép,
  `TestMergedAccessUnitNALOrder` (review nit 2: loại NAL từng AU, AUD đứng đầu, SEI không dời, SPS/PPS riêng
  của AU đứng sau cùng; lượt 2 F1: nhiều PPS id giữ đủ, cùng id chỉ một bản; đọc AU qua `probeAccessUnits` —
  `h264_parser_probe.go/.cpp`, chỉ test dùng, vì cgo không dùng được trong `_test.go`),
  `TestStartupParamSetsAllIDs` (lượt 3 R1: SPS, PPS 0, PPS 1 trước IDR đầu → IDR `7 8 8 5`; tắt `7 8 5` như trước),
  `TestTruncatedSPSNotCached` (lượt 3 R5: IDR sau mất gói được ghép SPS 5 byte, không phải SPS cụt 4 byte; tắt:
  SPS cụt như trước), `TestDecoder_MarkerOnParamSetsMultiplePPS` (x264 + PPS id 1: bật 45/45 frame, 0 lỗi; tắt
  30/45 như trước — mất GOP đầu; lượt 2 trước khi sửa 0/45, lượt 3 trước khi sửa 30/45),
  `TestDecoder_MultiplePPSLossBeforeIDR` (lượt 3 R1: mất gói trước IDR 2 — bật 45/45, trước khi sửa 15; tắt 30/45), `TestDecoder_MarkerOnParamSets` (x264 45 frame, 3 IDR: bật
  0 lỗi, 45 AU, 4 lần ghép; tắt 4 lỗi, 49 AU), `TestStartVideo_RTPCompatParamSetMerge` (coordinator: bật 0
  lỗi / 2 lần ghép, tắt 2 lỗi / 0), metric trong `controlplane/video_loss_metrics_test.go`,
  `config/video_rtp_compat_test.go`. `TestDecoder_MFTraceReplay` thêm điều kiện `decode_errors` 0. Mỗi test
  hành vi đã FAIL trước khi sửa; test thứ tự còn được kiểm bằng hai đột biến tạm (bỏ điều kiện AUD; coi
  AUD/SEI như SPS/PPS): đều FAIL.
- Trace 2026-12-08 (chạy lại sau lượt 3, số không đổi): 0 dòng `no frame!` (trước 176), `decode_errors` 0 cả 6 luồng, `param_set_merges`
  12/10/64/62/14/14 (đúng bằng `decode_errors` của code HEAD), số frame giải mã không đổi so với HEAD (352,
  343, 2259, 2254, 447, 442). Trace 12-03 (không marker): số frame, `decode_errors` 0 giống HEAD,
  `param_set_merges` 0. `go vet ./...`, `go test ./...` pass.
- `corrupted_au` 8 ở cổng 20004 có từ trước: luồng bắt đầu giữa FU-A của một IDR (8 mảnh không có start).
