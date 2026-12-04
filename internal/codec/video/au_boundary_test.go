package video

// Ranh giới access unit khi nguồn không bật marker (MF), dựng NAL bằng tay: không cần ffmpeg, chỉ đếm AU
// parser đưa ra (AccessUnitsCompleted) và số AU đóng theo slice header (InferredAUBoundaries). Byte slice
// không phải H.264 thật nên libavcodec báo lỗi giải mã; các test không xét frame giải mã.

import "testing"

var (
	nalSPS = []byte{0x67, 0x42, 0xc0, 0x1f}
	nalPPS = []byte{0x68, 0xce, 0x3c, 0x80}
	nalSEI = []byte{0x06, 0x05, 0x01, 0x00, 0x80}
	nalAUD = []byte{0x09, 0xf0}
	idr0   = []byte{0x65, 0x88, 0x84, 0x00} // first_mb_in_slice = 0 (bit đầu sau header là 1)
	idr1   = []byte{0x65, 0x40, 0x84, 0x00} // first_mb_in_slice = 1
	pic0   = []byte{0x41, 0x9a, 0x02, 0x00}
	pic1   = []byte{0x41, 0x40, 0x9a, 0x00}
)

type rtpIn struct {
	ts      uint32
	marker  bool
	payload []byte
}

func nal(ts uint32, marker bool, payload []byte) rtpIn { return rtpIn{ts, marker, payload} }

// fuA chia NAL thành các mảnh FU-A size byte (không tính 2 byte header FU).
func fuA(ts uint32, marker bool, n []byte, size int) []rtpIn {
	var out []rtpIn
	body := n[1:]
	for off := 0; off < len(body); off += size {
		end := min(off+size, len(body))
		h := n[0] & 0x1f
		if off == 0 {
			h |= 0x80
		}
		if end == len(body) {
			h |= 0x40
		}
		out = append(out, rtpIn{ts, marker && end == len(body), append([]byte{n[0]&0xe0 | 28, h}, body[off:end]...)})
	}
	return out
}

func stapA(ts uint32, marker bool, nals ...[]byte) rtpIn {
	p := []byte{0x18}
	for _, n := range nals {
		p = append(p, byte(len(n)>>8), byte(len(n)))
		p = append(p, n...)
	}
	return rtpIn{ts, marker, p}
}

func pushAll(t *testing.T, cfg Config, in []rtpIn) Stats {
	t.Helper()
	dec, err := NewDecoder(cfg)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	for i, p := range in {
		if _, err := dec.PushRTP(uint16(500+i), p.ts, p.marker, p.payload); err != nil {
			t.Fatalf("gói %d: %v", i, err)
		}
		drainAll(dec)
	}
	return dec.Stats()
}

