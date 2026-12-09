# Giải pháp: log kết quả AI video và bản tin HTTP/2 gửi MF (`log.video_results`)

Trạng thái: **đã triển khai** (chốt và code 2026-12-04). Kết quả kiểm chứng ở §6.

## 1. Vấn đề

Ở `log.level: "info"` (profile IMS), `gateway.log` không có dòng nào cho biết gateway đã nhận kết quả
mask/gesture từ AI hay đã gửi gì sang MF:

| Điểm | Log trước khi sửa |
| --- | --- |
| Nhận gRPC: `runRecv` (`internal/ai/video_client.go`) | không có |
| `coordinator.pumpResults` | `ai: result received`, Debug, trường theo audio, thiếu `frame_id` |
| Callback thường (mask, gesture legacy) | `callback: sending`, Debug, không body, không response |
| Callback keyword | `keyword: http request` (kèm body) / `keyword: http response`, Info — giữ nguyên |

Muốn biết mask có về hay không phải đọc metric `media_ai_video_ai_results_received_total`.

## 2. Quyết định đã chốt (2026-12-04)

- Phương án C: chọn mẫu **một lần** khi nhận kết quả từ AI; kết quả được chọn mang cờ `LogTrace`
  (`json:"-"`, không gửi MF) để dòng "nhận từ AI" và cặp request/response HTTP/2 của **cùng frame** đi cùng nhau.
- Mọi dòng mới ở mức **Debug**: production chạy `level: "info"` không in. Trước khi dựng trường log,
  code gọi `zap.L().Check(Debug)` nên ở level info không tốn CPU dựng log.
- `every_n: 0` = tắt (mặc định, mọi config mẫu). Muốn điều tra phải đổi **hai chỗ**: `level: "debug"` và
  `every_n >= 1` — hai công tắc độc lập, bật debug không tự làm tràn log mask/gesture.
- `http_body: compact` mặc định.
- Log keyword giữ nguyên (Info, mọi frame) — việc riêng nếu muốn đổi.

## 3. Cấu hình

```yaml
log:
  level: "info"                 # "debug" mới in các dòng dưới đây
  video_results:
    every_n: 0                  # 0 = tắt; 1 = mọi kết quả; N = kết quả đầu + mỗi N kết quả
    http: true                  # log thêm request/response HTTP/2 gửi MF của kết quả được chọn
    http_body: "compact"        # none | compact | full
    http_body_max_bytes: 4096   # http_body: full — cắt body dài hơn (body_truncated: true)
```

- Lấy mẫu theo **từng stream AI**, đếm riêng mask và gesture (nhánh AI Engine mang cả hai trên một stream):
  ghi kết quả thứ 1, N+1, 2N+1… → ⌈n/N⌉ dòng cho n kết quả dùng được. Kết quả lỗi (`reason` của log
  `ai: video result error dropped`: `no mask`, `mask status not ok`, `empty rle_counts`, `gesture status not ok`, `invalid gesture snapshot` — đếm ở `ai_result_errors_total`) bị bỏ trước khi chọn
  mẫu: không có dòng log, không chiếm lượt. Mẫu vẫn có thể bị bỏ sau đó (hàng đợi kết quả đầy, bộ lọc coordinator,
  keyword không có tay) — khi đó không có log callback HTTP/2. Stream mở lại sau lỗi vẫn đếm tiếp.
- `http` chỉ có tác dụng khi `every_n >= 1`.
- `Load` báo lỗi khi `every_n < 0`, `http_body` khác `none|compact|full`, hoặc `full` mà `http_body_max_bytes < 1`.
- Chỉ đọc từ YAML (`--config`): khi có `--config`, biến môi trường không ghi đè; configmap trong
  `../deploy/http2gw/config` không có file video. Chạy không `--config` dùng `Default()` (tắt).
- Đã thêm khối này (`every_n: 0`) vào 6 config video: `gateway-video-ims.yaml`, `gateway-video-services.yaml`,
  `gateway-video-workers.yaml`, `gateway-video-engine.yaml`, `gateway-video-external.yaml`, `gateway-mock-video.yaml`.

## 4. Các dòng log

| Dòng (Debug) | Nơi ghi | Trường |
| --- | --- | --- |
| `ai: video result received` | `VideoStream.traceResult` (`internal/ai/video_client.go`), ngay sau `Recv()` | `session_id`, `stream_id`, `ai_service`, `kind`, `result_no` + tóm tắt kết quả |
| `callback: http request` | `HTTPCallbackSink.post` (`internal/result/http_callback.go`), mỗi lần thử | `session_id`, `event_type`, `method`, `url`, `attempt`, `body_bytes` + theo `http_body` |
| `callback: http response` | như trên, sau `client.Do` | `session_id`, `event_type`, `frame_id`, `attempt`, `elapsed_ms`, `status`, `protocol` |
| `callback: http error` | như trên, lỗi mạng | `session_id`, `event_type`, `frame_id`, `attempt`, `elapsed_ms`, `error` |

Tóm tắt kết quả (`pipeline.VideoResultLogFields`, dùng chung cho dòng nhận và `http_body: compact`):

- mask: `frame_id`, `rtp_timestamp`, `status`, `mask_w`, `mask_h`, `rle_runs` (số phần tử RLE), `ai_latency_ms`, `error` (nếu có);
- gesture: `frame_id`, `response_id`, `rtp_timestamp`, `timestamp_ms`, `status`, `hands`, `labels` (nhãn thô từng tay),
  `reactions` (reaction đang hoạt động).

