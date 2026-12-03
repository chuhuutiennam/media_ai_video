package rtpcapture

import (
	"encoding/binary"
	"math"
	"sort"
	"time"
)

// H264Frame là một frame (access unit) H264 ráp từ các gói RTP cùng timestamp, theo
// packetization-mode=1 mà gateway khai báo trong SDP (gói đơn, STAP-A, FU-A).
type H264Frame struct {
	Index     int
	Timestamp uint32    // RTP timestamp (90 kHz)
	Time      time.Time // giờ bắt gói đầu của frame
	SeqFirst  int64
	SeqLast   int64
	IDR       bool
	// Broken: frame thiếu dữ liệu vì mất gói hoặc gói không hỗ trợ. NAL hỏng đã bị bỏ, phần còn
	// lại vẫn nằm trong Data (có thể rỗng).
	Broken bool
	Data   []byte // Annex-B: mỗi NAL có start code 00 00 00 01
}

// H264Stats tóm tắt việc ráp frame.
type H264Stats struct {
	Frames       int `json:"frames"`
	BrokenFrames int `json:"broken_frames"`
	// DroppedNALs: số NAL tối thiểu bị bỏ vì thiếu mảnh FU-A. Sau chỗ mất gói không biết mảnh lẻ thuộc
	// NAL nào, nên các mảnh lẻ liền nhau chỉ tính là một NAL.
	DroppedNALs   int `json:"dropped_nals"`
	Unsupported   int `json:"unsupported_packets"` // STAP-B, MTAP, FU-B, type 0/30/31 hoặc gói hỏng
	MissingMarker int `json:"missing_marker"`      // frame kết thúc không có marker dù không mất gói
	IDRFrames     int `json:"idr_frames"`
	SPS           int `json:"sps"`
	PPS           int `json:"pps"`
	Duplicates    int `json:"duplicates_skipped"`
	Padding       int `json:"padding_packets"` // gói không có payload (chỉ padding, keepalive): giữ liên tục seq, bỏ qua
	// RepeatedTimestamps: frame mở sau một gói có marker mà vẫn cùng RTP timestamp với frame trước.
	RepeatedTimestamps int `json:"repeated_timestamps"`
	// MissingFirstSlice: frame không mất gói nhưng slice đầu tiên có first_mb_in_slice ≠ 0, tức thiếu
	// các slice đầu (thường do capture bắt đầu giữa frame nhiều slice). Frame được đánh dấu hỏng. Frame mở
	// ngay sau chỗ mất gói (hoặc dãy số bắt đầu lại) chỉ được đánh dấu hỏng: slice đầu có thể đã mất ở đó.
	MissingFirstSlice int `json:"missing_first_slice"`
}

var annexBStartCode = []byte{0, 0, 0, 1}

