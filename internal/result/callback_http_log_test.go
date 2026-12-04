package result

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"media-ai-gateway/internal/pipeline"
)

const (
	httpLogRequest  = "callback: http request"
	httpLogResponse = "callback: http response"
	httpLogError    = "callback: http error"
)

func observeHTTPLogs(t *testing.T, level zapcore.Level) *observer.ObservedLogs {
	t.Helper()
	core, logs := observer.New(level)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	return logs
}

// mfRecorder: MF giả (HTTP/2 thật qua net.Pipe), trả lần lượt các status cho trước rồi 200, giữ body đã nhận.
type mfRecorder struct {
	mu       sync.Mutex
	statuses []int
	bodies   [][]byte
}

func (m *mfRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	m.mu.Lock()
	m.bodies = append(m.bodies, body)
	status := http.StatusOK
	if len(m.statuses) > 0 {
		status, m.statuses = m.statuses[0], m.statuses[1:]
	}
	m.mu.Unlock()
	w.WriteHeader(status)
}

func (m *mfRecorder) body(i int) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bodies[i]
}

func newLoggedSink(t *testing.T, mf *mfRecorder, retries int, cfg HTTPLogConfig) *HTTPCallbackSink {
	t.Helper()
	srv := newKeywordH2CServer(mf)
	t.Cleanup(srv.Close)
	sink := srv.newSink(srv.URL+"/callback", time.Second, retries).WithHTTPLog(cfg)
	sink.RetryBackoff = time.Millisecond
	return sink
}

func tracedMask(frame int64) pipeline.RecognitionResult {
	return pipeline.RecognitionResult{SessionID: "call-tcore", StreamID: "call-tcore", SourceType: "raw_rtp", Kind: "video_mask", IsFinal: true,
		LogTrace: true, MediaResources: &pipeline.MediaResources{TAccess: &pipeline.MediaResource{ContextID: "ctx-1", TerminationID: "term-1"}},
		VideoMask: &pipeline.VideoMask{FrameID: frame, RTPTimestamp: 6000, MaskWidth: 4, MaskHeight: 2, RLECounts: []uint32{3, 5}, LatencyMs: 7.5, Status: "ok"}}
}

var compactLog = HTTPLogConfig{Enabled: true, Body: "compact", BodyMaxBytes: 4096}

func onlyEntry(t *testing.T, logs *observer.ObservedLogs, msg string) map[string]any {
	t.Helper()
	entries := logs.FilterMessage(msg).All()
	if len(entries) != 1 {
		t.Fatalf("%q: got %d entries, want 1; all logs %+v", msg, len(entries), logs.All())
	}
	if entries[0].Level != zapcore.DebugLevel {
		t.Fatalf("%q at level %v, want debug", msg, entries[0].Level)
	}
	return entries[0].ContextMap()
}

func checkFields(t *testing.T, msg string, got, want map[string]any) {
	t.Helper()
	for k, w := range want {
		if !reflect.DeepEqual(got[k], w) {
			t.Errorf("%s: field %s = %#v, want %#v", msg, k, got[k], w)
		}
	}
}

func TestCallbackHTTPLog_CompactMaskRequestAndResponse(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.DebugLevel)
	mf := &mfRecorder{}
	sink := newLoggedSink(t, mf, 0, compactLog)
	if err := sink.Send(context.Background(), tracedMask(3)); err != nil {
		t.Fatal(err)
	}
	sent := mf.body(0)
	req := onlyEntry(t, logs, httpLogRequest)
	checkFields(t, httpLogRequest, req, map[string]any{"session_id": "call-tcore", "event_type": "video.mask.result", "method": "POST",
		"url": "http://mf.test/callback", "attempt": int64(1), "body_bytes": int64(len(sent)), "frame_id": int64(3),
		"status": "ok", "mask_w": int32(4), "mask_h": int32(2), "rle_runs": int64(2), "context_id": "ctx-1", "termination_id": "term-1"})
	if _, ok := req["body"]; ok {
		t.Error("compact must not log the raw body")
	}
	resp := onlyEntry(t, logs, httpLogResponse)
	checkFields(t, httpLogResponse, resp, map[string]any{"session_id": "call-tcore", "event_type": "video.mask.result", "frame_id": int64(3),
		"attempt": int64(1), "status": int64(200), "protocol": "HTTP/2.0"})
	if ms, ok := resp["elapsed_ms"].(float64); !ok || ms < 0 {
		t.Errorf("elapsed_ms = %#v, want float64 >= 0", resp["elapsed_ms"])
	}
	if s := strings.ToLower(string(sent)); strings.Contains(s, "logtrace") || strings.Contains(s, "log_trace") {
		t.Fatalf("LogTrace leaked to MF: %s", sent)
	}
}

