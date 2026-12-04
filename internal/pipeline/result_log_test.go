package pipeline

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.uber.org/zap/zapcore"
)

func logFieldMap(r RecognitionResult) map[string]any {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range VideoResultLogFields(r) {
		f.AddTo(enc)
	}
	return enc.Fields
}

// Tóm tắt mask cho log: định danh frame + kích thước, không có mảng RLE.
func TestVideoResultLogFields_Mask(t *testing.T) {
	r := RecognitionResult{Kind: "video_mask", VideoMask: &VideoMask{FrameID: 7, RTPTimestamp: 6300, MaskWidth: 4, MaskHeight: 2,
		RLECounts: []uint32{3, 5}, LatencyMs: 7.5, Status: "error", ErrorMessage: "boom"}}
	want := map[string]any{"frame_id": int64(7), "rtp_timestamp": uint32(6300), "status": "error", "error": "boom",
		"mask_w": int32(4), "mask_h": int32(2), "rle_runs": int64(2), "ai_latency_ms": float32(7.5)}
	if got := logFieldMap(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("mask fields = %#v\nwant %#v", got, want)
	}
	if got := VideoResultFrameID(r); got != 7 {
		t.Fatalf("frame id = %d, want 7", got)
	}
}

// Tóm tắt gesture: số tay, nhãn thô và reaction đang hoạt động, không có toạ độ.
func TestVideoResultLogFields_Gesture(t *testing.T) {
	r := RecognitionResult{Kind: "video_gesture", GestureResult: &GestureFrameResult{ResponseID: "rec/31", FrameID: 31, RTPTimestamp: 900,
		TimestampMs: 2176, Status: "ok", Hands: []GestureHand{
			{TrackID: 1, RawLabel: "Thumb_Up", ActiveReaction: &Reaction{EventID: "e1", Gesture: "Thumb_Up"}},
			{TrackID: 2, RawLabel: "None"},
		}}}
	want := map[string]any{"frame_id": int64(31), "response_id": "rec/31", "rtp_timestamp": uint32(900), "timestamp_ms": int64(2176),
		"status": "ok", "hands": int64(2), "labels": []any{"Thumb_Up", "None"}, "reactions": []any{"Thumb_Up"}}
	if got := logFieldMap(r); !reflect.DeepEqual(got, want) {
		t.Fatalf("gesture fields = %#v\nwant %#v", got, want)
	}
	if got := VideoResultFrameID(r); got != 31 {
		t.Fatalf("frame id = %d, want 31", got)
	}
}

func TestVideoResultLogFields_NonVideo(t *testing.T) {
	r := RecognitionResult{Kind: "transcript", Text: "xin chào"}
	if got := logFieldMap(r); len(got) != 0 {
		t.Fatalf("non-video fields = %#v, want none", got)
	}
	if got := VideoResultFrameID(r); got != 0 {
		t.Fatalf("frame id = %d, want 0", got)
	}
}

// LogTrace chỉ dùng nội bộ để ghép log; không được xuất hiện trong body gửi MF.
func TestRecognitionResult_LogTraceNotSerialized(t *testing.T) {
	body, err := json.Marshal(RecognitionResult{Kind: "video_mask", LogTrace: true, VideoMask: &VideoMask{FrameID: 1, Status: "ok"}})
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.ToLower(string(body)); strings.Contains(s, "logtrace") || strings.Contains(s, "log_trace") {
		t.Fatalf("LogTrace leaked into JSON: %s", body)
	}
}
