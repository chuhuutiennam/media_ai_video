package ai

import (
	"context"
	"reflect"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"media-ai-gateway/internal/pipeline"
)

const videoResultLogMsg = "ai: video result received"

func observeVideoLogs(t *testing.T, level zapcore.Level) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(level)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	return logs
}

func logMask(frame int64) pipeline.RecognitionResult {
	return pipeline.RecognitionResult{SessionID: "call-tcore", StreamID: "call-tcore", Kind: "video_mask", IsFinal: true,
		VideoMask: &pipeline.VideoMask{FrameID: frame, RTPTimestamp: uint32(frame * 6000), MaskWidth: 4, MaskHeight: 2,
			RLECounts: []uint32{3, 5}, LatencyMs: 7.5, Status: "ok"}}
}

func logGesture(frame int64) pipeline.RecognitionResult {
	return pipeline.RecognitionResult{SessionID: "call-tcore", StreamID: "call:tcore:video", Kind: "video_gesture", AIService: "gesture_recognition",
		GestureResult: &pipeline.GestureFrameResult{MediaEpoch: "media", RecognizerEpoch: "rec", ResponseID: "rec/1", FrameID: frame,
			TimestampMs: frame * 33, OriginalWidth: 640, OriginalHeight: 480, Status: "ok",
			Hands: []pipeline.GestureHand{{TrackID: 1, RawLabel: "Thumb_Up", RawScore: 0.9, Center: []float64{0.5, 0.5},
				BBox: []float64{0.4, 0.4, 0.6, 0.6}, ActiveReaction: &pipeline.Reaction{EventID: "e1", Gesture: "Thumb_Up", EmojiKey: "like",
					StartedAtMs: frame * 33, ValidUntilMs: frame*33 + 1000}}}}}
}

// recvForLog chạy runRecv của một stream gọi thẳng worker trên các kết quả cho trước, trả các kết quả đã chuyển đi.
func recvForLog(t *testing.T, everyN int, aiService string, results ...pipeline.RecognitionResult) []pipeline.RecognitionResult {
	t.Helper()
	s := &VideoStream{SessionID: "call-tcore", StreamID: "call:tcore:video", aiService: aiService, cfg: Config{ResultLogEveryN: everyN}}
	out := make(chan pipeline.RecognitionResult, len(results))
	s.runRecv(context.Background(), &taskResultClient{results: results}, out)
	close(out)
	var got []pipeline.RecognitionResult
	for r := range out {
		got = append(got, r)
	}
	if len(got) != len(results) {
		t.Fatalf("forwarded %d of %d results", len(got), len(results))
	}
	return got
}

func tracedFrames(results []pipeline.RecognitionResult) []int64 {
	var frames []int64
	for _, r := range results {
		if r.LogTrace {
			frames = append(frames, pipeline.VideoResultFrameID(r))
		}
	}
	return frames
}

func loggedFrames(logs *observer.ObservedLogs) []int64 {
	var frames []int64
	for _, e := range logs.FilterMessage(videoResultLogMsg).All() {
		frames = append(frames, e.ContextMap()["frame_id"].(int64))
	}
	return frames
}

// every_n 0 (mặc định): không log, không đánh dấu kết quả nào, kể cả khi log ở mức debug.
func TestVideoResultLog_OffByDefault(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.DebugLevel)
	got := recvForLog(t, 0, "segmentation", logMask(1), logMask(2))
	if n := logs.FilterMessage(videoResultLogMsg).Len(); n != 0 {
		t.Fatalf("%d receive logs with every_n 0", n)
	}
	if frames := tracedFrames(got); len(frames) != 0 {
		t.Fatalf("traced frames %v with every_n 0", frames)
	}
}

func TestVideoResultLog_EveryResultAtDebug(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.DebugLevel)
	got := recvForLog(t, 1, "segmentation", logMask(1), logMask(2), logMask(3))
	if frames := loggedFrames(logs); !reflect.DeepEqual(frames, []int64{1, 2, 3}) {
		t.Fatalf("logged frames %v, want [1 2 3]", frames)
	}
	if frames := tracedFrames(got); !reflect.DeepEqual(frames, []int64{1, 2, 3}) {
		t.Fatalf("traced frames %v, want [1 2 3]", frames)
	}
	e := logs.FilterMessage(videoResultLogMsg).All()[0]
	if e.Level != zapcore.DebugLevel {
		t.Fatalf("level %v, want debug", e.Level)
	}
	f := e.ContextMap()
	for k, want := range map[string]any{"session_id": "call-tcore", "stream_id": "call:tcore:video", "ai_service": "segmentation",
		"kind": "video_mask", "result_no": uint64(1), "frame_id": int64(1), "rtp_timestamp": uint32(6000), "status": "ok",
		"mask_w": int32(4), "mask_h": int32(2), "rle_runs": int64(2), "ai_latency_ms": float32(7.5)} {
		if !reflect.DeepEqual(f[k], want) {
			t.Errorf("field %s = %#v, want %#v", k, f[k], want)
		}
	}
}

