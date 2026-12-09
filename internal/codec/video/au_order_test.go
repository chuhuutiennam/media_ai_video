package video

import (
	"fmt"
	"testing"
)

// Review nit 2: ghép AU không có slice không được làm sai thứ tự NAL trong access unit (H.264 7.4.1.2.3): AUD
// đứng đầu, SEI ở lại picture của nó. Chỉ AU gồm SPS/PPS được ghép; SPS/PPS ghép vào đứng sau AUD (nếu có) và
// trước mọi NAL khác của AU sau, nên SPS/PPS riêng của AU đó (mới hơn) vẫn đứng sau cùng.
func TestMergedAccessUnitNALOrder(t *testing.T) {
	sps2 := []byte{0x67, 0x42, 0xc0, 0x28, 0xda} // SPS khác (level), cùng id 0
	pps2 := []byte{0x68, 0xce, 0x3c, 0x81}
	start := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0)} // ra khỏi trạng thái chờ IDR
	cases := []struct {
		name      string
		in        []rtpIn
		want, off string
	}{
		// Như MF: SPS, PPS mỗi gói một NAL có marker, cùng ts với IDR.
		{"mf_marker_on_sps_pps", []rtpIn{nal(6000, true, nalSPS), nal(6000, true, nalPPS), nal(6000, true, idr0)},
			"[[7 8 5] [7 8 5]]", "[[7 8 5] [7] [8] [5]]"},
		// AU sau mở bằng AUD: SPS/PPS ghép vào đứng sau AUD.
		{"aud_stays_first", []rtpIn{nal(3000, true, nalSPS), nal(3000, true, nalPPS), nal(3000, false, nalAUD), nal(3000, true, pic0)},
			"[[7 8 5] [9 7 8 1]]", "[[7 8 5] [7] [8] [9 1]]"},
		// AU chỉ có AUD hay SEI có marker: không ghép, thứ tự như khi tắt.
		{"aud_sei_only_not_moved", []rtpIn{nal(3000, true, nalAUD), nal(3000, true, nalSEI), nal(3000, false, nalAUD), nal(3000, true, pic0)},
			"[[7 8 5] [9] [6] [9 1]]", "[[7 8 5] [9] [6] [9 1]]"},
		// SEI gửi sau slice của frame (có marker): ở lại frame đó, không sang frame sau.
		{"trailing_sei_not_moved", []rtpIn{nal(3000, true, pic0), nal(3000, true, nalSEI), nal(6000, true, pic0)},
			"[[7 8 5] [1] [6] [1]]", "[[7 8 5] [1] [6] [1]]"},
		// AU sau mang SPS/PPS mới của chính nó: SPS/PPS ghép (cũ) đứng trước, của AU (mới) đứng sau cùng.
		{"own_param_sets_last", []rtpIn{nal(3000, true, nalSPS), nal(3000, true, nalPPS), stapA(3000, false, sps2, pps2), nal(3000, true, idr0)},
			"[[7 8 5] [7 8 7 8 5]]", "[[7 8 5] [7] [8] [7 8 5]]"},
		// Review lượt 2 F1: nhiều PPS id trong một AU không slice — giữ đủ cả hai, không chỉ PPS cuối.
		{"multiple_pps_ids_one_au", []rtpIn{stapA(3000, true, nalSPS, nalPPS, nalPPS1), nal(3000, true, idr0)},
			"[[7 8 5] [7 8 8 5]]", "[[7 8 5] [7 8 8] [5]]"},
		// Như trên, mỗi NAL một gói có marker (mỗi gói một AU không slice).
		{"multiple_pps_ids_separate_aus", []rtpIn{nal(3000, true, nalSPS), nal(3000, true, nalPPS), nal(3000, true, nalPPS1),
			nal(3000, true, idr0)},
			"[[7 8 5] [7 8 8 5]]", "[[7 8 5] [7] [8] [8] [5]]"},
		// Cùng PPS id gửi hai lần: cache theo id giữ một bản (mới nhất), AU sau nhận 1 SPS + 1 PPS, không cộng dồn.
		{"same_pps_id_once", []rtpIn{nal(3000, true, nalPPS), nal(3000, true, pps2), nal(3000, true, idr0)},
			"[[7 8 5] [7 8 5]]", "[[7 8 5] [8] [8] [5]]"},
		// SPS/PPS mang ts riêng, AU đóng do timestamp đổi.
		{"own_ts_closed_by_ts_change", []rtpIn{nal(3000, false, pic0), nal(4500, false, nalSPS), nal(4500, false, nalPPS),
			nal(6000, false, idr0), nal(9000, false, pic0)},
			"[[7 8 5] [1] [7 8 5]]", "[[7 8 5] [1] [7 8] [5]]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := append(append([]rtpIn{}, start...), tc.in...)
			for _, merge := range []bool{true, false} {
				want := tc.want
				if !merge {
					want = tc.off
				}
				if got := fmt.Sprint(nalTypes(probe(t, merge, in, -1))); got != want {
					t.Errorf("merge=%v: AU %s, muốn %s", merge, got, want)
				}
			}
		})
	}
}

