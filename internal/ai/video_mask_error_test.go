package ai

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"google.golang.org/grpc/codes"

	"media-ai-gateway/internal/pipeline"
)

// maskErrorResults: kết quả segmentation không dùng được — status "error" (mediapipe: JPEG lỗi), status "ok" mà
// không có rle_counts, và phản hồi mask không có mask.
func maskErrorResults() map[string]pipeline.RecognitionResult {
	return map[string]pipeline.RecognitionResult{
		"status_error": {Kind: "video_mask", VideoMask: &pipeline.VideoMask{FrameID: 1, Status: "error"}},
		"ok_empty_rle": {Kind: "video_mask", VideoMask: &pipeline.VideoMask{FrameID: 1, MaskWidth: 4, MaskHeight: 4, Status: "ok"}},
		"no_mask":      {Kind: "video_mask"},
	}
}

// Như gesture lỗi (TestVideoReconnect_GestureErrorResultsDoNotResetRetries): mask lỗi không chứng minh stream mở
// lại chạy được, nên không trả lại max_retry. Trước 2026-12-08 mỗi lần mở lại nhận một mask lỗi là đủ lượt retry
// mới — stream mở lại suốt cuộc gọi thay vì dừng retries_exhausted.
func TestVideoReconnect_MaskErrorResultsDoNotResetRetries(t *testing.T) {
	for name, errorResult := range maskErrorResults() {
		t.Run(name, func(t *testing.T) {
			logs := observeLogs(t)
			d := newFakeReconnectDialer()
			m, _, _ := openTestVideoStream(t, Config{MaxRetries: 1}, d)
			for incident := 0; incident < 2; incident++ {
				c := d.next(t)
				c.events <- fakeRecvEvent{r: errorResult}
				c.fail(codes.Internal)
			}
			if !waitUntil(2*time.Second, func() bool { return m.Count() == 0 }) {
				t.Fatalf("stream kept reopening on mask error results: dials=%d active=%d", d.dialCount(), m.Count())
			}
			if got := stopReasons(logs); len(got) != 1 || got[0] != videoStopRetriesExhausted || d.dialCount() != 2 {
				t.Fatalf("reasons=%v dials=%d, want [%s] after 2 dials", got, d.dialCount(), videoStopRetriesExhausted)
			}
		})
	}
}

// runRecv bỏ mask lỗi trước khi chọn mẫu log (log.video_results.every_n): kết quả lỗi không chiếm lượt mẫu, mẫu
// rơi vào kết quả dùng được. Mask lỗi đếm vào ai_result_errors_total và log Warn lần đầu mỗi lý do.
func TestVideoRecvDropsMaskErrorResultBeforeTraceSampling(t *testing.T) {
	logs := observeLogs(t)
	d := newFakeReconnectDialer()
	m, out, _ := openTestVideoStream(t, Config{MaxRetries: 1, ResultLogEveryN: 2}, d)
	c := d.next(t)
	for _, name := range []string{"status_error", "ok_empty_rle", "no_mask"} {
		c.events <- fakeRecvEvent{r: maskErrorResults()[name]}
	}
	valid := func(id int64) pipeline.RecognitionResult {
		return pipeline.RecognitionResult{Kind: "video_mask", VideoMask: &pipeline.VideoMask{FrameID: id, MaskWidth: 4, MaskHeight: 4,
			RLECounts: []uint32{16}, Status: "ok"}}
	}
	c.events <- fakeRecvEvent{r: valid(4)}
	c.events <- fakeRecvEvent{r: valid(5)}
	var got []pipeline.RecognitionResult
	for len(got) < 2 {
		select {
		case r := <-out:
			got = append(got, r)
		case <-time.After(2 * time.Second):
			t.Fatalf("forwarded %d results, want the 2 valid masks", len(got))
		}
	}
	select {
	case r := <-out:
		t.Fatalf("unexpected extra result %+v", r.VideoMask)
	case <-time.After(50 * time.Millisecond):
	}
	if got[0].VideoMask.FrameID != 4 || !got[0].LogTrace || got[1].VideoMask.FrameID != 5 || got[1].LogTrace {
		t.Fatalf("forwarded frame %d (trace %v), %d (trace %v); want 4 sampled (first result of the stream), 5 not",
			got[0].VideoMask.FrameID, got[0].LogTrace, got[1].VideoMask.FrameID, got[1].LogTrace)
	}
	if st := m.Stats(); st.ResultErrors != 3 || st.ResultsReceived != 5 || m.Count() != 1 {
		t.Fatalf("stats=%+v active=%d, want 3 result errors out of 5 and the stream still open", st, m.Count())
	}
	var levels []any
	for _, e := range dropLogs(logs) {
		levels = append(levels, e["level"])
	}
	if len(levels) != 3 || levels[0] != "warn" || levels[1] != "warn" || levels[2] != "warn" {
		t.Fatalf("drop log levels %v, want [warn warn warn] (three different reasons, each first at Warn)", levels)
	}
}