// Kết quả đầu tiên và mỗi N kết quả: N=3 trên 7 kết quả → kết quả 1, 4, 7. Cờ LogTrace đúng các kết quả đó.
func TestVideoResultLog_SamplesFirstAndEveryN(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.DebugLevel)
	var in []pipeline.RecognitionResult
	for f := int64(1); f <= 7; f++ {
		in = append(in, logMask(f))
	}
	got := recvForLog(t, 3, "segmentation", in...)
	if frames := loggedFrames(logs); !reflect.DeepEqual(frames, []int64{1, 4, 7}) {
		t.Fatalf("logged frames %v, want [1 4 7]", frames)
	}
	if frames := tracedFrames(got); !reflect.DeepEqual(frames, []int64{1, 4, 7}) {
		t.Fatalf("traced frames %v, want [1 4 7]", frames)
	}
	var nos []uint64
	for _, e := range logs.FilterMessage(videoResultLogMsg).All() {
		nos = append(nos, e.ContextMap()["result_no"].(uint64))
	}
	if !reflect.DeepEqual(nos, []uint64{1, 4, 7}) {
		t.Fatalf("result_no %v, want [1 4 7]", nos)
	}
}

func TestVideoResultLog_GestureFields(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.DebugLevel)
	recvForLog(t, 1, "gesture_recognition", logGesture(5))
	entries := logs.FilterMessage(videoResultLogMsg).All()
	if len(entries) != 1 {
		t.Fatalf("got %d receive logs, want 1", len(entries))
	}
	f := entries[0].ContextMap()
	for k, want := range map[string]any{"ai_service": "gesture_recognition", "kind": "video_gesture", "frame_id": int64(5),
		"response_id": "rec/1", "timestamp_ms": int64(165), "status": "ok", "hands": int64(1),
		"labels": []any{"Thumb_Up"}, "reactions": []any{"Thumb_Up"}} {
		if !reflect.DeepEqual(f[k], want) {
			t.Errorf("field %s = %#v, want %#v", k, f[k], want)
		}
	}
}

// Nhánh AI Engine: một stream mang cả mask và gesture; đếm mẫu riêng từng loại để mỗi loại đều có kết quả đầu tiên.
func TestVideoResultLog_SourceStreamCountsPerTask(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.DebugLevel)
	masks, gestures := make(chan pipeline.RecognitionResult, 8), make(chan pipeline.RecognitionResult, 8)
	s := &VideoStream{SessionID: "call-tcore", StreamID: "call:tcore:video", aiService: "source", sourceMode: true,
		gestureResultOut: gestures, cfg: Config{ResultLogEveryN: 2}}
	var in []pipeline.RecognitionResult
	for f := int64(1); f <= 3; f++ {
		m := logMask(f)
		m.AIService = "segmentation"
		in = append(in, m, logGesture(f))
	}
	s.runRecv(context.Background(), &taskResultClient{results: in}, masks)
	got := map[string][]int64{}
	for _, e := range logs.FilterMessage(videoResultLogMsg).All() {
		f := e.ContextMap()
		got[f["ai_service"].(string)] = append(got[f["ai_service"].(string)], f["frame_id"].(int64))
	}
	want := map[string][]int64{"segmentation": {1, 3}, "gesture_recognition": {1, 3}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("logged frames per task %v, want %v", got, want)
	}
}

// Production chạy level info: không in dòng nào. Cờ LogTrace vẫn theo every_n (log HTTP cũng ở mức debug nên cũng không in).
func TestVideoResultLog_InfoLevelPrintsNothing(t *testing.T) {
	logs := observeVideoLogs(t, zapcore.InfoLevel)
	got := recvForLog(t, 1, "segmentation", logMask(1), logMask(2))
	if n := logs.FilterMessage(videoResultLogMsg).Len(); n != 0 {
		t.Fatalf("%d receive logs at info level", n)
	}
	if frames := tracedFrames(got); !reflect.DeepEqual(frames, []int64{1, 2}) {
		t.Fatalf("traced frames %v, want [1 2]", frames)
	}
}
