package pipeline

import (
	"context"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"media-ai-gateway/internal/codec/video"
)

// F3: lấy mẫu infer_fps / gesture FPS phải giữ được tốc độ nguồn khi nguồn không nhanh hơn mức lấy mẫu,
// kể cả khi frame đến dồn (MF gửi cặp frame cách nhau 1 ms rồi nghỉ), và không vượt mức lấy mẫu trung bình.
func TestSamplingKeepsSourceRateUpToFPS(t *testing.T) {
	const fps = 15
	for _, kind := range []string{"segmentation", "engine", "gesture"} {
		for _, tc := range []struct {
			name     string
			burst    int
			ts       []int64
			min, max int
		}{
			{"uniform_15fps", 0, uniformMs(45, 15), 45, 45},
			{"mf_pairs_15fps", 0, mfPairsMs(46), 41, 46},
			{"source_30fps", 0, uniformMs(90, 30), 44, 46}, // 3 s: không quá 15 fps
			// video.sample_burst: 1 — không bù frame dồn, nhưng vẫn chịu được timestamp ms nguyên.
			{"burst1_uniform_15fps", 1, uniformMs(45, 15), 45, 45},
			{"burst1_mf_pairs_15fps", 1, mfPairsMs(46), 23, 23},
			{"burst1_source_30fps", 1, uniformMs(90, 30), 44, 46},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				sp, out := samplingPipeline(t, kind, fps, tc.burst)
				for i, ts := range tc.ts {
					sp.handleDecodedFrame(tinyFrame(ts, uint32(i)), 1000+ts)
				}
				if got := len(out); got < tc.min || got > tc.max {
					t.Fatalf("%d/%d frame tới AI, muốn %d..%d", got, len(tc.ts), tc.min, tc.max)
				}
			})
		}
	}
}

// Bộ lấy mẫu: credit cộng theo timestamp, trần burst chu kỳ, frame đầu luôn lấy, không có frame dồn lúc đầu.
func TestFrameSampler(t *testing.T) {
	for _, tc := range []struct {
		name  string
		burst int
		ts    []int64
		take  []bool // false: frame tới hạn nhưng không lấy (JPEG lỗi)
		want  []bool
	}{
		{"first_frame_always", 2, []int64{500}, nil, []bool{true}},
		{"no_initial_burst", 2, []int64{0, 1, 2}, nil, []bool{true, false, false}},
		{"pause_earns_at_most_burst", 2, []int64{0, 1000, 1001, 1002}, nil, []bool{true, true, true, false}},
		{"burst1_pause_earns_one", 1, []int64{0, 1000, 1001}, nil, []bool{true, true, false}},
		{"burst3", 3, []int64{0, 1000, 1001, 1002, 1003}, nil, []bool{true, true, true, true, false}},
		{"ms_rounding_66", 1, []int64{0, 66, 133, 199}, nil, []bool{true, true, true, true}},
		{"too_early_65", 1, []int64{0, 65}, nil, []bool{true, false}},
		// Timestamp lặp (RTP khi tắt arrival_timestamp): AI đòi timestamp tăng chặt (review F3 #1).
		{"repeated_not_taken", 2, []int64{0, 0, 133, 133, 134}, nil, []bool{true, false, true, false, true}},
		// Review sửa F3 #1: thời gian khi timestamp lùi không thành credit dành sẵn: vượt mốc cũ rồi vẫn cách
		// frame lấy trước ≥ chu kỳ − 1 ms (burst 1), không xả nhiều frame liền nhau (burst 2).
		{"backwards_no_saved_credit", 1, []int64{10000, 0, 67, 134, 10000, 10001, 10002, 10067}, nil,
			[]bool{true, false, false, false, false, false, false, true}},
		{"backwards_burst2_no_saved_credit", 2, []int64{10000, 0, 67, 134, 10001, 10002, 10003}, nil,
			[]bool{true, false, false, false, false, false, false}},
		// Review lần 3 #1–#3: frame tới hạn mà JPEG lỗi (take false) coi như chưa gặp — không để lại credit
		// hay mốc timestamp cho frame sau.
		{"jpeg_fail_then_backwards", 1, []int64{0, 100, 40, 67}, []bool{true, false, true, true},
			[]bool{true, true, false, true}},
		{"jpeg_fail_then_backwards_burst2", 2, []int64{0, 200, 1, 2}, []bool{true, false, true, true},
			[]bool{true, true, false, false}},
		{"jpeg_fail_far_future", 2, []int64{0, 66, 133, 5000000, 200, 266, 333, 400},
			[]bool{true, true, true, false, true, true, true, true}, []bool{true, true, true, true, true, true, true, true}},
		{"first_frame_jpeg_fail_no_burst", 2, []int64{0, 67, 68}, []bool{false, true, true}, []bool{true, true, false}},
		// Frame tới hạn nhưng không lấy (JPEG lỗi) không tiêu credit: frame sau lấy được.
		{"untaken_keeps_credit", 1, []int64{0, 67, 68}, []bool{true, false, true}, []bool{true, true, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFrameSampler(15, tc.burst)
			for i, ts := range tc.ts {
				due := s.due(ts)
				if due != tc.want[i] {
					t.Fatalf("frame %d (ts %d): due %v, muốn %v", i, ts, due, tc.want[i])
				}
				if due && (tc.take == nil || tc.take[i]) {
					s.take()
				}
			}
		})
	}
}

