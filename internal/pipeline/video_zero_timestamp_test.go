package pipeline

// Tái hiện F2 (trace MF server 2026-12-03): RTP timestamp luôn 0 nên mọi frame giải mã có TimestampMs 0,
// và bộ lấy mẫu theo media timestamp chỉ cho frame đầu đi qua. Ở đây gói có marker đúng (tách riêng khỏi
// lỗi ráp frame khi thiếu marker), timestamp 0, giờ nhận gói tăng đều theo 15 fps. Mong muốn: lấy mẫu
// theo nhịp thật (5 fps → khoảng một phần ba số frame) và timestamp_ms gửi AI tăng dần.
// Ca "mf_no_marker" giống hệt MF (không marker): cần cả F1 (decoder tự đóng frame) lẫn F2.

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/pion/rtp/codecs"
)

// encodeH264Frames encode testsrc2 bằng ffmpeg (Baseline, mỗi frame một slice, SPS/PPS trước mỗi IDR)
// và trả từng access unit dạng Annex-B. Skip nếu không có ffmpeg.
func encodeH264Frames(t *testing.T, w, h, fps, seconds, gop int) [][]byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not found on PATH")
	}
	raw := filepath.Join(t.TempDir(), "raw.h264")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	size := strconv.Itoa(w) + "x" + strconv.Itoa(h)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration="+strconv.Itoa(seconds)+":size="+size+":rate="+strconv.Itoa(fps),
		"-threads", "1", "-c:v", "libx264", "-profile:v", "baseline", "-tune", "zerolatency",
		"-x264-params", "repeat-headers=1", "-g", strconv.Itoa(gop), "-keyint_min", strconv.Itoa(gop), "-sc_threshold", "0",
		"-pix_fmt", "yuv420p", "-f", "h264", raw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	data, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Một access unit kết thúc sau NAL slice (type 1/5) vì mỗi frame chỉ có một slice.
	var frames [][]byte
	var cur []byte
	for _, nal := range bytes.Split(data, []byte{0, 0, 1}) {
		nal = bytes.TrimRight(nal, "\x00")
		if len(nal) == 0 {
			continue
		}
		cur = append(cur, 0, 0, 0, 1)
		cur = append(cur, nal...)
		if nt := nal[0] & 0x1f; nt == 1 || nt == 5 {
			frames = append(frames, cur)
			cur = nil
		}
	}
	if len(frames) == 0 {
		t.Fatalf("không tách được frame từ %d byte", len(data))
	}
	return frames
}