// probe chạy parser trên các gói; gap ≥ 0: sequence RTP nhảy 1 trước gói gap (mất một gói).
func probe(t *testing.T, merge bool, in []rtpIn, gap int) [][]probeNAL {
	t.Helper()
	seqs, ts, markers, payloads := make([]uint16, len(in)), make([]uint32, len(in)), make([]bool, len(in)), make([][]byte, len(in))
	seq := uint16(1000)
	for i, p := range in {
		if i == gap {
			seq++
		}
		seqs[i], ts[i], markers[i], payloads[i] = seq, p.ts, p.marker, p.payload
		seq++
	}
	aus, err := probeAccessUnits(merge, seqs, ts, markers, payloads)
	if err != nil {
		t.Fatal(err)
	}
	return aus
}

func nalTypes(aus [][]probeNAL) [][]int {
	out := make([][]int, len(aus))
	for i, au := range aus {
		out[i] = []int{}
		for _, n := range au {
			out[i] = append(out[i], n.Type)
		}
	}
	return out
}

// Review lượt 3 (R1, có từ trước): nhiều PPS id tới trước IDR đầu (parser đang chờ IDR) — cache theo id nên IDR
// đầu nhận đủ SPS, PPS 0, PPS 1. Cache 1 bản cũ chỉ giữ PPS cuối: slice dùng PPS 0 không giải mã được cả GOP đầu.
// Lượt 4 N5: tắt merge_param_sets = như trước khi có tính năng (cache 1 bản: SPS + PPS 1).
func TestStartupParamSetsAllIDs(t *testing.T) {
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, false, nalPPS1), nal(0, true, idr0)}
	for merge, want := range map[bool]string{true: "[[7 8 8 5]]", false: "[[7 8 5]]"} {
		if got := fmt.Sprint(nalTypes(probe(t, merge, in, -1))); got != want {
			t.Errorf("merge=%v: AU %s, muốn %s", merge, got, want)
		}
	}
}

// Review lượt 3 (R5, có từ trước): SPS cụt (không đọc được seq_parameter_set_id) không ghi đè SPS tốt trong
// cache: IDR sau khi mất gói được ghép SPS 5 byte, không phải SPS cụt 4 byte. AU chỉ có SPS cụt ra decoder riêng.
// Lượt 4 N5: tắt merge_param_sets = như trước (SPS cuối cùng, kể cả bản cụt).
func TestTruncatedSPSNotCached(t *testing.T) {
	in := []rtpIn{nal(0, false, nalSPS), nal(0, false, nalPPS), nal(0, true, idr0),
		nal(3000, true, nalSPS[:4]), nal(6000, true, pic0), nal(9000, true, idr0)}
	for merge, want := range map[bool]string{
		true:  "[[{7 5} {8 4} {5 4}] [{7 4}] [{1 4}] [{7 5} {8 4} {5 4}]]",
		false: "[[{7 5} {8 4} {5 4}] [{7 4}] [{1 4}] [{7 4} {8 4} {5 4}]]",
	} {
		aus := probe(t, merge, in, 5) // mất gói trước IDR 9000: chờ IDR, IDR được ghép SPS/PPS
		if got := fmt.Sprint(aus); got != want {
			t.Errorf("merge=%v: AU %s, muốn %s", merge, got, want)
		}
	}
}
