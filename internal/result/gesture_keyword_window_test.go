package result

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"media-ai-gateway/internal/pipeline"
)

// Cửa sổ cùng topic (callback.gesture_keywords.same_topic_window_ms, docs/giai-phap-keyword-cung-topic.md):
// keyword trùng cặp (topic_label, topic_info) với lần gửi gần nhất được MF trả 2xx, cách chưa tới cửa sổ
// (theo timestamp_ms của snapshot), thì không gửi. Topic khác lần trước thì gửi ngay.

// keywordRecorder ghi lại mọi POST keyword MF nhận (kể cả lần bị trả lỗi).
type keywordRecorder struct {
	mu     sync.Mutex
	bodies []Keyword
	status atomic.Int32 // HTTP status MF trả; 0 = 200
}

func newKeywordRecorder(t *testing.T) (*keywordRecorder, *keywordH2CServer) {
	t.Helper()
	rec := &keywordRecorder{}
	srv := newKeywordH2CServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var k Keyword
		if err := json.NewDecoder(r.Body).Decode(&k); err != nil {
			t.Error(err)
		}
		rec.mu.Lock()
		rec.bodies = append(rec.bodies, k)
		rec.mu.Unlock()
		if s := rec.status.Load(); s != 0 {
			w.WriteHeader(int(s))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	return rec, srv
}

func (r *keywordRecorder) posts() []Keyword {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.bodies)
}

// sameTopicSink: sink keyword với cửa sổ cùng topic windowMs (0 = tắt), mapping ghi đè lên bảng mặc định.
func sameTopicSink(srv *keywordH2CServer, windowMs int64, mapping map[string]Keyword) *HTTPCallbackSink {
	cfg := DefaultGestureKeywordConfig()
	cfg.Mode = "keyword"
	cfg.SameTopicWindowMs = windowMs
	for gesture, keyword := range mapping {
		cfg.Mapping[gesture] = keyword
	}
	return srv.newSink(srv.URL, time.Second, 0).WithGestureKeywords(cfg)
}

// ongoingSnapshot: event bắt đầu ở startedMs và vẫn còn hiệu lực ở snapshot ms (AI giữ active_reaction).
func ongoingSnapshot(label, event string, startedMs, ms int64) pipeline.RecognitionResult {
	r := keywordSnapshot(label, event, ms)
	a := r.GestureResult.Hands[0].ActiveReaction
	a.StartedAtMs, a.ValidUntilMs = startedMs, ms+500
	return r
}

type windowStep struct {
	r    pipeline.RecognitionResult
	want int // số POST MF đã nhận sau bước này
	note string
}

func runWindowSteps(t *testing.T, sink *HTTPCallbackSink, rec *keywordRecorder, steps []windowStep) {
	t.Helper()
	for i, step := range steps {
		if err := sink.Send(context.Background(), step.r); err != nil {
			t.Fatalf("bước %d (%s): %v", i+1, step.note, err)
		}
		if got := len(rec.posts()); got != step.want {
			t.Fatalf("bước %d (%s): MF nhận %d POST, muốn %d", i+1, step.note, got, step.want)
		}
	}
}

func TestGestureKeywordSameTopicWindowSkipsRepeatsAndSendsChanges(t *testing.T) {
	rec, srv := newKeywordRecorder(t)
	sink := sameTopicSink(srv, 3000, nil)
	runWindowSteps(t, sink, rec, []windowStep{
		{keywordSnapshot("Wave", "w1", 0), 1, "lần đầu: gửi"},
		{keywordSnapshot("Wave", "w2", 2000), 1, "cùng topic, cách 2000 ms < 3000: bỏ"},
		{keywordSnapshot("Wave", "w3", 2999), 1, "sát biên 2999 ms: vẫn bỏ"},
		{keywordSnapshot("Wave", "w4", 3000), 2, "đủ 3000 ms kể từ lần gửi trước: gửi"},
		{keywordSnapshot("Thumb_Up", "t1", 3500), 3, "topic khác: gửi ngay"},
		{keywordSnapshot("Wave", "w5", 3600), 4, "khác lần gửi trước (approve): gửi dù wave vừa gửi 600 ms trước"},
		{keywordSnapshot("Wave", "w6", 3700), 4, "trùng lần gửi trước (congrat lúc 3600): bỏ"},
	})
	want := []Keyword{{"EMOTION", "congrat"}, {"EMOTION", "congrat"}, {"EMOTION", "approve"}, {"EMOTION", "congrat"}}
	if got := rec.posts(); !slices.Equal(got, want) {
		t.Fatalf("body gửi MF = %v, muốn %v", got, want)
	}
}

