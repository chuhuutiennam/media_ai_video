package video

import (
	"testing"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"
)

// Review lần 4 #1: RTP timestamp lùi quá mốc frame đầu (lùi nhiều hơn khoảng đã chạy kể từ frame đầu) —
// Extend giữ nguyên giá trị wire (~2^32), trước đây ToMilliseconds đổi nó thành ~47 721 000 ms (~13 h): tắt
// arrival_timestamp thì AI dừng tới hết cuộc gọi, bật thì timestamp_ms nhảy 13 h. Mong muốn: timestamp_ms 0
// như mẫu nằm trước frame đầu; extended_rtp_timestamp vẫn là giá trị wire.
func TestDecoder_RTPBackwardsBeforeOrigin(t *testing.T) {
	requireFFmpeg(t)
	groups := genH264RTPFrameGroupsGOP(t, 160, 120, 15, 2, 30)
	for _, tc := range []struct {
		name string
		ts   func(i int) int64 // RTP timestamp frame i (có thể âm: gửi dạng wire 32 bit)
	}{
		// frame 0..9: 1000 + 6000 i (cao nhất 55000); từ frame 10 lùi 100000 tick rồi tăng tiếp, qua 0 ở frame 17.
		{"jump_back_mid_call", func(i int) int64 {
			if i < 10 {
				return 1000 + 6000*int64(i)
			}
			return 55000 - 100000 + 6000*int64(i-9)
		}},
		// frame đầu ts 1000, frame sau sớm hơn 3000 tick rồi tăng tiếp. Fixture Baseline: mỗi frame ra ngay sau
		// AU của nó (đường reorder: TestDecoder_ReorderedFrameBeforeOrigin).
		{"first_ts_near_zero", func(i int) int64 {
			if i == 0 {
				return 1000
			}
			return 1000 - 3000 + 6000*int64(i-1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := NewDecoder(Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer dec.Close()
			seq := uint16(100)
			var frames []*Frame
			for i, pkts := range groups {
				ts := uint32(tc.ts(i))
				for _, p := range pkts {
					frames = append(frames, pushDrain(t, dec, seq, ts, p.Marker, p.Payload)...)
					seq++
				}
			}
			if len(frames) != len(groups) {
				t.Fatalf("giải mã %d frame, muốn %d", len(frames), len(groups))
			}
			for i, f := range frames {
				ts := tc.ts(i)
				want := int64(0) // trước frame đầu (kể cả lùi quá mốc 0) → 0
				if ts >= 1000 {
					want = (ts - 1000) * 1000 / 90000
				}
				if f.TimestampMs != want {
					t.Errorf("frame %d (RTP ts %d): timestamp_ms %d, muốn %d", i, uint32(ts), f.TimestampMs, want)
				}
				if ts < 0 && f.ExtendedRTPTimestamp != uint64(uint32(ts)) {
					t.Errorf("frame %d: extended_rtp_timestamp %d, muốn giữ giá trị wire %d", i, f.ExtendedRTPTimestamp, uint32(ts))
				}
			}
		})
	}
}

// Review lần 5 #3: frame trước gốc ra muộn qua bộ đệm reorder (ToMilliseconds chạy sau vài lần Extend). Stream
// có B-frame: AU 1 là P (giải mã trước, hiển thị sau 2 B) mang RTP ts trước gốc; các AU khác ts = 1000 + pts.
// Muốn: frame đó timestamp_ms 0 (extended_rtp_timestamp giữ giá trị wire), frame khác theo công thức. Giới hạn đã
// biết (docs giai-phap-video-rtp-mf-compat.md §6): nếu trong lúc frame chờ, RTP tiến gần 2^32 tick (hai bước
// ~2^31 tick, mỗi bước ~6.6 h) thì không nhận ra — chỉ ở luồng có B-frame với timestamp rác.
func TestDecoder_ReorderedFrameBeforeOrigin(t *testing.T) {
	aus, pts := genBFrameAUs(t)
	const wire = uint32(1<<32 - 1000) // lùi 2000 tick so với frame đầu (1000) → trước gốc
	ts := make([]uint32, len(aus))
	for i := range aus {
		ts[i] = uint32(1000 + pts[i])
	}
	if pts[1] <= pts[2] {
		t.Fatalf("fixture: AU 1 không hiển thị sau AU 2 (pts %v)", pts[:4])
	}
	ts[1] = wire
	packetizer := rtp.NewPacketizer(1200, 96, 0xC0FFEE, &codecs.H264Payloader{}, rtp.NewFixedSequencer(1), 90000)
	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	seen := -1 // chỉ số AU vừa đẩy khi frame mang giá trị wire ra
	n := 0
	for i, nals := range aus {
		for _, p := range packetizer.Packetize(annexBEncode(nals), 0) {
			if _, err := dec.PushRTP(p.SequenceNumber, ts[i], p.Marker, p.Payload); err != nil {
				t.Fatal(err)
			}
			for {
				f, ok := dec.ReceiveFrame()
				if !ok {
					break
				}
				n++
				want := (int64(f.RTPTimestamp) - 1000) * 1000 / 90000
				if f.RTPTimestamp == wire {
					seen, want = i, 0
					if f.ExtendedRTPTimestamp != uint64(wire) {
						t.Errorf("extended_rtp_timestamp %d, muốn giữ giá trị wire %d", f.ExtendedRTPTimestamp, wire)
					}
				}
				if f.TimestampMs != want {
					t.Errorf("frame RTP ts %d: timestamp_ms %d, muốn %d", f.RTPTimestamp, f.TimestampMs, want)
				}
			}
		}
	}
	if seen < 3 {
		t.Fatalf("frame AU 1 ra khi đẩy AU %d — không đi qua bộ đệm reorder (muốn ≥ 3); %d frame", seen, n)
	}
}