// Chỉ kết quả được chọn mẫu (LogTrace) và khi bật log HTTP; ngoài ra không log gì.
func TestCallbackHTTPLog_OnlyTracedResultsWhenEnabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cfg   HTTPLogConfig
		trace bool
	}{
		{"not traced", compactLog, false},
		{"disabled", HTTPLogConfig{Body: "compact", BodyMaxBytes: 4096}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := observeHTTPLogs(t, zapcore.DebugLevel)
			mf := &mfRecorder{}
			r := tracedMask(1)
			r.LogTrace = tc.trace
			if err := newLoggedSink(t, mf, 0, tc.cfg).Send(context.Background(), r); err != nil {
				t.Fatal(err)
			}
			if n := logs.FilterMessage(httpLogRequest).Len() + logs.FilterMessage(httpLogResponse).Len(); n != 0 {
				t.Fatalf("%d HTTP log lines, want 0", n)
			}
		})
	}
}

func TestCallbackHTTPLog_BodyModes(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cfg           HTTPLogConfig
		wantBodyBytes int // -1 = không có trường body; 0 = cả body
		wantTruncated bool
		wantSummary   bool
	}{
		{"none", HTTPLogConfig{Enabled: true, Body: "none", BodyMaxBytes: 4096}, -1, false, false},
		{"compact", compactLog, -1, false, true},
		{"full", HTTPLogConfig{Enabled: true, Body: "full", BodyMaxBytes: 4096}, 0, false, false},
		{"full truncated", HTTPLogConfig{Enabled: true, Body: "full", BodyMaxBytes: 20}, 20, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := observeHTTPLogs(t, zapcore.DebugLevel)
			mf := &mfRecorder{}
			if err := newLoggedSink(t, mf, 0, tc.cfg).Send(context.Background(), tracedMask(9)); err != nil {
				t.Fatal(err)
			}
			sent := string(mf.body(0))
			req := onlyEntry(t, logs, httpLogRequest)
			if req["frame_id"] != int64(9) {
				t.Errorf("frame_id = %#v, want 9 in every mode", req["frame_id"])
			}
			body, hasBody := req["body"].(string)
			switch {
			case tc.wantBodyBytes < 0 && hasBody:
				t.Errorf("unexpected body field %q", body)
			case tc.wantBodyBytes == 0 && body != sent:
				t.Errorf("body = %q, want full body %q", body, sent)
			case tc.wantBodyBytes > 0 && (len(body) != tc.wantBodyBytes || !strings.HasPrefix(sent, body)):
				t.Errorf("body = %q, want first %d bytes of %q", body, tc.wantBodyBytes, sent)
			}
			if _, truncated := req["body_truncated"]; truncated != tc.wantTruncated {
				t.Errorf("body_truncated present = %v, want %v", truncated, tc.wantTruncated)
			}
			if _, summary := req["mask_w"]; summary != tc.wantSummary {
				t.Errorf("summary fields present = %v, want %v", summary, tc.wantSummary)
			}
		})
	}
}