func TestAUBoundary(t *testing.T) {
	long := append([]byte{0x65, 0x88}, make([]byte, 30)...) // IDR first_mb 0, đủ dài để chia FU-A
	cases := []struct {
		name          string
		in            []rtpIn
		aus, inferred uint64
		marker        bool // luồng có marker: phải ra đúng như khi tắt suy ranh giới (RFC 6184)
	}{
		{"no_marker", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0), nal(0, false, pic0), nal(0, false, pic0)}, 2, 2, false},
		{"no_marker_multi_slice", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0), nal(0, false, idr1),
			nal(0, false, pic0), nal(0, false, pic1), nal(0, false, pic0)}, 2, 2, false},
		{"no_marker_aud_sei_before_frame", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(0, false, nalAUD), nal(0, false, nalSEI), nal(0, false, pic0), nal(0, false, nalAUD), nal(0, false, pic0)}, 2, 2, false},
		{"no_marker_fua_stapa", append(append([]rtpIn{stapA(0, false, nalSPS, nalPPS)}, fuA(0, false, long, 10)...),
			stapA(0, false, nalSEI, pic0), nal(0, false, pic0)), 2, 2, false},
		// SEI dài qua FU-A sau slice: cũng chờ slice kế tiếp.
		{"no_marker_fua_sei", append(append([]rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0)},
			fuA(0, false, append([]byte{0x06}, make([]byte, 25)...), 10)...), nal(0, false, idr1), nal(0, false, pic0)), 1, 1, false},
		// Review #1: SPS/PPS hợp lệ giữa các slice của cùng một picture (H.264 7.4.1.2.3 chỉ mở AU mới khi
		// chúng đứng sau slice CUỐI của picture) không được cắt picture.
		{"no_marker_param_sets_between_slices", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr1), nal(0, false, pic0)}, 1, 1, false},
		{"marker_param_sets_between_slices", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr1), nal(3000, true, pic0)}, 2, 0, true},
		// Review #2: SEI sau slice trong luồng có marker (không chuẩn) không được thành AU chỉ có SEI.
		{"marker_trailing_sei", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, false, pic0), nal(3000, true, nalSEI), nal(6000, true, pic0)}, 3, 0, true},
		// Từ gói marker đầu tiên không suy ranh giới nữa: hai frame cuối (không marker, cùng ts) dồn một AU
		// chưa đóng, như RFC 6184.
		{"marker_disables_inference", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(0, false, pic0), nal(0, true, pic0), nal(0, false, pic0), nal(0, false, pic0), nal(0, false, pic0)}, 3, 2, false},
		// Review #2: không marker, timestamp đổi, SPS/PPS mang timestamp của frame trước: không được thành AU
		// chỉ có SPS/PPS; ranh giới theo timestamp, không phải suy ra.
		// Review 2 #4: gói rác (type 0, bị bỏ qua) có marker không được tắt suy ranh giới.
		{"no_marker_junk_packet_with_marker", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(0, false, pic0), nal(0, true, []byte{0x00, 0x01}), nal(0, false, pic0), nal(0, false, pic0)}, 3, 3, false},
		{"ts_change_param_sets_with_previous_ts", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(3000, false, pic0), nal(3000, false, nalSPS), nal(3000, false, nalPPS), nal(6000, false, idr0), nal(9000, false, pic0)}, 3, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := pushAll(t, Config{}, tc.in)
			if st.AccessUnitsCompleted != tc.aus || st.InferredAUBoundaries != tc.inferred {
				t.Errorf("AU %d, suy ra %d; muốn AU %d, suy ra %d (stats=%+v)",
					st.AccessUnitsCompleted, st.InferredAUBoundaries, tc.aus, tc.inferred, st)
			}
			if !tc.marker {
				return
			}
			if rfc := pushAll(t, Config{DisableAUBoundaryInference: true}, tc.in); rfc.AccessUnitsCompleted != st.AccessUnitsCompleted ||
				rfc.DecodeErrors != st.DecodeErrors {
				t.Errorf("luồng có marker khác khi tắt suy ranh giới: AU %d/%d, lỗi decode %d/%d",
					st.AccessUnitsCompleted, rfc.AccessUnitsCompleted, st.DecodeErrors, rfc.DecodeErrors)
			}
		})
	}
}

// Review 2 #1: NAL chờ làm AU vượt MaxAccessUnitSize đúng lúc ghép slice (cùng picture): AU bị bỏ, parser
// phải chờ IDR kế tiếp. Lỗi cũ: slice IDR vẫn được ghép vào AU đã bỏ nên parser thôi chờ IDR, rồi gửi
// frame P không có IDR trước nó cho decoder.
func TestAUBoundaryPendingOverflowAtSlice(t *testing.T) {
	idrBig := append([]byte{0x65, 0x88}, make([]byte, 38)...) // 40 byte: SPS+PPS+IDR = 60 ≤ 64
	st := pushAll(t, Config{MaxAccessUnitSize: 64}, []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idrBig),
		nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr1), nal(0, false, pic0), nal(0, false, pic0), nal(0, false, pic0)})
	if !st.WaitingForIDR || st.AccessUnitsCompleted != 0 || st.WaitIDREpisodes != 1 {
		t.Fatalf("muốn đang chờ IDR, 0 AU ra decoder, 1 đợt chờ; stats=%+v", st)
	}
}

// NAL chờ (SEI...) sau slice không có slice kế tiếp: giới hạn bằng MaxAccessUnitSize, vượt thì bỏ AU và
// chờ IDR thay vì giữ bộ nhớ không giới hạn.
func TestAUBoundaryPendingLimit(t *testing.T) {
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0)}
	for range 20 {
		in = append(in, nal(0, false, nalSEI)) // 9 byte mỗi NAL kể cả start code
	}
	in = append(in, nal(0, false, pic0), nal(0, false, idr0), nal(0, false, pic0))
	st := pushAll(t, Config{MaxAccessUnitSize: 64}, in)
	if st.WaitIDREpisodes != 1 || st.AccessUnitsCompleted != 1 || st.WaitingForIDR {
		t.Fatalf("muốn 1 đợt chờ IDR, chỉ IDR sau đó ra decoder; stats=%+v", st)
	}
}