// runZeroTimestamp đẩy các access unit qua VideoWorkerPool như gói RTP từ MF: timestamp 0, giờ nhận gói
// tăng đều theo fps; noMarker = không gói nào bật marker. Trả thống kê pool và frame ra hàng đợi AI.
func runZeroTimestamp(t *testing.T, cfg VideoSessionConfig, frameOut chan VideoFrame, aus [][]byte, fps int, noMarker bool) VideoStats {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool := NewVideoWorkerPool(VideoWorkerPoolConfig{Workers: 1, QueueSize: 4096})
	cfg.SessionID, cfg.Generation, cfg.StreamID = "mf", 1, "mf"
	if err := pool.RegisterSession(ctx, cfg, frameOut); err != nil {
		t.Fatal(err)
	}
	defer pool.UnregisterSession("mf")
	done := make(chan struct{})
	go func() { pool.Run(ctx); close(done) }()

	payloader := &codecs.H264Payloader{}
	seq, submitted := uint16(1000), uint64(0)
	for i, au := range aus {
		payloads := payloader.Payload(1200, au)
		atMs := int64(1_000_000 + i*1000/fps)
		for j, p := range payloads {
			if err := pool.Submit(ctx, VideoJob{SessionID: "mf", Generation: 1, Packet: MediaPacket{
				SessionID: "mf", Sequence: seq, Timestamp: 0, Marker: !noMarker && j == len(payloads)-1,
				Payload: p, ReceivedAtMs: atMs, SampleRate: 90000,
			}}); err != nil {
				t.Fatal(err)
			}
			seq++
			submitted++
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for pool.Stats().Processed < submitted && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	st := pool.Stats()
	if st.Processed != submitted {
		t.Fatalf("processed %d/%d gói", st.Processed, submitted)
	}
	cancel()
	<-done
	return st
}

func drainFrames(out chan VideoFrame) []VideoFrame {
	var got []VideoFrame
	for len(out) > 0 {
		got = append(got, <-out)
	}
	return got
}

// F1 ở pipeline: luồng không marker vẫn ra frame, pool đếm số frame decoder tự đóng
// (media_ai_video_decoder_inferred_frame_boundaries_total); luồng có marker không đếm.
func TestVideoPipeline_NoMarkerInfersFrameBoundaries(t *testing.T) {
	const fps = 15
	aus := encodeH264Frames(t, 320, 240, fps, 2, fps)
	for _, noMarker := range []bool{true, false} {
		frameOut := make(chan VideoFrame, 256)
		st := runZeroTimestamp(t, VideoSessionConfig{InferFPS: 5, InferWidth: 64, InferHeight: 64}, frameOut, aus, fps, noMarker)
		got := drainFrames(frameOut)
		t.Logf("không marker %v: %d AU; inferred %d, decode_errors %d, frame tới AI %d", noMarker, len(aus), st.InferredFrameBoundaries, st.DecodeErrors, len(got))
		want := uint64(0)
		if noMarker {
			want = uint64(len(aus) - 1) // frame cuối chưa có frame sau để đóng
		}
		if st.InferredFrameBoundaries != want || st.DecodeErrors != 0 || len(got) == 0 {
			t.Errorf("không marker %v: inferred %d (muốn %d), decode_errors %d, %d frame tới AI", noMarker, st.InferredFrameBoundaries, want, st.DecodeErrors, len(got))
		}
	}
}

func TestVideoPipeline_ZeroRTPTimestampSampling(t *testing.T) {
	const fps, seconds, sampleFPS = 15, 3, 5
	aus := encodeH264Frames(t, 320, 240, fps, seconds, fps)
	cases := []struct {
		name     string
		cfg      func(out chan VideoFrame) VideoSessionConfig
		media    bool // frame ra frameOut (segmentation) hay Gesture.Output
		noMarker bool // như MF: không gói nào bật marker
	}{
		{"segmentation", func(chan VideoFrame) VideoSessionConfig {
			return VideoSessionConfig{InferFPS: sampleFPS, InferWidth: 64, InferHeight: 64}
		}, true, false},
		{"gesture", func(out chan VideoFrame) VideoSessionConfig {
			return VideoSessionConfig{DisableSegmentation: true,
				Gesture: &GestureOutputConfig{StreamID: "g", FPS: sampleFPS, MaxDimension: 64, Output: out}}
		}, false, false},
		{"mf_no_marker", func(chan VideoFrame) VideoSessionConfig {
			return VideoSessionConfig{InferFPS: sampleFPS, InferWidth: 64, InferHeight: 64}
		}, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frameOut, taskOut := make(chan VideoFrame, 256), make(chan VideoFrame, 256)
			st := runZeroTimestamp(t, tc.cfg(taskOut), frameOut, aus, fps, tc.noMarker)
			out := frameOut
			if !tc.media {
				out = taskOut
			}
			got := drainFrames(out)
			var stamps []int64
			for _, f := range got {
				stamps = append(stamps, f.TimestampMs)
			}
			t.Logf("%d AU (decode_errors %d, inferred %d); %d frame tới AI, timestamp_ms %v",
				len(aus), st.DecodeErrors, st.InferredFrameBoundaries, len(got), stamps)
			if want := len(aus)*sampleFPS/fps - 1; len(got) < want {
				t.Errorf("RTP timestamp 0: %d frame tới AI, muốn >= %d (lấy mẫu %d fps từ nguồn %d fps)", len(got), want, sampleFPS, fps)
			}
			for i := 1; i < len(got); i++ {
				if got[i].TimestampMs <= got[i-1].TimestampMs {
					t.Errorf("timestamp_ms không tăng: frame %d = %d, frame trước = %d", i, got[i].TimestampMs, got[i-1].TimestampMs)
					break
				}
			}
		})
	}
}