// DepacketizeH264 ráp các gói của một luồng thành frame H264 theo thứ tự Seq: bỏ gói trùng,
// sắp lại gói đến muộn, bỏ NAL thiếu mảnh và đánh dấu frame hỏng thay vì ghép dữ liệu sai.
//
// Khi mất gói ở ranh giới hai frame: nếu frame trước chưa có marker thì đuôi của nó bị mất (frame
// trước hỏng); nếu đã có marker thì phần mất là đầu frame sau hoặc cả frame ở giữa (frame sau hỏng).
// Chỗ dãy số bắt đầu lại (Packet.Restart) không biết có mất gói hay không: NAL FU-A đang ráp bị bỏ và
// frame chưa có marker bị coi là hỏng, còn frame mới chỉ hỏng khi thiếu đầu (mảnh FU-A lẻ, thiếu slice đầu).
func DepacketizeH264(packets []Packet) ([]H264Frame, H264Stats) {
	d := &h264Depacketizer{}
	ordered := make([]Packet, 0, len(packets))
	for _, p := range packets {
		if p.Duplicate {
			d.stats.Duplicates++
			continue
		}
		ordered = append(ordered, p)
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	gap, restart := false, false
	for i, p := range ordered {
		gap = gap || i > 0 && p.Seq != ordered[i-1].Seq+1
		restart = restart || p.Restart
		if len(p.RTP.Payload) == 0 {
			d.stats.Padding++ // chỉ giữ liên tục seq; mất gói ngay trước nó được báo ở gói có dữ liệu kế tiếp
			continue
		}
		d.push(p, gap, restart)
		gap, restart = false, false
	}
	if d.cur != nil {
		if !d.marker {
			d.cur.Broken = true // capture kết thúc giữa frame
		}
		d.finish()
	}
	return d.frames, d.stats
}

type h264Depacketizer struct {
	frames    []H264Frame
	stats     H264Stats
	cur       *H264Frame
	marker    bool   // gói cuối của frame hiện tại có marker
	fua       []byte // NAL FU-A đang ráp; nil: không có
	orphan    bool   // đang ở giữa một NAL FU-A đã bị bỏ: bỏ qua các mảnh còn lại của nó
	slice     bool   // frame hiện tại đã có slice
	cutBefore bool   // frame hiện tại mở ngay sau chỗ mất gói hoặc dãy số bắt đầu lại
}

// push thêm gói kế tiếp theo Seq. gap: thiếu gói ngay trước p; restart: dãy số bắt đầu lại ngay trước p
// (có thể đã mất gói ở đó).
func (d *h264Depacketizer) push(p Packet, gap, restart bool) {
	cut := gap || restart
	if cut && d.fua != nil {
		d.dropFUA()
	}
	// Marker kết thúc access unit (RFC 6184), nên gói sau nó mở frame mới kể cả khi cùng timestamp.
	if d.cur == nil || d.marker || p.RTP.Timestamp != d.cur.Timestamp {
		prevMarker := d.cur == nil || d.marker
		if d.cur != nil {
			if cut && !d.marker {
				d.cur.Broken = true // mất đuôi frame trước
			}
			if d.marker && p.RTP.Timestamp == d.cur.Timestamp {
				d.stats.RepeatedTimestamps++
			}
			d.finish()
		}
		d.cur = &H264Frame{Index: len(d.frames), Timestamp: p.RTP.Timestamp, Time: p.Time, SeqFirst: p.Seq}
		d.orphan = false
		d.slice = false
		d.cutBefore = cut
		if gap && prevMarker {
			d.cur.Broken = true // mất đầu frame này, hoặc cả frame ở giữa
		}
	} else if cut {
		d.cur.Broken = true // mất gói bên trong frame
	}
	d.cur.SeqLast = p.Seq
	d.marker = p.RTP.Marker
	d.payload(p.RTP.Payload)
}

func (d *h264Depacketizer) payload(b []byte) {
	if len(b) == 0 {
		d.unsupported()
		return
	}
	switch t := b[0] & 0x1f; {
	case t >= 1 && t <= 23:
		d.endNAL()
		d.emit(b)
	case t == 24: // STAP-A
		d.endNAL()
		for rest := b[1:]; len(rest) > 0; {
			if len(rest) < 2 {
				d.unsupported()
				return
			}
			size := int(binary.BigEndian.Uint16(rest))
			rest = rest[2:]
			if size == 0 || size > len(rest) {
				d.unsupported()
				return
			}
			d.emit(rest[:size])
			rest = rest[size:]
		}
	case t == 28: // FU-A
		if len(b) < 2 {
			d.endNAL()
			d.unsupported()
			return
		}
		start, end := b[1]&0x80 != 0, b[1]&0x40 != 0
		switch {
		case start:
			d.endNAL()
			d.fua = append([]byte{b[0]&0xe0 | b[1]&0x1f}, b[2:]...)
		case d.fua != nil:
			d.fua = append(d.fua, b[2:]...)
		case !d.orphan: // mảnh giữa/cuối của một NAL đã mất mảnh đầu
			d.orphan = true
			d.stats.DroppedNALs++
			d.cur.Broken = true
		}
		if end {
			if d.fua != nil {
				d.emit(d.fua)
				d.fua = nil
			}
			d.orphan = false
		}
	default:
		d.endNAL()
		d.unsupported()
	}
}

// endNAL: một NAL mới bắt đầu; NAL FU-A chưa đủ mảnh trước đó bị bỏ.
func (d *h264Depacketizer) endNAL() {
	if d.fua != nil {
		d.dropFUA()
	}
	d.orphan = false
}

func (d *h264Depacketizer) dropFUA() {
	d.fua = nil
	d.orphan = true
	d.stats.DroppedNALs++
	d.cur.Broken = true
}

func (d *h264Depacketizer) unsupported() {
	d.stats.Unsupported++
	d.cur.Broken = true
}

func (d *h264Depacketizer) emit(nal []byte) {
	t := nal[0] & 0x1f
	if (t == 1 || t == 5) && !d.slice {
		d.slice = true
		// Slice header bắt đầu bằng first_mb_in_slice ue(v); giá trị 0 mã hoá thành một bit 1.
		if len(nal) > 1 && nal[1]&0x80 == 0 && !d.cur.Broken {
			d.cur.Broken = true
			if !d.cutBefore {
				d.stats.MissingFirstSlice++
			}
		}
	}
	switch t {
	case 5:
		d.cur.IDR = true
	case 7:
		d.stats.SPS++
	case 8:
		d.stats.PPS++
	}
	d.cur.Data = append(d.cur.Data, annexBStartCode...)
	d.cur.Data = append(d.cur.Data, nal...)
}

func (d *h264Depacketizer) finish() {
	if d.fua != nil {
		d.dropFUA() // frame kết thúc khi NAL FU-A chưa đủ mảnh
	}
	f := d.cur
	if !d.marker && !f.Broken {
		d.stats.MissingMarker++
	}
	d.stats.Frames++
	if f.Broken {
		d.stats.BrokenFrames++
	}
	if f.IDR {
		d.stats.IDRFrames++
	}
	d.frames = append(d.frames, *f)
	d.cur = nil
}

// FrameGap là một khoảng bất thường ngay trước frame AfterFrame+1 (thứ tự giải mã).
type FrameGap struct {
	AfterFrame int `json:"after_frame"`
	// RTPMs: từ frame liền trước frame AfterFrame+1 theo thứ tự hiển thị (RTP timestamp; khác frame
	// AfterFrame khi có B-frame): MF bỏ frame / đứng hình.
	RTPMs     float64 `json:"rtp_ms"`
	CaptureMs float64 `json:"capture_ms"` // từ frame AfterFrame, theo giờ bắt gói: mạng hoặc MF gửi trễ
}

// FrameTiming tóm tắt nhịp frame của luồng.
type FrameTiming struct {
	FPS                  float64    `json:"fps"` // 1000 / IntervalMedianMs
	IntervalMedianMs     float64    `json:"interval_median_ms"`
	IntervalMaxMs        float64    `json:"interval_max_ms"`
	CaptureIntervalMaxMs float64    `json:"capture_interval_max_ms"`
	GapCount             int        `json:"gap_count"`       // khoảng RTP > 2× trung vị hoặc giờ bắt > 3× trung vị
	Gaps                 []FrameGap `json:"gaps"`            // tối đa maxGaps khoảng đầu tiên
	FirstIDRFrame        int        `json:"first_idr_frame"` // -1: không có IDR; các frame trước nó không giải mã được
	// MaxFramesBetweenIDR: số frame lớn nhất từ một IDR tới IDR kế tiếp, hoặc tới hết luồng với IDR cuối.
	MaxFramesBetweenIDR int `json:"max_frames_between_idr"`
}

const maxGaps = 50

// H264Timing tính nhịp frame từ RTP timestamp và giờ bắt gói. Frame đến theo thứ tự giải mã; khi có
// B-frame thứ tự hiển thị (RTP timestamp) khác thứ tự đó, nên nhịp RTP tính trên timestamp đã sắp xếp,
// còn nhịp giờ bắt tính theo thứ tự đến.
func H264Timing(frames []H264Frame) FrameTiming {
	t := FrameTiming{FirstIDRFrame: -1, Gaps: []FrameGap{}}
	lastIDR := -1
	for i, f := range frames {
		if f.IDR {
			if lastIDR < 0 {
				t.FirstIDRFrame = i
			} else {
				t.MaxFramesBetweenIDR = max(t.MaxFramesBetweenIDR, i-lastIDR)
			}
			lastIDR = i
		}
	}
	if lastIDR >= 0 {
		t.MaxFramesBetweenIDR = max(t.MaxFramesBetweenIDR, len(frames)-lastIDR)
	}
	rtpMs := presentationIntervals(frames)
	var deltas []float64
	for i := 1; i < len(frames); i++ {
		if rtpMs[i] > 0 {
			deltas = append(deltas, rtpMs[i])
		}
		t.IntervalMaxMs = max(t.IntervalMaxMs, round3(rtpMs[i]))
		t.CaptureIntervalMaxMs = max(t.CaptureIntervalMaxMs, round3(captureInterval(frames[i-1], frames[i])))
	}
	if len(deltas) == 0 {
		return t
	}
	sort.Float64s(deltas)
	median := deltas[len(deltas)/2]
	t.IntervalMedianMs = round3(median)
	t.FPS = round3(1000 / median)
	for i := 1; i < len(frames); i++ {
		captureMs := captureInterval(frames[i-1], frames[i])
		if rtpMs[i] > 2*median || captureMs > 3*median {
			t.GapCount++
			if len(t.Gaps) < maxGaps {
				t.Gaps = append(t.Gaps, FrameGap{AfterFrame: i - 1, RTPMs: round3(rtpMs[i]), CaptureMs: round3(captureMs)})
			}
		}
	}
	return t
}

// presentationIntervals trả, cho mỗi frame, khoảng RTP (ms) từ frame liền trước nó theo thứ tự hiển thị;
// 0 với frame hiển thị đầu tiên. Timestamp được mở rộng qua vòng 32 bit theo thứ tự đến.
func presentationIntervals(frames []H264Frame) []float64 {
	type pts struct {
		ts    int64
		frame int
	}
	order := make([]pts, len(frames))
	var ts int64
	for i, f := range frames {
		if i > 0 {
			ts += int64(int32(f.Timestamp - frames[i-1].Timestamp))
		}
		order[i] = pts{ts: ts, frame: i}
	}
	sort.SliceStable(order, func(a, b int) bool { return order[a].ts < order[b].ts })
	out := make([]float64, len(frames))
	for j := 1; j < len(order); j++ {
		out[order[j].frame] = float64(order[j].ts-order[j-1].ts) / 90
	}
	return out
}

func captureInterval(prev, cur H264Frame) float64 {
	return float64(cur.Time.Sub(prev.Time)) / float64(time.Millisecond)
}

func round3(v float64) float64 { return math.Round(v*1000) / 1000 }
