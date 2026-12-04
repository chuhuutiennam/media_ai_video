package pipeline

import (
	"slices"
	"testing"

	"media-ai-gateway/internal/codec/video"
)

// F2: timestamp_ms của frame (lấy mẫu infer_fps, gửi AI) theo RTP timestamp; khi RTP timestamp không tăng
// (MF gửi luôn 0) thì theo giờ nhận gói, tăng ít nhất 1 ms mỗi frame.
func TestMediaTimestamp(t *testing.T) {
	type in struct{ rtpMs, atMs int64 }
	cases := []struct {
		name    string
		disable bool
		frames  []in
		want    []int64
	}{
		// RTP tăng: giữ RTP dù giờ nhận gói dồn cục (jitter).
		{"rtp_increasing", false, []in{{0, 5000}, {66, 5000}, {133, 5000}, {200, 5400}}, []int64{0, 66, 133, 200}},
		// MF: RTP luôn 0 → giờ nhận gói tính từ frame đầu; hai frame cùng ms vẫn tăng 1 ms.
		{"rtp_constant", false, []in{{0, 1000}, {0, 1060}, {0, 1060}, {0, 1200}}, []int64{0, 60, 61, 200}},
		// RTP đứng yên giữa chừng: chuyển hẳn sang giờ nhận gói, không lùi so với frame trước.
		{"rtp_stalls_midway", false, []in{{0, 1000}, {66, 1066}, {66, 1100}, {133, 1133}}, []int64{0, 66, 100, 133}},
		// Giờ nhận gói lùi (đồng hồ hệ thống chỉnh): vẫn tăng.
		{"arrival_backwards", false, []in{{0, 1000}, {0, 1100}, {0, 1050}}, []int64{0, 100, 101}},
		{"disabled", true, []in{{0, 1000}, {0, 1060}, {0, 1200}}, []int64{0, 0, 0}},
		// Review lượt 2 #2: RTP đi trước giờ nhận gói (nhảy tới 60 s) rồi mới đứng yên: tiếp tục từ frame
		// trước theo khoảng cách giờ nhận gói, không chỉ +1 ms mỗi frame cho tới khi giờ nhận gói đuổi kịp.
		{"rtp_ahead_then_stalls", false, []in{{0, 1000}, {66, 1066}, {60066, 1133}, {60066, 1200}, {60066, 1266}},
			[]int64{0, 66, 60066, 60133, 60199}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sp := &sessionVideoPipeline{cfg: VideoSessionConfig{SessionID: "s", DisableArrivalTimestamps: tc.disable}}
			var got []int64
			for _, f := range tc.frames {
				got = append(got, sp.mediaTimestamp(&video.Frame{TimestampMs: f.rtpMs}, f.atMs))
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("timestamp_ms %v, muốn %v", got, tc.want)
			}
		})
	}
}

// Công tắc tắt (video.rtp_compat.arrival_timestamp: false): như trước khi sửa, RTP timestamp 0 chỉ cho
// frame đầu qua bộ lấy mẫu.
func TestVideoPipeline_ArrivalTimestampDisabled(t *testing.T) {
	const fps = 15
	aus := encodeH264Frames(t, 320, 240, fps, 2, fps)
	frameOut := make(chan VideoFrame, 256)
	runZeroTimestamp(t, VideoSessionConfig{InferFPS: 5, InferWidth: 64, InferHeight: 64, DisableArrivalTimestamps: true},
		frameOut, aus, fps, false)
	if got := drainFrames(frameOut); len(got) != 1 {
		t.Fatalf("tắt giờ nhận gói: %d frame tới AI, muốn 1", len(got))
	}
}
