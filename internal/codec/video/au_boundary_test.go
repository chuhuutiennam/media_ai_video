package video

// Ranh giới access unit khi nguồn không bật marker (MF), dựng NAL bằng tay: không cần ffmpeg, chỉ đếm AU
// parser đưa ra (AccessUnitsCompleted) và số AU đóng theo slice header (InferredAUBoundaries). Byte slice
// không phải H.264 thật nên libavcodec báo lỗi giải mã; các test không xét frame giải mã.

import "testing"

var (
	nalSPS = []byte{0x67, 0x42, 0xc0, 0x1f, 0xda} // profile 66, level 31, seq_parameter_set_id 0 (bit đầu byte 5)
	nalPPS = []byte{0x68, 0xce, 0x3c, 0x80}       // pic_parameter_set_id 0
	// PPS id 1, sps_id 0, CAVLC, mọi trường mặc định: 010 1 0 0 1 1 1 0 00 1 1 1 1 0 0 | stop bit.
	nalPPS1 = []byte{0x68, 0x53, 0x8f, 0x20}
	nalSEI  = []byte{0x06, 0x05, 0x01, 0x00, 0x80}
	nalAUD  = []byte{0x09, 0xf0}
	idr0    = []byte{0x65, 0x88, 0x84, 0x00} // first_mb_in_slice = 0 (bit đầu sau header là 1)
	idr1    = []byte{0x65, 0x40, 0x84, 0x00} // first_mb_in_slice = 1
	pic0    = []byte{0x41, 0x9a, 0x02, 0x00}
	pic1    = []byte{0x41, 0x40, 0x9a, 0x00}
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

// AU không có slice, chỉ gồm SPS/PPS (MF trace 2026-12-08 bật marker trên gói SPS và PPS đứng riêng): không
// đưa riêng ra decoder (libavcodec in "no frame!", decode_errors tăng); SPS/PPS của nó (mỗi id bản mới nhất) đứng
// đầu AU kế tiếp. AU chỉ có AUD/SEI/end of sequence... ra decoder như cũ (không dời NAL đó sang picture khác).
// DisableParamSetMerge quay lại hành vi cũ: mỗi AU như vậy ra decoder riêng. Stats.ParamSetMerges đếm số AU
// chỉ có SPS/PPS không đưa riêng ra decoder.
func TestAUBoundaryParamSetsWithoutSlice(t *testing.T) {
	long := append([]byte{0x65, 0x88}, make([]byte, 30)...) // IDR first_mb 0, đủ dài để chia FU-A
	eos := []byte{0x0a}                                     // end of sequence
	cases := []struct {
		name        string
		in          []rtpIn
		aus, ausOff uint64
		merges      uint64
	}{
		// Như MF: SPS và PPS mỗi gói một NAL, đều có marker, cùng ts với IDR sau. Cặp đầu luồng (đang chờ
		// IDR) chỉ vào cache nên không thành AU ở cả hai chế độ.
		{"marker_on_sps_pps", append(append([]rtpIn{nal(0, true, nalSPS), nal(0, true, nalPPS), nal(0, true, idr0),
			nal(3000, true, pic0), nal(6000, true, nalSPS), nal(6000, true, nalPPS)}, fuA(6000, true, long, 10)...),
			nal(9000, true, pic0)), 4, 6, 2},
		// STAP-A SPS/PPS có marker và timestamp riêng: AU đóng theo marker, rồi IDR tới với ts khác.
		{"stapa_param_sets_own_ts", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, true, pic0), stapA(4500, true, nalSPS, nalPPS), nal(6000, true, idr0), nal(9000, true, pic0)}, 4, 5, 1},
		// Không marker, SPS/PPS mang ts riêng: AU đóng do timestamp đổi.
		{"no_marker_param_sets_own_ts", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr0),
			nal(3000, false, pic0), nal(4500, false, nalSPS), nal(4500, false, nalPPS), nal(6000, false, idr0),
			nal(9000, false, pic0)}, 3, 4, 1},
		// AUD rồi SEI, mỗi NAL một AU có marker, trước slice cùng ts: không ghép (review nit 2: AUD phải đứng
		// đầu AU, SEI thuộc picture của nó).
		{"marker_on_aud_sei_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, true, nalAUD), nal(3000, true, nalSEI), nal(3000, true, pic0)}, 4, 4, 0},
		// SEI gửi sau slice của frame (có marker): thuộc frame đó, không sang frame sau.
		{"trailing_sei_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, true, pic0), nal(3000, true, nalSEI), nal(6000, true, pic0)}, 4, 4, 0},
		// AU SPS/PPS kèm SEI: không phải chỉ SPS/PPS, ra riêng như cũ.
		{"param_sets_with_sei_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, false, nalSPS), nal(3000, false, nalPPS), nal(3000, true, nalSEI), nal(6000, true, pic0)}, 3, 3, 0},
		// AU chỉ có end of sequence: giữ hành vi cũ ở cả hai chế độ.
		{"end_of_sequence_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, true, eos), nal(6000, true, pic0)}, 3, 3, 0},
		// SPS cụt, không đọc được seq_parameter_set_id: không ghép (không biết id để giữ), ra riêng như cũ.
		{"unparsable_sps_id_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, true, nalSPS[:4]), nal(6000, true, pic0)}, 3, 3, 0},
		// AU có SPS lẫn end of sequence: ra riêng như cũ, không tách đôi.
		{"mixed_param_set_and_eos_not_merged", []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
			nal(3000, false, nalSPS), nal(3000, true, eos), nal(6000, true, pic0)}, 3, 3, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			on := pushAll(t, Config{}, tc.in)
			off := pushAll(t, Config{DisableParamSetMerge: true}, tc.in)
			if on.AccessUnitsCompleted != tc.aus || off.AccessUnitsCompleted != tc.ausOff {
				t.Errorf("AU ghép %d, tắt ghép %d; muốn %d, %d (stats=%+v / %+v)",
					on.AccessUnitsCompleted, off.AccessUnitsCompleted, tc.aus, tc.ausOff, on, off)
			}
			if on.ParamSetMerges != tc.merges || off.ParamSetMerges != 0 {
				t.Errorf("ParamSetMerges ghép %d, tắt ghép %d; muốn %d, 0", on.ParamSetMerges, off.ParamSetMerges, tc.merges)
			}
			if on.IDRFrames != off.IDRFrames || on.WaitIDREpisodes != 0 || on.WaitingForIDR {
				t.Errorf("IDR %d/%d, chờ IDR %d (%v): ghép NAL không được làm mất IDR hay chuyển sang chờ IDR",
					on.IDRFrames, off.IDRFrames, on.WaitIDREpisodes, on.WaitingForIDR)
			}
		})
	}
}

// Review nit 1: nhiều AU chỉ có SPS/PPS liên tiếp không được cộng dồn tới mức làm hỏng IDR kế tiếp. Bản đầu
// giữ cả byte của AU không slice và ghép lại vào AU sau (vẫn không slice thì giữ tiếp): 4 cặp SPS/PPS với
// MaxAccessUnitSize 64 đã làm mất IDR (1 AU ra decoder, chờ IDR). Nay AU sau chỉ nhận 1 SPS + 1 PPS (cache).
func TestAUBoundaryRepeatedParamSetsKeepIDR(t *testing.T) {
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0)}
	const pairs = 20
	for i := range pairs {
		in = append(in, nal(uint32(3000+i), true, nalSPS), nal(uint32(3000+i), true, nalPPS))
	}
	in = append(in, nal(9000, true, idr0), nal(12000, true, pic0))
	on := pushAll(t, Config{MaxAccessUnitSize: 64}, in)
	if on.AccessUnitsCompleted != 3 || on.IDRFrames != 2 || on.WaitIDREpisodes != 0 || on.WaitingForIDR ||
		on.ParamSetMerges != 2*pairs {
		t.Fatalf("muốn 3 AU (IDR, IDR, P), 2 IDR, không chờ IDR, %d lần ghép; stats=%+v", 2*pairs, on)
	}
	off := pushAll(t, Config{MaxAccessUnitSize: 64, DisableParamSetMerge: true}, in)
	if off.AccessUnitsCompleted != 3+2*pairs || off.IDRFrames != 2 {
		t.Fatalf("tắt ghép: muốn %d AU, 2 IDR; stats=%+v", 3+2*pairs, off)
	}
}

