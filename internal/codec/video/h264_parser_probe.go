package video

/*
#include <stddef.h>
#include <stdint.h>
int video_h264_parser_probe(int merge_param_sets, const uint8_t* data, const size_t* offs, const uint32_t* ts,
                            const uint8_t* markers, const uint16_t* seqs, int n, int* out, int cap);
*/
import "C"

import "fmt"

// probeNAL là một NAL trong access unit parser đưa ra: loại (5 bit thấp của header) và số byte (kể cả header).
type probeNAL struct{ Type, Size int }

// probeAccessUnits chỉ test dùng (cgo không dùng được trong _test.go): đẩy các gói RTP H.264 qua riêng
// H264RtpParser và trả các NAL của từng access unit parser đưa ra, theo thứ tự — để kiểm thứ tự NAL trong access
// unit mà Decoder không trả ra. mergeParamSets: ngược với Config.DisableParamSetMerge.
func probeAccessUnits(mergeParamSets bool, seqs []uint16, ts []uint32, markers []bool, payloads [][]byte) ([][]probeNAL, error) {
	n := len(payloads)
	if n == 0 || len(seqs) != n || len(ts) != n || len(markers) != n {
		return nil, fmt.Errorf("số gói không khớp: seq %d, ts %d, marker %d, payload %d", len(seqs), len(ts), len(markers), n)
	}
	var data []byte
	offs := make([]C.size_t, 0, n+1)
	cts := make([]C.uint32_t, n)
	cmarkers := make([]C.uint8_t, n)
	cseqs := make([]C.uint16_t, n)
	for i, p := range payloads {
		if len(p) == 0 {
			return nil, fmt.Errorf("gói %d: payload rỗng", i)
		}
		offs = append(offs, C.size_t(len(data)))
		data = append(data, p...)
		cts[i] = C.uint32_t(ts[i])
		cseqs[i] = C.uint16_t(seqs[i])
		if markers[i] {
			cmarkers[i] = 1
		}
	}
	offs = append(offs, C.size_t(len(data)))
	out := make([]C.int, 8192)
	written := int(C.video_h264_parser_probe(boolToCInt(mergeParamSets), (*C.uint8_t)(&data[0]), &offs[0], &cts[0],
		&cmarkers[0], &cseqs[0], C.int(n), &out[0], C.int(len(out))))
	if written > len(out) {
		return nil, fmt.Errorf("kết quả %d phần tử, vượt bộ đệm %d", written, len(out))
	}
	var aus [][]probeNAL
	cur := []probeNAL{}
	for i := 0; i < written; i++ {
		if out[i] < 0 {
			aus = append(aus, cur)
			cur = []probeNAL{}
			continue
		}
		if i+1 >= written || out[i+1] < 0 {
			return nil, fmt.Errorf("kết quả lệch ở phần tử %d", i)
		}
		cur = append(cur, probeNAL{int(out[i]), int(out[i+1])})
		i++
	}
	return aus, nil
}