// Review lần 4 #2: take() chỉ có tác dụng ngay sau due() trả true — gọi sau due() false hay gọi hai lần không
// được ghi lại trạng thái cũ (frame JPEG lỗi không thành mốc, credit không trừ hai lần).
func TestFrameSamplerTakeOnlyAfterDue(t *testing.T) {
	s := newFrameSampler(15, 1)
	s.due(0)
	s.take()
	if !s.due(5000000) { // JPEG lỗi: không take
		t.Fatal("due(5000000) false")
	}
	if s.due(10) {
		t.Fatal("due(10) true")
	}
	s.take() // lạc: due vừa trả false
	if !s.due(67) {
		t.Fatal("take sau due() false đã ghi frame 5000000 làm mốc: due(67) false")
	}
	s.take()
	s.take()         // lạc: lần hai
	if !s.due(133) { // 66 ms sau frame 67: đủ một chu kỳ (trừ sai số 1 ms)
		t.Fatal("take hai lần đã trừ credit hai lần: due(133) false")
	}
}

// Tính chất bộ lấy mẫu trên chuỗi ngẫu nhiên (lặp, lùi, nghỉ, nhảy xa, JPEG lỗi): timestamp gửi tăng chặt;
// mọi đoạn n frame gửi có (n − burst) chu kỳ ≤ khoảng timestamp + 1 ms; frame đầu luôn qua due; frame JPEG lỗi
// không để lại dấu vết (kết quả như khi bỏ hẳn các frame đó khỏi đầu vào).
func TestFrameSamplerProperties(t *testing.T) {
	r := rand.New(rand.NewPCG(4, 2026))
	run := func(fps float64, burst int, ts []int64, fail []bool) (sent []int64, passed []bool) {
		s := newFrameSampler(fps, burst)
		for i, v := range ts {
			ok := s.due(v)
			passed = append(passed, ok)
			if ok && (fail == nil || !fail[i]) {
				s.take()
				sent = append(sent, v)
			}
		}
		return sent, passed
	}
	for n := 0; n < 20000; n++ {
		fps, burst := []float64{5, 15, 30}[r.IntN(3)], 1+r.IntN(4)
		ts, fail := make([]int64, 40), make([]bool, 40)
		v := int64(r.IntN(1000))
		for i := range ts {
			switch k := r.IntN(10); {
			case k < 5:
				v += int64(r.IntN(80))
			case k < 7:
				v -= int64(r.IntN(500))
			case k < 8:
				v += int64(r.IntN(3000))
			case k < 9: // lặp
			default:
				v += int64(r.IntN(10000000))
			}
			ts[i], fail[i] = v, r.IntN(4) == 0
		}
		sent, passed := run(fps, burst, ts, fail)
		if !passed[0] {
			t.Fatalf("frame đầu không qua due: %v", ts)
		}
		period := time.Duration(float64(time.Second) / fps)
		for i := range sent {
			for j := i + 1; j < len(sent); j++ {
				if sent[j] <= sent[i] {
					t.Fatalf("gửi không tăng chặt %v (đầu vào %v)", sent, ts)
				}
				span := time.Duration(sent[j]-sent[i])*time.Millisecond + sampleTolerance
				if time.Duration(j-i+1-burst)*period > span {
					t.Fatalf("fps %v burst %d: %d frame trong %v (gửi %v, đầu vào %v)", fps, burst, j-i+1, span, sent, ts)
				}
			}
		}
		var kept []int64
		for i, v := range ts {
			if !(passed[i] && fail[i]) {
				kept = append(kept, v)
			}
		}
		if again, _ := run(fps, burst, kept, nil); !slices.Equal(again, sent) {
			t.Fatalf("frame JPEG lỗi để lại dấu vết: gửi %v, bỏ frame lỗi thì gửi %v (đầu vào %v, lỗi %v)", sent, again, ts, fail)
		}
	}
}

// burst ≤ 0 (cấu hình cũ, test dựng tay) dùng mặc định 2.
func TestFrameSamplerDefaultBurst(t *testing.T) {
	if s := newFrameSampler(15, 0); s.capacity != 2*s.period {
		t.Fatalf("capacity %v, period %v; muốn burst mặc định 2", s.capacity, s.period)
	}
}

func uniformMs(n, srcFPS int) []int64 {
	ts := make([]int64, n)
	for i := range ts {
		ts[i] = int64(i * 1000 / srcFPS)
	}
	return ts
}

// mfPairsMs: cặp frame cách 1 ms, cặp sau cách 133 ms: trung bình 15 fps như MF (trace 2026-12-03 gửi dồn).
func mfPairsMs(n int) []int64 {
	ts := make([]int64, n)
	for i := range ts {
		ts[i] = int64(i/2*133 + i%2)
	}
	return ts
}