// Review lượt 2 F2: SPS/PPS ghép vào AU sau không tính vào MaxAccessUnitSize (đã bị chặn theo số id). Bản trước
// tính vào: IDR 60 byte (kể cả start code) với giới hạn 64 bị bỏ, parser chờ IDR — tắt ghép thì IDR giải mã.
func TestAUBoundaryInsertedParamSetsNotCountedInLimit(t *testing.T) {
	big := append([]byte{0x65, 0x88}, make([]byte, 54)...)
	for i := 2; i < len(big); i++ {
		big[i] = 0x11
	}
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0), nal(3000, true, pic0),
		nal(6000, true, nalSPS), nal(6000, true, nalPPS), nal(6000, true, big), nal(9000, true, pic0)}
	on := pushAll(t, Config{MaxAccessUnitSize: 64}, in)
	if on.AccessUnitsCompleted != 4 || on.IDRFrames != 2 || on.WaitIDREpisodes != 0 || on.ParamSetMerges != 2 {
		t.Fatalf("muốn 4 AU (IDR, P, IDR lớn, P), 2 IDR, không chờ IDR, 2 lần ghép; stats=%+v", on)
	}
}

// Review lượt 4 N5: tắt merge_param_sets = như trước khi có tính năng: hết chờ IDR, IDR chỉ được ghép SPS + PPS
// cuối cùng và chúng tính vào MaxAccessUnitSize. IDR 46 byte (50 kể cả start code), giới hạn 64: bật — SPS/PPS từ
// cache không tính, IDR ra decoder; tắt — 9 + 8 + 50 = 67 > 64, IDR bị bỏ, parser vẫn chờ IDR.
func TestAUBoundaryWaitIDRParamSetsCountedWhenOff(t *testing.T) {
	idrBig := append([]byte{0x65, 0x88}, make([]byte, 44)...)
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idrBig), nal(3000, true, pic0)}
	on := pushAll(t, Config{MaxAccessUnitSize: 64}, in)
	if on.AccessUnitsCompleted != 2 || on.IDRFrames != 1 || on.WaitingForIDR {
		t.Fatalf("bật: muốn 2 AU (IDR, P), không chờ IDR; stats=%+v", on)
	}
	off := pushAll(t, Config{MaxAccessUnitSize: 64, DisableParamSetMerge: true}, in)
	if off.AccessUnitsCompleted != 0 || !off.WaitingForIDR {
		t.Fatalf("tắt: muốn 0 AU, đang chờ IDR (như trước); stats=%+v", off)
	}
}

