package coordinator

import (
	"fmt"
	"testing"
	"time"

	"media-ai-gateway/internal/pipeline"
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

// mfParamSetPackets: như MF trace 2026-12-08 — SPS, PPS mỗi NAL một gói và đều bật marker (STAP-A của
// payloader được tách ra), các gói khác giữ marker / timestamp. Gửi luồng hai lần (timestamp nối tiếp) để có
// IDR thứ hai: cặp SPS/PPS đầu luồng chỉ vào cache, cặp sau mới thành AU không có slice nếu không ghép.
func mfParamSetPackets(pkts []pipeline.MediaPacket) []pipeline.MediaPacket {
	var out []pipeline.MediaPacket
	seq := pkts[0].Sequence
	add := func(p pipeline.MediaPacket, tsOffset uint32) {
		p.Sequence, p.Timestamp = seq, p.Timestamp+tsOffset
		seq++
		out = append(out, p)
	}
	span := pkts[len(pkts)-1].Timestamp - pkts[0].Timestamp + 9000
	for pass := range 2 {
		for _, p := range pkts {
			off := uint32(pass) * span
			switch p.Payload[0] & 0x1f {
			case 24: // STAP-A → từng NAL một gói, marker
				for b := p.Payload[1:]; len(b) >= 2; {
					n := int(b[0])<<8 | int(b[1])
					q := p
					q.Payload, q.Marker = append([]byte(nil), b[2:2+n]...), true
					add(q, off)
					b = b[2+n:]
				}
			case 7, 8:
				p.Marker = true
				add(p, off)
			default:
				add(p, off)
			}
		}
	}
	return out
}

// video.rtp_compat.merge_parameter_sets qua coordinator: mặc định AU chỉ có SPS / PPS được ghép vào AU IDR
// sau nên decoder không báo lỗi; tắt thì quay lại hành vi cũ (mỗi AU như vậy một lỗi decode).
func TestStartVideo_RTPCompatParamSetMerge(t *testing.T) {
	requireFFmpegForVideoE2E(t)
	for _, tc := range []struct {
		name         string
		disableMerge bool
		wantErrors   uint64
		wantMerges   uint64 // AU chỉ SPS / chỉ PPS của IDR thứ hai không đưa riêng ra decoder
	}{
		{"default", false, 0, 2},
		{"merge_parameter_sets_off", true, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coord, videoPool, dialer := newVideoStack(t)
			coord.cfg.VideoDisableParamSetMerge = tc.disableMerge
			sess := createVideoSession(t, newVideoMgr(), fmt.Sprintf("mf-paramset-%s", tc.name), "")
			if _, err := coord.Start(sess); err != nil {
				t.Fatal(err)
			}
			if err := coord.StartVideo(sess); err != nil {
				t.Fatal(err)
			}
			client := waitForVideoClient(t, dialer, sess.ID)

			pkts := mfParamSetPackets(genShortH264Packets(t, sess.ID))
			for i, p := range pkts {
				if i > 0 && p.Timestamp != pkts[i-1].Timestamp {
					time.Sleep(20 * time.Millisecond)
				}
				p.ReceivedAtMs = time.Now().UnixMilli()
				sess.VideoPacketQueue <- p
			}
			time.Sleep(500 * time.Millisecond)

			st := videoPool.Stats()
			t.Logf("%d gói, %d frame tới AI, decode_errors %d, param_set_merges %d", len(pkts), len(client.frames),
				st.DecodeErrors, st.ParamSetMerges)
			if st.DecodeErrors != tc.wantErrors || st.ParamSetMerges != tc.wantMerges || len(client.frames) == 0 {
				t.Fatalf("decode_errors %d (muốn %d), param_set_merges %d (muốn %d), %d frame tới AI (muốn > 0)",
					st.DecodeErrors, tc.wantErrors, st.ParamSetMerges, tc.wantMerges, len(client.frames))
			}
		})
	}
}