`http_body`: `none` = chỉ `frame_id`; `compact` = tóm tắt trên + `context_id`, `termination_id`; `full` =
`frame_id` + `body` JSON thô (cắt ở `http_body_max_bytes`).

Ghép một frame từ AI tới MF: lọc theo `session_id` + `frame_id`. Mask được dispatcher gửi song song
(nhiều worker, không giữ thứ tự), nên thứ tự dòng request/response có thể khác thứ tự nhận.

Ví dụ (`every_n: 1`, `http_body: compact`):

```json
{"level":"debug","msg":"ai: video result received","session_id":"…-tcore","stream_id":"…","ai_service":"segmentation","kind":"video_mask","result_no":1,"frame_id":1,"rtp_timestamp":0,"status":"ok","mask_w":256,"mask_h":256,"rle_runs":456,"ai_latency_ms":11.5}
{"level":"debug","msg":"callback: http request","session_id":"…-tcore","event_type":"video.mask.result","method":"POST","url":"http://…","attempt":1,"body_bytes":2720,"frame_id":1,"status":"ok","mask_w":256,"mask_h":256,"rle_runs":456,"ai_latency_ms":11.5,"context_id":"ctx-tAccess","termination_id":"term-tAccess"}
{"level":"debug","msg":"callback: http response","session_id":"…-tcore","event_type":"video.mask.result","frame_id":1,"attempt":1,"elapsed_ms":1.2,"status":200,"protocol":"HTTP/2.0"}
```

Dung lượng khi bật (đo bản tin thật: mask ~2,7 KB, gesture legacy ~1,6 KB): `every_n: 1` + `full` khoảng
50–80 KB/s mỗi session; `compact` vài trăm byte mỗi dòng. Ở production chỉ bật khi điều tra, với N lớn.

## 5. Kiểm thử tự động

| Test | Kiểm |
| --- | --- |
| `internal/config/log_video_results_test.go` | mặc định tắt; Load + nối sang `ai.Config.ResultLogEveryN`, `coordinator.Config.CallbackHTTPLog`; `http` theo `every_n`; lỗi giá trị sai; 6 config mẫu có khối và Load được |
| `internal/pipeline/result_log_test.go` | trường tóm tắt mask/gesture; không phải video thì rỗng; `LogTrace` không có trong JSON |
| `internal/ai/video_result_log_test.go` | `every_n` 0 không log/không đánh dấu; N=1 mọi kết quả; N=3 trên 7 → 1, 4, 7; trường gesture; AI Engine đếm riêng từng loại; level info không in |
| `internal/result/callback_http_log_test.go` | request/response compact (HTTP/2 thật qua `net.Pipe`); chỉ kết quả có `LogTrace` và khi bật; `none`/`compact`/`full`/cắt; retry 503→200 mỗi lần thử một cặp; lỗi mạng; gesture legacy; keyword không đổi; level info không in |
| `internal/coordinator/video_result_log_test.go` | tích hợp AI giả → `pumpResults` → dispatcher → MF HTTP/2, `every_n: 2`: frame 1, 3 có đủ 3 dòng, frame 2 không, MF nhận đủ 3 |

## 6. Kết quả kiểm chứng

**Test tự động** (WSL, Go 1.26.4, CGO): toàn bộ package pass; `-race` pass cho `config`, `pipeline`, `ai`,
`result`, `coordinator`; test tích hợp chạy 50 lần (`-race`) pass. Lần đầu test tích hợp fail không ổn định
(`[3 1]`) vì giả định mask gửi MF theo thứ tự — sửa test so sánh không phụ thuộc thứ tự (§4).

**Lab AI thật** (2026-12-04, WSL): mediapipe `change_background` :50052 / gesture `video_effects` :50053, trace MF
cổng 20014 (luồng 6, 18 s), profile `gateway-video-ims.yaml` chỉ đổi `log.level` và `every_n`. Đếm dòng trong
`gateway.log`, đối chiếu metric:

| Lượt | level / every_n | `ai_results_received_total` | nhận | request | response | Ghi chú |
| --- | --- | --- | --- | --- | --- | --- |
| mask | debug / 1 | 251 | 251 | 251 | 251 | frame nhận = request = response; 200 ×251, HTTP/2.0; `elapsed_ms` trung vị 0,32 |
| mask | debug / 15 | 251 | 17 | 17 | 17 | = ⌈251/15⌉; `result_no` 1, 16, 31 … 241 |
| mask | info / 1 | 251 | 0 | 0 | 0 | level info không in |
| gesture keyword | debug / 1 | 254 | 254 | 0 | 0 | đường keyword giữ log riêng: `keyword: http request` 7 |
| gesture legacy | debug / 1 | 254 | 254 | 254 | 254 | 200 ×254, HTTP/2.0 |

Bộ đếm (gói, frame, kết quả, callback, 7 keyword) giống các lượt trước khi có thay đổi. Script E2E vẫn báo
FAIL ở luồng MF gốc chỉ vì kiểm span RTP timestamp (nguồn MF gửi ts = 0) — vấn đề đã biết, không liên quan.

**Review độc lập** (`/code-review` high): không có lỗi chặn; 5 điểm nhỏ đã tái hiện, đang chờ quyết định sửa:
khoá `status` hai kiểu (chuỗi kết quả / số HTTP, mẫu có sẵn ở log keyword); kết quả đã log "nhận" có thể bị bỏ
sau đó mà không có dòng nào nối lại (gesture queue đầy, mask `status != ok`, dispatcher đầy); configmap
`deploy/k8s/configmap.yaml` chưa có khối; trùng `callback: sending` với `callback: http request`; biến `max`
che builtin.