// ppsWithID dựng PPS 4 byte có pic_parameter_set_id = id (ue(v) ở đầu payload), các bit sau đặt 1 (không có byte 0).
func ppsWithID(id int) []byte {
	v := uint32(id + 1)
	n := 0
	for v>>(n+1) != 0 {
		n++
	}
	rest := 24 - (2*n + 1)
	code := v<<rest | (1<<rest - 1)
	return []byte{0x68, byte(code >> 16), byte(code >> 8), byte(code)}
}

// Review lượt 3: cache SPS/PPS theo id giới hạn tổng ≤ MaxAccessUnitSize. Nguồn gửi nhiều PPS id khác nhau (mỗi
// gói một AU có marker): id vượt giới hạn không vào cache, AU của nó ra decoder như cũ (không ghép).
func TestAUBoundaryParamSetCacheLimit(t *testing.T) {
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0)} // cache 5 + 4 byte
	for id := 1; id <= 19; id++ {
		in = append(in, nal(3000, true, ppsWithID(id))) // 4 byte mỗi id: id 1–13 vừa (≤ 64), 14–19 vượt
	}
	in = append(in, nal(6000, true, pic0))
	on := pushAll(t, Config{MaxAccessUnitSize: 64}, in)
	if on.ParamSetMerges != 13 || on.AccessUnitsCompleted != 8 || on.WaitIDREpisodes != 0 {
		t.Fatalf("muốn 13 lần ghép, 8 AU (IDR, PPS 14–19, P), không chờ IDR; stats=%+v", on)
	}
	off := pushAll(t, Config{MaxAccessUnitSize: 64, DisableParamSetMerge: true}, in)
	if off.AccessUnitsCompleted != 21 || off.ParamSetMerges != 0 {
		t.Fatalf("tắt ghép: muốn 21 AU, 0 lần ghép; stats=%+v", off)
	}
}

// Review 2 #1: NAL chờ làm AU vượt MaxAccessUnitSize đúng lúc ghép slice (cùng picture): AU bị bỏ, parser
// phải chờ IDR kế tiếp. Lỗi cũ: slice IDR vẫn được ghép vào AU đã bỏ nên parser thôi chờ IDR, rồi gửi
// frame P không có IDR trước nó cho decoder.
func TestAUBoundaryPendingOverflowAtSlice(t *testing.T) {
	// 46 byte: IDR + start code = 50 ≤ 64 (SPS/PPS ghép từ cache không tính); thêm SPS, PPS đang chờ (17) = 67 > 64.
	idrBig := append([]byte{0x65, 0x88}, make([]byte, 44)...)
	st := pushAll(t, Config{MaxAccessUnitSize: 64}, []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idrBig),
		nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr1), nal(0, false, pic0), nal(0, false, pic0), nal(0, false, pic0)})
	if !st.WaitingForIDR || st.AccessUnitsCompleted != 0 || st.WaitIDREpisodes != 1 {
		t.Fatalf("muốn đang chờ IDR, 0 AU ra decoder, 1 đợt chờ; stats=%+v", st)
	}
	// Tắt ghép (review lượt 5 M3): SPS + PPS ghép vào IDR tính vào giới hạn như trước, nên IDR 40 byte:
	// 9 + 8 + 44 = 61 ≤ 64; SPS đang chờ đưa lên 70 > 64 đúng lúc ghép idr1 (slice sau của cùng picture).
	idr40 := append([]byte{0x65, 0x88}, make([]byte, 38)...)
	off := pushAll(t, Config{MaxAccessUnitSize: 64, DisableParamSetMerge: true}, []rtpIn{nal(0, false, nalSPS),
		nal(0, false, nalPPS), nal(0, false, idr40), nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, idr1),
		nal(0, false, pic0), nal(0, false, pic0), nal(0, false, pic0)})
	if !off.WaitingForIDR || off.AccessUnitsCompleted != 0 || off.WaitIDREpisodes != 1 {
		t.Fatalf("tắt ghép: muốn đang chờ IDR, 0 AU ra decoder, 1 đợt chờ; stats=%+v", off)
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