// Mỗi lần thử có một cặp request/response riêng: 503 rồi 200.
func TestCallbackHTTPLog_RetryLogsEachAttempt(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.DebugLevel)
	mf := &mfRecorder{statuses: []int{http.StatusServiceUnavailable}}
	if err := newLoggedSink(t, mf, 1, compactLog).Send(context.Background(), tracedMask(2)); err != nil {
		t.Fatal(err)
	}
	var attempts []int64
	for _, e := range logs.FilterMessage(httpLogRequest).All() {
		attempts = append(attempts, e.ContextMap()["attempt"].(int64))
	}
	var statuses []int64
	for _, e := range logs.FilterMessage(httpLogResponse).All() {
		statuses = append(statuses, e.ContextMap()["status"].(int64))
	}
	if !reflect.DeepEqual(attempts, []int64{1, 2}) || !reflect.DeepEqual(statuses, []int64{503, 200}) {
		t.Fatalf("attempts %v statuses %v, want [1 2] [503 200]", attempts, statuses)
	}
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("connection refused")
}

func TestCallbackHTTPLog_NetworkError(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.DebugLevel)
	sink := (&HTTPCallbackSink{URL: "http://mf.test/callback", RetryBackoff: time.Millisecond,
		client: &http.Client{Transport: failingTransport{}}}).WithHTTPLog(compactLog)
	if err := sink.Send(context.Background(), tracedMask(4)); err == nil {
		t.Fatal("want delivery error")
	}
	f := onlyEntry(t, logs, httpLogError)
	checkFields(t, httpLogError, f, map[string]any{"session_id": "call-tcore", "event_type": "video.mask.result", "frame_id": int64(4), "attempt": int64(1)})
	if msg, _ := f["error"].(string); !strings.Contains(msg, "connection refused") {
		t.Errorf("error = %#v, want transport error", f["error"])
	}
	if n := logs.FilterMessage(httpLogResponse).Len(); n != 0 {
		t.Fatalf("%d response logs without a response", n)
	}
}

// Gesture gửi theo callback thường (không phải keyword): tóm tắt có response_id, số tay, reaction.
func TestCallbackHTTPLog_LegacyGestureCompact(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.DebugLevel)
	r := keywordSnapshot("Wave", "event-1", 100)
	r.LogTrace = true
	if err := newLoggedSink(t, &mfRecorder{}, 0, compactLog).Send(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	checkFields(t, httpLogRequest, onlyEntry(t, logs, httpLogRequest), map[string]any{"event_type": "video.gesture.result",
		"frame_id": int64(101), "response_id": "recognizer/100", "hands": int64(1), "reactions": []any{"Wave"}, "context_id": "ctx-001"})
}

// Chế độ keyword giữ log riêng (keyword: http request/response); không thêm log callback.
func TestCallbackHTTPLog_KeywordPathUnchanged(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.DebugLevel)
	cfg := DefaultGestureKeywordConfig()
	cfg.Mode = "keyword"
	r := keywordSnapshot("Wave", "event-1", 100)
	r.LogTrace = true
	if err := newLoggedSink(t, &mfRecorder{}, 0, compactLog).WithGestureKeywords(cfg).Send(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	if n := logs.FilterMessage(httpLogRequest).Len() + logs.FilterMessage(httpLogResponse).Len(); n != 0 {
		t.Fatalf("%d callback HTTP logs on keyword path", n)
	}
	if n := logs.FilterMessage("keyword: http request").Len(); n != 1 {
		t.Fatalf("keyword: http request = %d, want 1", n)
	}
}

func TestCallbackHTTPLog_InfoLevelPrintsNothing(t *testing.T) {
	logs := observeHTTPLogs(t, zapcore.InfoLevel)
	if err := newLoggedSink(t, &mfRecorder{}, 0, HTTPLogConfig{Enabled: true, Body: "full", BodyMaxBytes: 4096}).
		Send(context.Background(), tracedMask(1)); err != nil {
		t.Fatal(err)
	}
	if n := logs.Len(); n != 0 {
		t.Fatalf("%d log lines at info level: %+v", n, logs.All())
	}
}