// Event bị bỏ được ghi nhớ: hết cửa sổ mà event đó vẫn còn hiệu lực thì cũng không gửi muộn.
func TestGestureKeywordSameTopicSuppressedEventIsNotSentLate(t *testing.T) {
	rec, srv := newKeywordRecorder(t)
	sink := sameTopicSink(srv, 3000, nil)
	runWindowSteps(t, sink, rec, []windowStep{
		{keywordSnapshot("Wave", "w1", 0), 1, "lần đầu: gửi"},
		{keywordSnapshot("Wave", "w2", 1000), 1, "trong cửa sổ: bỏ w2"},
		{ongoingSnapshot("Wave", "w2", 1000, 3500), 1, "w2 còn hiệu lực sau khi hết cửa sổ: không gửi muộn"},
		{keywordSnapshot("Wave", "w3", 4000), 2, "event mới, đã hết cửa sổ: gửi"},
	})
}

// same_topic_window_ms = 0 (mặc định code): hành vi như trước, mỗi event mới một POST.
func TestGestureKeywordSameTopicWindowDisabledKeepsEveryEvent(t *testing.T) {
	if DefaultGestureKeywordConfig().SameTopicWindowMs != 0 {
		t.Fatal("mặc định trong code phải là 0 (tắt)")
	}
	rec, srv := newKeywordRecorder(t)
	sink := sameTopicSink(srv, 0, nil)
	runWindowSteps(t, sink, rec, []windowStep{
		{keywordSnapshot("Wave", "w1", 0), 1, "event 1"},
		{keywordSnapshot("Wave", "w2", 100), 2, "event 2 cùng topic: vẫn gửi khi tắt"},
	})
}

// Chỉ lần gửi MF trả 2xx mới là mốc của cửa sổ; gửi lỗi (5xx/timeout hết retry, 4xx) không chặn lần sau.
func TestGestureKeywordSameTopicFailedSendDoesNotSuppress(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			rec, srv := newKeywordRecorder(t)
			sink := sameTopicSink(srv, 3000, nil)
			rec.status.Store(int32(status))
			if err := sink.Send(context.Background(), keywordSnapshot("Wave", "w1", 0)); err == nil {
				t.Fatal("MF trả lỗi nhưng Send không báo lỗi")
			}
			rec.status.Store(0)
			runWindowSteps(t, sink, rec, []windowStep{
				{keywordSnapshot("Wave", "w2", 500), 2, "lần trước lỗi: vẫn gửi"},
				{keywordSnapshot("Wave", "w3", 1500), 2, "mốc là lần 2xx lúc 500 ms: bỏ"},
			})
		})
	}
}

// So cả cặp (topic_label, topic_info). Hai cử chỉ khác nhau mà cùng cặp (profile IMS: Wave và Open_Palm
// cùng emoji/wave) thì tính là cùng topic.
func TestGestureKeywordSameTopicComparesLabelAndInfo(t *testing.T) {
	rec, srv := newKeywordRecorder(t)
	sink := sameTopicSink(srv, 3000, map[string]Keyword{
		"Thumb_Up": {"emoji", "like"}, "Victory": {"EMOTION", "like"},
		"Wave": {"emoji", "wave"}, "Open_Palm": {"emoji", "wave"},
	})
	runWindowSteps(t, sink, rec, []windowStep{
		{keywordSnapshot("Thumb_Up", "t1", 0), 1, "emoji/like"},
		{keywordSnapshot("Victory", "v1", 100), 2, "EMOTION/like: cùng topic_info, khác topic_label → gửi"},
		{keywordSnapshot("Wave", "w1", 200), 3, "emoji/wave"},
		{keywordSnapshot("Open_Palm", "", 300), 3, "Open_Palm mẫu 1"},
		{keywordSnapshot("Open_Palm", "", 400), 3, "Open_Palm mẫu 2"},
		{keywordSnapshot("Open_Palm", "", 500), 3, "Open_Palm xác nhận → emoji/wave, trùng Wave 300 ms trước: bỏ"},
	})
}

