package coordinator

import (
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"media-ai-gateway/internal/ai"
	"media-ai-gateway/internal/pipeline"
	"media-ai-gateway/internal/result"
	"media-ai-gateway/internal/session"
)

// framesOf: frame_id của các dòng log, đã sắp xếp — dispatcher gửi mask song song (nhiều worker,
// không giữ thứ tự) nên thứ tự dòng request/response không cố định.
func framesOf(logs *observer.ObservedLogs, msg string) []int64 {
	var frames []int64
	for _, e := range logs.FilterMessage(msg).All() {
		frames = append(frames, e.ContextMap()["frame_id"].(int64))
	}
	slices.Sort(frames)
	return frames
}

// log.video_results every_n 2 trên toàn chuỗi: AI → pumpResults → dispatcher → MF (HTTP/2).
// Kết quả 1 và 3 có đủ ba dòng (nhận từ AI, request, response) cùng frame_id; kết quả 2 không có dòng nào,
// nhưng MF vẫn nhận đủ 3 callback.
func TestVideoResultLogTracesSampledResultsToMF(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	coord, pool, _ := newVideoStack(t)
	coord.cfg.CallbackHTTPLog = result.HTTPLogConfig{Enabled: true, Body: "compact", BodyMaxBytes: 4096}
	dialer := &isolatedTaskDialer{clients: make(map[string]*fakeVideoClient), tasks: make(map[string][]string)}
	coord.WithVideo(pool, ai.NewVideoManager(ai.Config{MaxActiveStreams: 4, ResultLogEveryN: 2}, dialer))
	callbacks := make(chan struct{}, 8)
	server := newH2CTestServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		callbacks <- struct{}{}
	}))
	defer server.Close()

	mgr := newVideoMgr()
	sess, err := mgr.Create(session.SessionConfig{ID: "trace-mask", SourceType: "raw_rtp", Task: "change_background", VideoAITask: "video_segment",
		VideoEnabled: true, CallbackURL: server.URL, VideoInferWidth: 64, VideoInferHeight: 64, VideoInferFPS: 5})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(sess.ID)
	if _, err = coord.Start(sess); err != nil {
		t.Fatal(err)
	}
	if err = coord.StartVideo(sess); err != nil {
		t.Fatal(err)
	}
	dialer.mu.Lock()
	client := dialer.clients[sess.ID]
	dialer.mu.Unlock()
	for f := int64(1); f <= 3; f++ {
		client.results <- pipeline.RecognitionResult{SessionID: sess.ID, Kind: "video_mask", IsFinal: true,
			VideoMask: &pipeline.VideoMask{FrameID: f, MaskWidth: 4, MaskHeight: 2, RLECounts: []uint32{3, 5}, Status: "ok"}}
	}
	for i := 0; i < 3; i++ {
		select {
		case <-callbacks:
		case <-time.After(2 * time.Second):
			t.Fatalf("MF received %d of 3 callbacks", i)
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for logs.FilterMessage("callback: http response").Len() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	want := []int64{1, 3}
	for _, msg := range []string{"ai: video result received", "callback: http request", "callback: http response"} {
		if got := framesOf(logs, msg); !reflect.DeepEqual(got, want) {
			t.Errorf("%q frames %v, want %v", msg, got, want)
		}
	}
	for _, e := range logs.FilterMessage("callback: http response").All() {
		if f := e.ContextMap(); f["session_id"] != sess.ID || f["status"] != int64(200) {
			t.Errorf("response log %+v, want session %s status 200", f, sess.ID)
		}
	}
}