func tinyFrame(ts int64, rtp uint32) *video.Frame {
	return &video.Frame{Width: 8, Height: 4, PixelFormat: video.PixelFormatYUV420P, StrideY: 8, StrideCb: 4, StrideCr: 4,
		Y: make([]byte, 32), Cb: make([]byte, 8), Cr: make([]byte, 8), TimestampMs: ts, RTPTimestamp: rtp}
}

// samplingPipeline dựng pipeline một nhánh qua newSessionVideoPipeline như coordinator (burst 0 = mặc định).
func samplingPipeline(t *testing.T, kind string, fps, burst int) (*sessionVideoPipeline, chan VideoFrame) {
	t.Helper()
	out := make(chan VideoFrame, 1024)
	var cfg VideoSessionConfig
	switch kind {
	case "segmentation":
		cfg = VideoSessionConfig{InferFPS: float64(fps), InferWidth: 8, InferHeight: 4}
	case "engine":
		cfg = VideoSessionConfig{InferFPS: float64(fps), SourceMaxDimension: 8}
	case "gesture":
		cfg = VideoSessionConfig{DisableSegmentation: true,
			Gesture: &GestureOutputConfig{FPS: fps, MaxDimension: 8, StreamID: "g", Output: out}}
	}
	cfg.SampleBurst = burst
	sp, err := newSessionVideoPipeline(context.Background(), cfg, out)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sp.close)
	return sp, out
}

// Review F3 #1: AI (mediapipe, gesture, mockai) đòi timestamp_ms tăng chặt trong một stream. Tắt
// arrival_timestamp thì timestamp_ms theo RTP: lặp lại hoặc lùi không được gửi đi (code cũ bỏ các frame này).
// Review sửa F3 #1, #2, #4: so đúng danh sách gửi; sau khi lùi, vượt mốc cũ vẫn giữ nhịp fps; frame lùi không
// làm tính credit hai lần cho cùng khoảng thời gian.
// Review lần 4 #7: ở cả 3 nhánh, take() chỉ gọi sau khi JPEG thành công — frame 66 JPEG lỗi (Width 0) không
// tiêu credit, không thành mốc: frame 67 vẫn gửi (15 fps, burst 2: 66/67 ms sau frame 0).
func TestSamplingJPEGFailureLeavesNoTrace(t *testing.T) {
	for _, kind := range []string{"segmentation", "engine", "gesture"} {
		t.Run(kind, func(t *testing.T) {
			sp, out := samplingPipeline(t, kind, 15, 2)
			for i, ts := range []int64{0, 66, 67, 68} {
				f := tinyFrame(ts, uint32(i))
				if ts == 66 {
					f.Width = 0
				}
				sp.handleDecodedFrame(f, 1000+ts)
			}
			var sent []int64
			for len(out) > 0 {
				sent = append(sent, (<-out).TimestampMs)
			}
			if !slices.Equal(sent, []int64{0, 67}) || sp.decodeErrs.Load() != 1 {
				t.Fatalf("gửi AI %v (muốn [0 67]), decode_errors %d (muốn 1)", sent, sp.decodeErrs.Load())
			}
		})
	}
}

func TestSamplingSendsStrictlyIncreasingTimestamps(t *testing.T) {
	ts30 := append(uniformMs(11, 30), 0) // 0..333 rồi một frame ts 0
	for _, v := range uniformMs(30, 30)[11:] {
		ts30 = append(ts30, v)
	}
	for _, kind := range []string{"segmentation", "engine", "gesture"} {
		for _, tc := range []struct {
			name     string
			ts, want []int64
		}{
			{"repeated", []int64{0, 0, 133, 133, 266, 266}, []int64{0, 133, 266}},
			{"backwards", []int64{9000, 9066, 9133, 0, 67, 134, 9134, 9200}, []int64{9000, 9066, 9133, 9200}},
			{"backwards_frame_30fps", ts30, []int64{0, 66, 133, 200, 266, 333, 400, 466, 533, 600, 666, 733, 800, 866, 933}},
			// Giới hạn đã biết (docs giai-phap-video-rtp-mf-compat.md §6, có từ trước F3): RTP lùi thì không frame
			// nào qua cho tới khi vượt timestamp lớn nhất đã gặp, rồi gửi lại theo nhịp fps.
			{"rtp_backwards_waits_then_resumes", []int64{1000, 1066, 0, 0, 0, 0, 1133, 1200}, []int64{1000, 1066, 1133, 1200}},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				sp, out := samplingPipeline(t, kind, 15, 2)
				sp.cfg.DisableArrivalTimestamps = true
				for i, ts := range tc.ts {
					sp.handleDecodedFrame(tinyFrame(ts, uint32(i)), 1000+int64(i))
				}
				var sent []int64
				for len(out) > 0 {
					sent = append(sent, (<-out).TimestampMs)
				}
				if !slices.Equal(sent, tc.want) {
					t.Fatalf("timestamp_ms gửi AI %v, muốn %v", sent, tc.want)
				}
			})
		}
	}
}
