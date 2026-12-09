# Giải pháp: không gửi lại keyword cùng topic trong x giây (`same_topic_window_ms`)

Trạng thái: **đã triển khai** (chốt, viết test và code ngày 2026-12-09), chưa commit. Kết quả kiểm chứng ở §8.

## 1. Vấn đề

Dịch vụ `video_effects` ở chế độ keyword (`callback.gesture_keywords.mode: keyword`, profile IMS) gửi MF
`POST .../termination/{id}/keyword` với body `{"topic_label","topic_info"}`. Gateway đang chống trùng **theo
event**: một `event_id` chỉ gửi một lần (`internal/result/gesture_keyword.go`, `seen`). Không có bước nào so với
keyword vừa gửi, nên một cử chỉ kéo dài sinh nhiều event thì MF nhận nhiều lần cùng một hiệu ứng.

Bằng chứng ở trace server thật 2026-12-08 (`data/trace/20261208083732_trace/gateway-real-ai.log`): trong một cuộc
gọi, một bàn tay vẫy liên tục làm MF nhận 4 lần `emoji/wave` trong 5,4 s, cả 4 đều 200.

| Frame | `timestamp_ms` | Nguồn | Event |
| --- | --- | --- | --- |
| 262 | 17578 | AI: Wave | `2e9c…` |
| 292 | 19590 | AI: Wave (AI phát lại sau khi reaction hết hạn) | `3a38…` |
| 315 | 21137 | Gateway: Open_Palm, track 5 | `palm/5/312` |
| 342 | 22948 | Gateway: Open_Palm, track 5 | `palm/5/339` |

Có ba nguồn gây lặp:
1. AI phát event mới khi reaction cũ hết hạn (repo `../gesture`).
2. Open_Palm và Wave cùng ánh xạ ra `emoji/wave` (profile IMS).
3. Chỉ một snapshot có điểm Open_Palm dưới 0.6 cũng xoá quá trình xác nhận. Xác nhận lại sinh `event_id` mới
   (`gesture_keyword.go:273-276`, `:328-332`).

Các trường hợp đã ghi nhận trước đây cũng cùng gốc: giữ tay Thumb_Up thì gửi 2 lần like; hai tay giơ like lệch
nhau 1 frame thì gửi 2 POST.

## 2. Quyết định đã chốt (2026-12-09)

| Câu hỏi | Lựa chọn |
| --- | --- |
| Cửa sổ tính từ đâu | **Từ lần gửi trước** (không phải từ lần cuối thấy cử chỉ). Giữ cử chỉ lâu hơn x giây thì MF nhận lại, mỗi lần cách nhau ≥ x giây. |
| Giá trị x | **3000 ms** cho profile IMS. Mặc định trong code **0 = tắt**. |
| So "cùng topic" bằng gì | **Cả cặp `topic_label` + `topic_info`**. |
| Lần gửi lỗi có tính không | **Chỉ tính khi MF trả 2xx**. 5xx/timeout hết retry và 4xx không chặn lần sau. |

## 3. Cấu hình

```yaml
callback:
  gesture_keywords:
    mode: keyword
    same_topic_window_ms: 3000   # 0 = tắt (mặc định code); 0..60000
```

- Trường Go `GestureKeywordConfig.SameTopicWindowMs int64` (`yaml:"same_topic_window_ms"`).
- `Validate`: nhận 0..60000; ngoài khoảng thì `config.Load` báo lỗi và gateway không khởi động.
- `WithDefaults` chép giá trị (0 giữ nguyên là tắt).
- Nơi cấu hình đã kiểm:
  - `config/gateway-video-ims.yaml` là file duy nhất bật `mode: keyword`, nên chỉ file này đặt 3000.
  - Các `config/gateway-video-*.yaml` khác ở chế độ legacy, nên giữ mặc định.
  - `deploy/k8s/configmap.yaml` không có phần video.
  - Không có biến môi trường ghi đè `gesture_keywords`.
  - Repo không có thư mục `etc/`.

## 4. Hành vi

Trạng thái mới trong `gestureKeywordSink` (một sink cho một cuộc gọi, có khoá `mu` sẵn):
- `lastKeyword`: keyword của lần gửi gần nhất được MF trả 2xx.
- `lastSentMs`: `timestamp_ms` của snapshot chứa lần gửi đó.

Thời gian tính theo `timestamp_ms` của snapshot (thời điểm cử chỉ xảy ra), không theo giờ máy. Nhờ vậy cửa sổ
không bị lệch khi hàng đợi dispatcher chậm hay phải retry, và test chạy ổn định.

