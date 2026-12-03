package video

// Tái hiện đầu vào MF thật (trace server 2026-12-03, data/trace/ingress-20261203-152510-0001.pcap):
// MF gửi RTP H.264 với timestamp luôn 0 và không bật marker ở gói nào (FU-A, mỗi frame một slice,
// SPS/PPS trước mỗi IDR). h264_rtp_parser.cpp chỉ đóng access unit khi có marker hoặc timestamp đổi,
// nên với luồng này không AU nào được giải mã. Các test ghi hành vi mong muốn: mỗi frame vẫn được
// giải mã; frame cuối chưa có frame sau để đóng thì được phép thiếu.

import (
	"os"
	"path/filepath"
	"testing"

	"media-ai-gateway/internal/debug/rtpcapture"
)

// mfTracePath: trace thật, không nằm trong repo. MF_TRACE_PCAP ghi đè đường dẫn mặc định.
func mfTracePath() string {
	if p := os.Getenv("MF_TRACE_PCAP"); p != "" {
		return p
	}
	return filepath.Join("..", "..", "..", "data", "trace", "ingress-20261203-152510-0001.pcap")
}

// pushDrain đẩy một gói rồi rút mọi frame sẵn sàng, như sessionVideoPipeline.push.
func pushDrain(t *testing.T, dec *Decoder, seq uint16, ts uint32, marker bool, payload []byte) []*Frame {
	t.Helper()
	if _, err := dec.PushRTP(seq, ts, marker, payload); err != nil {
		t.Logf("push_rtp seq %d: %v", seq, err)
	}
	var out []*Frame
	for {
		f, ok := dec.ReceiveFrame()
		if !ok {
			return out
		}
		out = append(out, f)
	}
}

// vclStart: gói mở đầu một slice (gói đơn type 1/5, hoặc mảnh FU-A đầu của slice); trả type NAL.
func vclStart(payload []byte) (byte, bool) {
	switch nt := payload[0] & 0x1f; nt {
	case 1, 5:
		return nt, true
	case 28:
		if len(payload) > 1 && payload[1]&0x80 != 0 {
			if inner := payload[1] & 0x1f; inner == 1 || inner == 5 {
				return inner, true
			}
		}
	}
	return 0, false
}

// Fixture x264 giống MF (Baseline 480x640, mỗi frame một slice, SPS/PPS trước mỗi IDR), mọi gói
// timestamp 0 và không marker.
func TestDecoder_MFZeroTimestampNoMarker(t *testing.T) {
	requireFFmpeg(t)
	const fps, seconds, gop = 15, 3, 15
	groups := genH264RTPFrameGroupsGOP(t, 480, 640, fps, seconds, gop)

	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()

	var frames []*Frame
	fua := 0
	for _, g := range groups {
		for _, p := range g {
			if p.Payload[0]&0x1f == 28 {
				fua++
			}
			frames = append(frames, pushDrain(t, dec, p.SequenceNumber, 0, false, p.Payload)...)
		}
	}
	st := dec.Stats()
	t.Logf("fixture %d AU (%d gói FU-A); giải mã %d frame; stats: packets=%d au_completed=%d idr=%d decoded=%d decode_errors=%d waiting_idr=%v",
		len(groups), fua, len(frames), st.RTPPacketsInput, st.AccessUnitsCompleted, st.IDRFrames, st.DecodedFrames, st.DecodeErrors, st.WaitingForIDR)
	if want := len(groups) - 1; len(frames) < want {
		t.Fatalf("luồng kiểu MF (timestamp 0, không marker): giải mã %d/%d frame, muốn >= %d", len(frames), len(groups), want)
	}
}

// Trace thật từ server: đẩy từng gói của mỗi luồng H.264 qua decoder như gateway (listener bỏ gói không
// payload; capture trên interface thật không có gói trùng nhưng vẫn bỏ cho chắc).
func TestDecoder_MFTraceReplay(t *testing.T) {
	path := mfTracePath()
	if _, err := os.Stat(path); err != nil {
		t.Skipf("không có trace MF (%v); đặt MF_TRACE_PCAP", err)
	}
	c, err := rtpcapture.Read([]string{path}, rtpcapture.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Không dùng rtpcapture.H264Streams: hàm đó đòi ít nhất một gói có marker, nên bỏ qua mọi luồng MF này.
	var streams []*rtpcapture.Stream
	for _, s := range c.Streams {
		if s.SPS && s.PPS {
			streams = append(streams, s)
		}
	}
	if len(streams) == 0 {
		t.Fatal("trace không có luồng H.264 (SPS/PPS)")
	}
	for _, s := range streams {
		t.Run(s.Destination, func(t *testing.T) {
			dec, err := NewDecoder(Config{})
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			defer dec.Close()

			var frames []*Frame
			packets, markers, tsChanges, slices, fromIDR := 0, 0, 0, 0, 0
			seenIDR := false
			var lastTS uint32
			for i, p := range s.RTPPackets() {
				if p.Duplicate || len(p.RTP.Payload) == 0 {
					continue
				}
				packets++
				if p.RTP.Marker {
					markers++
				}
				if i > 0 && p.RTP.Timestamp != lastTS {
					tsChanges++
				}
				lastTS = p.RTP.Timestamp
				if nt, ok := vclStart(p.RTP.Payload); ok {
					slices++
					seenIDR = seenIDR || nt == 5
					if seenIDR {
						fromIDR++
					}
				}
				frames = append(frames, pushDrain(t, dec, p.RTP.SequenceNumber, p.RTP.Timestamp, p.RTP.Marker, p.RTP.Payload)...)
			}
			st := dec.Stats()
			t.Logf("%s ssrc=%d: %d gói, marker %d, RTP timestamp đổi %d lần (gói đầu %d); %d slice, %d từ IDR đầu; "+
				"giải mã %d frame; stats: au_completed=%d idr=%d decoded=%d decode_errors=%d corrupted_au=%d waiting_idr=%v",
				s.Destination, s.SSRC, packets, markers, tsChanges, s.RTPPackets()[0].RTP.Timestamp, slices, fromIDR,
				len(frames), st.AccessUnitsCompleted, st.IDRFrames, st.DecodedFrames, st.DecodeErrors, st.CorruptedAccessUnits, st.WaitingForIDR)
			if want := fromIDR - 1; len(frames) < want {
				t.Errorf("giải mã %d frame, muốn >= %d (slice từ IDR đầu, trừ frame cuối chưa đóng)", len(frames), want)
			}
		})
	}
}
