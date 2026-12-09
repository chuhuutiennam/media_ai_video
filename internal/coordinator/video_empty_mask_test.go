package coordinator

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"media-ai-gateway/internal/ai"
	"media-ai-gateway/internal/pipeline"
	"media-ai-gateway/internal/session"
)

// Mask không có dữ liệu — rle_counts null hay rỗng, hoặc kết quả mask không có mask — không gửi MF (MF không vẽ được).
// AI vẫn có thể trả status "ok" mà không có RLE (AI khác mediapipe, AI lỗi). Trước khi lọc (2026-12-08) MF nhận
// "rle_counts":null, "rle_counts":[] và video.mask.result không có video_mask. Qua AI stream: runRecv đếm vào
// ai_result_errors_total và bỏ. Đẩy thẳng vào hàng đợi mask (bỏ qua runRecv): coordinator vẫn chặn.
func TestVideoMaskWithoutRLENotSentToMF(t *testing.T) {
	coord, pool, _ := newVideoStack(t)
	dialer := &isolatedTaskDialer{clients: make(map[string]*fakeVideoClient), tasks: make(map[string][]string)}
	vm := ai.NewVideoManager(ai.Config{MaxActiveStreams: 4}, dialer)
	coord.WithVideo(pool, vm)
	bodies := make(chan string, 8)
	server := newH2CTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- string(b)
		w.WriteHeader(200)
	}))
	defer server.Close()
	mgr := newVideoMgr()
	sess, err := mgr.Create(session.SessionConfig{ID: "empty-mask", SourceType: "raw_rtp", Task: "change_background",
		VideoAITask: "video_segment", VideoEnabled: true, CallbackURL: server.URL, VideoInferWidth: 64, VideoInferHeight: 64,
		VideoInferFPS: 5})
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

	mask := func(frame int64, rle []uint32) *pipeline.VideoMask {
		return &pipeline.VideoMask{FrameID: frame, MaskWidth: 64, MaskHeight: 64, RLECounts: rle, Status: "ok"}
	}
	// Lớp coordinator: không qua runRecv nên không đếm lỗi.
	sess.VideoMaskResultQueue <- pipeline.RecognitionResult{SessionID: sess.ID, Kind: "video_mask", IsFinal: true, VideoMask: mask(5, nil)}
	sess.VideoMaskResultQueue <- pipeline.RecognitionResult{SessionID: sess.ID, Kind: "video_mask", IsFinal: true}
	for _, r := range []pipeline.RecognitionResult{
		{SessionID: sess.ID, Kind: "video_mask", IsFinal: true, VideoMask: mask(1, nil)},            // "rle_counts":null
		{SessionID: sess.ID, Kind: "video_mask", IsFinal: true, VideoMask: mask(2, []uint32{})},     // "rle_counts":[]
		{SessionID: sess.ID, Kind: "video_mask", IsFinal: true},                                     // không có video_mask
		{SessionID: sess.ID, Kind: "video_mask", IsFinal: true, VideoMask: mask(4, []uint32{4096})}, // hợp lệ, gửi sau cùng
	} {
		client.results <- r
	}

	// Mask hợp lệ tới nơi rồi chờ thêm: mask rỗng (nếu lọt) được dispatcher gửi song song, tới quanh cùng lúc.
	var got []string
	select {
	case b := <-bodies:
		got = append(got, b)
	case <-time.After(3 * time.Second):
		t.Fatal("MF không nhận bản tin nào")
	}
	grace := time.After(300 * time.Millisecond)
wait:
	for {
		select {
		case b := <-bodies:
			got = append(got, b)
		case <-grace:
			break wait
		}
	}
	if len(got) != 1 || !strings.Contains(got[0], `"frame_id":4`) || !strings.Contains(got[0], `"rle_counts":[4096]`) {
		t.Fatalf("MF nhận %d bản tin, muốn đúng 1 (mask frame 4): %v", len(got), got)
	}
	if n := vm.Stats().ResultErrors; n != 3 {
		t.Fatalf("ai_result_errors_total %d, muốn 3 (null, rỗng, không có mask qua AI stream)", n)
	}
}