Trong vòng gửi của `sendGestureKeywords`, với mỗi keyword còn event chưa gửi (sau bước chống trùng event):

1. Nếu `same_topic_window_ms > 0`, đã có lần gửi trước, keyword **trùng** `lastKeyword`, và
   `0 ≤ timestamp_ms − lastSentMs < same_topic_window_ms` thì **không POST**:
   - ghi nhớ mọi `event_id` của keyword đó như đã xử lý, để khi hết cửa sổ event đó không bị gửi muộn
     (snapshot sau sẽ báo `duplicate_event`);
   - log Info `keyword: skipped` với `reason: same_topic_within_window`, kèm `event_ids`, `keyword`,
     `elapsed_ms`, `window_ms`. Mỗi event bị bỏ chỉ ghi một dòng.
2. Ngược lại thì POST như hiện nay. Nếu MF trả 2xx thì cập nhật `lastKeyword` và `lastSentMs`.
3. Gửi lỗi thì không cập nhật trạng thái và không ghi nhớ event (giữ như hiện nay), nên snapshot sau có thể
   gửi lại.

Biên và trường hợp đặc biệt:
- Đúng bằng cửa sổ (elapsed = 3000 ms) thì gửi.
- Topic khác lần gửi trước thì gửi ngay. Chuỗi A → B → A gửi đủ 3 lần, vì chỉ so với **lần gửi gần nhất**.
- Nhiều keyword trong một snapshot được xét lần lượt theo thứ tự hiện có (track tăng dần). Mỗi lần gửi thành
  công cập nhật mốc trước khi xét keyword sau.
- Elapsed âm (thời gian lùi, ví dụ sau khi đổi recognizer epoch) coi như đã hết cửa sổ, nên gửi. Như vậy
  không bị chặn mãi.
- Trạng thái không bị xoá khi scope (session, media epoch, recognizer epoch) đổi.

## 5. Ví dụ trên trace 12-08 (x = 3000 ms)

| Frame | `timestamp_ms` | Elapsed so với lần gửi trước | Kết quả |
| --- | --- | --- | --- |
| 262 | 17578 | không có lần gửi trước (thumb_down trước đó là topic khác) | gửi |
| 292 | 19590 | 2012 | bỏ |
| 315 | 21137 | 3559 | gửi |
| 342 | 22948 | 1811 | bỏ |

Cuộc gọi này giảm từ 4 lần `emoji/wave` xuống 2. Ba cuộc gọi `video_effects` còn lại không đổi, vì các lần gửi
cùng topic đều cách nhau hơn 3 s. Tính trên cả trace là từ 16 POST còn 14.

## 6. Ảnh hưởng và hạn chế

- Body, URL, header `Idempotency-Key` gửi MF không đổi. Profile không bật (cửa sổ 0) giữ nguyên hành vi.
- Hai tay giơ hai cử chỉ khác nhau xen kẽ vẫn gửi đủ, vì mỗi lần đều khác lần gửi trước.
- Khi ctrl-result tạo lại sink thì trạng thái mất, nên có thể gửi thêm một lần. Bước chống trùng event hiện có
  cũng bị như vậy.
- Không giải quyết các mục khác đang mở: chặn đầu hàng theo shard, POST lại khi 4xx (bước chống trùng event),
  log Info theo frame, đóng body khi chưa đọc.

## 7. Kiểm thử tự động (viết trước, đang đỏ)

`internal/result/gesture_keyword_window_test.go`:

| Test | Kiểm | Trước khi code |
| --- | --- | --- |
| `TestGestureKeywordSameTopicWindowSkipsRepeatsAndSendsChanges` | trùng trong cửa sổ thì bỏ; biên 2999/3000 ms; A → B → A; body gửi MF | đỏ |
| `TestGestureKeywordSameTopicSuppressedEventIsNotSentLate` | event bị bỏ còn hiệu lực sau cửa sổ thì không gửi muộn | đỏ |
| `TestGestureKeywordSameTopicWindowDisabledKeepsEveryEvent` | cửa sổ 0 giữ hành vi cũ; mặc định code là 0 | giữ hành vi cũ |
| `TestGestureKeywordSameTopicFailedSendDoesNotSuppress` | 503 và 404 không là mốc; lần 2xx sau mới là mốc | đỏ |
| `TestGestureKeywordSameTopicComparesLabelAndInfo` | cùng `topic_info` khác `topic_label` thì gửi; Wave và Open_Palm cùng `emoji/wave` thì bỏ | đỏ |
| `TestGestureKeywordSameTopicNegativeElapsedSends` | elapsed âm thì gửi | giữ quyết định elapsed âm |
| `TestGestureKeywordSameTopicWindowRealTraceWave` | phát lại 96 snapshot thật (frame 255–350): tắt thì POST ở frame 262, 292, 315, 342 (khớp production); 3000 ms thì ở 262, 315 | tắt: xanh; 3000 ms: đỏ |

