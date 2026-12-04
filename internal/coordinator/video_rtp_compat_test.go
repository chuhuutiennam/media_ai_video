package coordinator

import (
	"fmt"
	"testing"
	"time"
)

// video.rtp_compat qua coordinator: gói kiểu MF (RTP timestamp 0, không marker) đi StartVideo → jitter →
// pool → AI giả. Mặc định decoder tự đóng frame và timestamp_ms theo giờ nhận gói nên AI nhận đủ frame;
// tắt từng công tắc thì quay lại hành vi cũ của phần đó.
func TestStartVideo_RTPCompatToggles(t *testing.T) {
	requireFFmpegForVideoE2E(t)
	for _, tc := range []struct {
		name                    string
		disableInfer, noArrival bool
		minFrames, maxFrames    int
		inferred                bool
	}{
		{"default", false, false, 5, 9, true},                  // 10 frame, frame cuối chưa đóng
		{"infer_frame_boundary_off", true, false, 0, 0, false}, // không marker: không frame nào ra decoder
		{"arrival_timestamp_off", false, true, 1, 1, true},     // timestamp_ms 0: lấy mẫu chỉ qua frame đầu
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord, videoPool, dialer := newVideoStack(t)
			coord.cfg.VideoDisableFrameBoundaryInference, coord.cfg.VideoDisableArrivalTimestamps = tc.disableInfer, tc.noArrival
			sess := createVideoSession(t, newVideoMgr(), fmt.Sprintf("mf-compat-%s", tc.name), "")
			if _, err := coord.Start(sess); err != nil {
				t.Fatal(err)
			}
			if err := coord.StartVideo(sess); err != nil {
				t.Fatal(err)
			}
			client := waitForVideoClient(t, dialer, sess.ID)

			// Nhóm gói theo frame (mỗi frame một RTP timestamp riêng), rồi gửi như MF: timestamp 0, không
			// marker, 50 ms một frame theo giờ nhận gói (VideoInferFPS 30 của session không bỏ frame nào).
			pkts := genShortH264Packets(t, sess.ID)
			frames := 0
			for i, p := range pkts {
				if i == 0 || p.Timestamp != pkts[i-1].Timestamp {
					if frames > 0 {
						time.Sleep(50 * time.Millisecond)
					}
					frames++
				}
				p.Timestamp, p.Marker, p.ReceivedAtMs = 0, false, time.Now().UnixMilli()
				sess.VideoPacketQueue <- p
			}
			time.Sleep(500 * time.Millisecond)

			got := len(client.frames)
			inferred := videoPool.Stats().InferredFrameBoundaries
			t.Logf("%d frame gửi, %d frame tới AI, inferred %d", frames, got, inferred)
			if got < tc.minFrames || got > tc.maxFrames || (inferred > 0) != tc.inferred {
				t.Fatalf("%d frame tới AI (muốn %d..%d), inferred %d (muốn >0: %v)", got, tc.minFrames, tc.maxFrames, inferred, tc.inferred)
			}
		})
	}
}