// Thời gian lùi (elapsed âm, vd đổi recognizer epoch) coi như đã hết cửa sổ: gửi, không chặn mãi.
func TestGestureKeywordSameTopicNegativeElapsedSends(t *testing.T) {
	rec, srv := newKeywordRecorder(t)
	sink := sameTopicSink(srv, 3000, nil)
	restarted := keywordSnapshot("Wave", "w2", 100)
	restarted.GestureResult.RecognizerEpoch = "recognizer-2"
	restarted.GestureResult.ResponseID = "recognizer-2/100"
	runWindowSteps(t, sink, rec, []windowStep{
		{keywordSnapshot("Wave", "w1", 5000), 1, "gửi lúc 5000 ms"},
		{restarted, 2, "scope mới, timestamp 100 < 5000: elapsed âm → gửi"},
	})
}

// Phát lại snapshot thật: trace server 2026-12-08 (data/trace/20261208083732_trace/gateway-real-ai.log), cuộc gọi
// video_effects có một bàn tay vẫy liên tục, frame 255–350 (định danh cuộc gọi đã thay bằng hằng). Production
// gửi 4 lần emoji/wave: Wave (AI) frame 262, 292; Open_Palm (gateway) frame 315, 342. Mapping như profile IMS.
func TestGestureKeywordSameTopicWindowRealTraceWave(t *testing.T) {
	raw, err := os.ReadFile("testdata/gesture_keyword_trace_20261208_wave.json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshots []pipeline.GestureFrameResult
	if err := json.Unmarshal(raw, &snapshots); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 96 {
		t.Fatalf("fixture có %d snapshot, muốn 96", len(snapshots))
	}
	imsWave := map[string]Keyword{"Wave": {"emoji", "wave"}, "Open_Palm": {"emoji", "wave"}}
	for _, tc := range []struct {
		name   string
		window int64
		want   []int64 // frame có POST
	}{
		{"tat_nhu_production", 0, []int64{262, 292, 315, 342}},
		// 292: 2012 ms sau 262 → bỏ; 315: 3559 ms sau 262 → gửi; 342: 1811 ms sau 315 → bỏ.
		{"cua_so_3000ms", 3000, []int64{262, 315}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec, srv := newKeywordRecorder(t)
			sink := sameTopicSink(srv, tc.window, imsWave)
			var frames []int64
			for i := range snapshots {
				g := snapshots[i]
				r := pipeline.RecognitionResult{SessionID: "trace-tcore", StreamID: "trace:tcore:video", Kind: "video_gesture",
					AIService:      "gesture_recognition",
					MediaResources: &pipeline.MediaResources{TAccess: &pipeline.MediaResource{ContextID: "ctx-trace", TerminationID: "16777254"}},
					GestureResult:  &g}
				before := len(rec.posts())
				if err := sink.Send(context.Background(), r); err != nil {
					t.Fatalf("frame %d: %v", g.FrameID, err)
				}
				if len(rec.posts()) > before {
					frames = append(frames, g.FrameID)
				}
			}
			if !slices.Equal(frames, tc.want) {
				t.Fatalf("POST ở frame %v, muốn %v", frames, tc.want)
			}
			for _, k := range rec.posts() {
				if k != (Keyword{"emoji", "wave"}) {
					t.Fatalf("body lạ: %+v", k)
				}
			}
		})
	}
}