Dữ liệu `internal/result/testdata/gesture_keyword_trace_20261208_wave.json` được trích từ log debug
`keyword: source details` của trace. Các định danh cuộc gọi (`media_epoch`, `recognizer_epoch`, `response_id`)
đã được thay bằng hằng.

`internal/config/gesture_keyword_test.go`, `TestGestureKeywordSameTopicWindowConfig`: mặc định 0; profile IMS
3000; 0, 2500, 60000 tới được sink; -1 và 60001 bị từ chối.

Trước khi code, hai package không biên dịch được vì `SameTopicWindowMs` chưa tồn tại. Khi chỉ thêm trường
(chưa có logic), các test đỏ phải đỏ ở bước so kết quả, không phải ở bước biên dịch.

Đã chạy 2026-12-09 (WSL, CGO; trường được thêm vào một bản sao để thử, không sửa repo):
- **Repo hiện tại:** `internal/result` và `internal/config` không biên dịch được (`SameTopicWindowMs undefined`),
  như kỳ vọng.
- **Chỉ thêm trường:** `go vet` không báo gì, gofmt không lệch.
  - 5 test hành vi đỏ ở bước so kết quả. Ví dụ "bước 2: MF nhận 2 POST, muốn 1"; trace 3000 ms:
    "POST ở frame [262 292 315 342], muốn [262 315]".
  - Test cấu hình đỏ vì "profile IMS same_topic_window_ms = 0, muốn 3000".
  - Các test xanh:
    - test cửa sổ 0;
    - test elapsed âm;
    - phần "tắt" của bản phát lại trace: ra đúng frame 262, 292, 315, 342 như production, chứng tỏ dữ liệu
      phát lại trung thực.
  - Các test cũ của hai package vẫn pass.

## 8. Kết quả kiểm chứng

Chạy ngày 2026-12-09 trên WSL (Go 1.26.4, CGO):

- gofmt không lệch (đã kiểm bản LF của 3 file Go đã sửa); `go vet ./...` không báo gì.
- 7 test `SameTopic` trong `internal/result` và `TestGestureKeywordSameTopicWindowConfig` đều pass.
- `go test ./...`: cả 22 package pass.
- `go test -race -count=3` cho `internal/result` và `internal/config` pass.
- Log thật khi phát lại trace với cửa sổ 3000 ms (test probe tạm, không thêm vào repo):

| Frame | Log | `elapsed_ms` |
| --- | --- | --- |
| 262 | `keyword: sending` / `delivered` (Wave → emoji/wave) | — |
| 292 | `keyword: skipped`, `reason: same_topic_within_window` | 2012 |
| 293 | `keyword: skipped`, `reason: duplicate_event` (event bị bỏ đã được ghi nhớ) | — |
| 315 | `keyword: sending` / `delivered` (Open_Palm → emoji/wave) | — |
| 342 | `keyword: skipped`, `reason: same_topic_within_window` | 1811 |

  MF nhận 2 POST thay vì 4. Mỗi event bị bỏ chỉ có 1 dòng `same_topic_within_window`.
- Profile IMS nạp được với `same_topic_window_ms: 3000` (test cấu hình); -1 và 60001 bị `config.Load` từ chối.

Chưa chạy E2E với AI thật và MF thật.

## 9. File sẽ sửa khi code

| File | Thay đổi |
| --- | --- |
| `internal/result/gesture_keyword.go` | trường cấu hình, validate, trạng thái lần gửi trước, bước lọc, log |
| `config/gateway-video-ims.yaml` | `same_topic_window_ms: 3000` + chú thích |
| `docs/video-testing.md` | bảng tham số `gesture_keywords` + đoạn hành vi |
| `docs/callback.md` | mục Gesture → keyword |
| `docs/thiet-ke-e2e-gesture-segmentation-keyword.md` | phần chuẩn hoá keyword tại RTPGW |