// Ở level info chỉ có Warn: nó phải đủ để chẩn đoán — lý do và nội dung lỗi của AI (trước khi runRecv bỏ mask lỗi,
// log Debug của coordinator có error_message). Mỗi lý do Warn lần đầu (lý do mới không bị che sau Warn trước, như
// Engine log theo nguyên nhân), lặp lại thì Debug; stream mở lại (có thể sang worker khác) Warn lại từ đầu.
func TestVideoResultErrorLogFieldsAndWarnAfterReopen(t *testing.T) {
	logs := observeLogs(t)
	d := newFakeReconnectDialer()
	openTestVideoStream(t, Config{MaxRetries: 3}, d)
	maskErr := func(frame int64) pipeline.RecognitionResult {
		return pipeline.RecognitionResult{Kind: "video_mask", VideoMask: &pipeline.VideoMask{FrameID: frame, Status: "error",
			ErrorMessage: "JPEG decode failed"}}
	}
	c := d.next(t)
	c.events <- fakeRecvEvent{r: maskErr(1)}
	c.events <- fakeRecvEvent{r: pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: &pipeline.GestureFrameResult{
		MediaEpoch: "media", RecognizerEpoch: "task", ResponseID: "task/x", FrameID: 2, OriginalWidth: 4, OriginalHeight: 4, Status: "error"}}}
	c.events <- fakeRecvEvent{r: maskErr(3)}
	c.fail(codes.Unavailable)
	c2 := d.next(t)
	c2.events <- fakeRecvEvent{r: maskErr(4)}
	want := []map[string]any{
		{"level": "warn", "reason": "mask status not ok", "error": "JPEG decode failed", "frame_id": float64(1)},
		{"level": "warn", "reason": "gesture status not ok", "frame_id": float64(2)},
		{"level": "debug", "reason": "mask status not ok", "frame_id": float64(3)},
		{"level": "warn", "reason": "mask status not ok", "frame_id": float64(4)},
	}
	// Chờ chính các dòng log: runRecv đếm ai_result_errors_total trước khi log.
	var got []map[string]any
	if !waitUntil(2*time.Second, func() bool { got = dropLogs(logs); return len(got) >= len(want) }) || len(got) != len(want) {
		t.Fatalf("got %d drop logs, want %d: %v", len(got), len(want), got)
	}
	for i, w := range want {
		for k, v := range w {
			if got[i][k] != v {
				t.Errorf("drop log %d: %s = %v, want %v (%v)", i, k, got[i][k], v, got[i])
			}
		}
	}
}

// Lý do trong log và điều kiện "kết quả lỗi" (đếm, không trả lại max_retry, không lấy mẫu) của runRecv.
func TestResultErrorReason(t *testing.T) {
	gesture := func(status, recognizerEpoch string) *pipeline.GestureFrameResult {
		return &pipeline.GestureFrameResult{MediaEpoch: "media", RecognizerEpoch: recognizerEpoch, ResponseID: "task/x", FrameID: 1,
			OriginalWidth: 4, OriginalHeight: 4, Status: status}
	}
	for _, tc := range []struct {
		name string
		r    pipeline.RecognitionResult
		want string
	}{
		{"gesture ok", pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: gesture("ok", "task")}, ""},
		{"gesture status error", pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: gesture("error", "task")}, "gesture status not ok"},
		{"gesture ok but malformed", pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: gesture("ok", "")}, "invalid gesture snapshot"},
		{"gesture kind without snapshot", pipeline.RecognitionResult{Kind: "video_gesture"}, "invalid gesture snapshot"},
		{"mask ok", pipeline.RecognitionResult{Kind: "video_mask", VideoMask: &pipeline.VideoMask{Status: "ok", RLECounts: []uint32{16}}}, ""},
		{"no mask", maskErrorResults()["no_mask"], "no mask"},
		{"mask status error", maskErrorResults()["status_error"], "mask status not ok"},
		{"mask ok without rle", maskErrorResults()["ok_empty_rle"], "empty rle_counts"},
	} {
		if got := resultErrorReason(&tc.r); got != tc.want {
			t.Errorf("%s: reason %q, want %q", tc.name, got, tc.want)
		}
	}
}

func dropLogs(s *logSink) []map[string]any {
	s.mu.Lock()
	data := append([]byte(nil), s.buf.Bytes()...)
	s.mu.Unlock()
	var out []map[string]any
	for _, line := range bytes.Split(data, []byte("\n")) {
		var e map[string]any
		if json.Unmarshal(line, &e) == nil && e["msg"] == "ai: video result error dropped" {
			out = append(out, e)
		}
	}
	return out
}
