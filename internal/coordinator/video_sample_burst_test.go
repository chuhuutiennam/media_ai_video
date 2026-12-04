package coordinator

import (
	"fmt"
	"testing"
	"time"
)

// video.sample_burst qua coordinator → pool: gói kiểu MF (RTP timestamp 0, không marker) gửi theo cặp frame
// liền nhau rồi nghỉ 100 ms, lấy mẫu 30 fps (session). Bù dồn 2 thì AI nhận cả hai frame mỗi cặp; 1 thì
// chỉ một frame mỗi cặp. Frame N ra decoder khi gói đầu frame N+1 tới nên 10 frame gửi ra 9 frame.
func TestStartVideo_SampleBurst(t *testing.T) {
	requireFFmpegForVideoE2E(t)
	for _, tc := range []struct {
		burst, want int
	}{
		{0, 9}, // 0 = mặc định pipeline (2)
		{2, 9},
		{1, 5},
	} {
		t.Run(fmt.Sprintf("burst_%d", tc.burst), func(t *testing.T) {
			coord, _, dialer := newVideoStack(t)
			coord.cfg.VideoSampleBurst = tc.burst
			sess := createVideoSession(t, newVideoMgr(), fmt.Sprintf("sample-burst-%d", tc.burst), "")
			if _, err := coord.Start(sess); err != nil {
				t.Fatal(err)
			}
			if err := coord.StartVideo(sess); err != nil {
				t.Fatal(err)
			}
			client := waitForVideoClient(t, dialer, sess.ID)

			pkts := genShortH264Packets(t, sess.ID)
			frames := 0
			for i, p := range pkts {
				if i == 0 || p.Timestamp != pkts[i-1].Timestamp {
					if frames > 0 && frames%2 == 0 {
						time.Sleep(100 * time.Millisecond)
					}
					frames++
				}
				p.Timestamp, p.Marker, p.ReceivedAtMs = 0, false, time.Now().UnixMilli()
				sess.VideoPacketQueue <- p
			}
			time.Sleep(500 * time.Millisecond)

			if got := len(client.frames); frames != 10 || got != tc.want {
				t.Fatalf("%d frame gửi, %d frame tới AI; muốn 10 gửi, %d tới AI", frames, got, tc.want)
			}
		})
	}
}
