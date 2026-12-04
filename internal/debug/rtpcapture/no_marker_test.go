package rtpcapture_test

import (
	"encoding/json"
	"testing"

	"media-ai-gateway/internal/debug/rtpcapture"
	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

// F5: gói mở một picture = slice có first_mb_in_slice = 0 (bit đầu sau header NAL là 1), dạng gói đơn,
// mảnh FU-A đầu hoặc trong STAP-A. Đếm được frame của nguồn không bật marker (MF thật).
func TestStartsPicture(t *testing.T) {
	cases := []struct {
		name    string
		payload []byte
		want    bool
	}{
		{"idr", []byte{0x65, 0x88}, true},
		{"p_slice", []byte{0x41, 0x9a}, true},
		{"p_slice_not_first", []byte{0x41, 0x1a}, false},
		{"non_reference_slice", []byte{0x01, 0x9a}, true},
		{"data_partition_a", []byte{0x22, 0x80}, true},
		{"sps", sps, false},
		{"sei", []byte{0x06, 0x05, 0x01}, false},
		{"fua_start_idr", []byte{0x7c, 0x85, 0x88}, true},
		{"fua_start_not_first", []byte{0x7c, 0x85, 0x08}, false},
		{"fua_middle", []byte{0x7c, 0x05, 0x88}, false},
		{"fua_end", []byte{0x7c, 0x45, 0x88}, false},
		{"fua_start_no_slice_byte", []byte{0x7c, 0x85}, false},
		{"stapa_param_sets_and_idr", stapAOf(sps, pps, idr), true},
		{"stapa_param_sets", stapAOf(sps, pps), false},
		{"forbidden_bit", []byte{0xe5, 0x88}, false},
		{"slice_header_missing", []byte{0x65}, false},
		{"empty", nil, false},
	}
	for _, tc := range cases {
		if got := rtpcapture.StartsPicture(tc.payload); got != tc.want {
			t.Errorf("%s: StartsPicture(% x) = %v, want %v", tc.name, tc.payload, got, tc.want)
		}
	}
}

// F5 (trace MF 2026-12-03): luồng RTP timestamp luôn 0, không bật marker vẫn là luồng H.264 (mock sender
// --inspect/--pcap-stream thấy nó); Pictures đếm picture, không tính gói trùng.
func TestH264StreamsAcceptsStreamWithoutMarker(t *testing.T) {
	big := make([]byte, 300)
	big[0] = 0x88
	noMarker := func(ms int, dst string, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: dst,
			RTP: capturetest.RTP(seq, 0, 1111, 96, false, payload)}
	}
	mfStream := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return noMarker(ms, "10.0.0.2:20008", seq, payload)
	}
	p := mfStream(120, 7, pSl)
	c := read(t, rtpcapture.Options{}, write(t, "mf.pcap", []capturetest.Packet{
		mfStream(0, 1, sps), mfStream(0, 2, pps),
		mfStream(0, 3, append([]byte{0x7c, 0x85}, big[:100]...)), mfStream(0, 4, append([]byte{0x7c, 0x05}, big[100:200]...)),
		mfStream(0, 5, append([]byte{0x7c, 0x45}, big[200:]...)),
		mfStream(60, 6, pSl), p, again(p, 121), mfStream(180, 8, pSl),
		// SPS/PPS mà không có slice: không phải luồng có frame.
		noMarker(0, "10.0.0.2:20010", 1, sps), noMarker(0, "10.0.0.2:20010", 2, pps),
	}))
	if len(c.Streams) != 2 {
		t.Fatalf("got %d streams", len(c.Streams))
	}
	s := c.Streams[0]
	if s.Frames != 0 || s.Pictures != 4 || s.Seq.Duplicate != 1 {
		t.Fatalf("frames %d pictures %d duplicates %d, want 0/4/1", s.Frames, s.Pictures, s.Seq.Duplicate)
	}
	if c.Streams[1].Pictures != 0 {
		t.Fatalf("stream without slices: pictures %d", c.Streams[1].Pictures)
	}
	h264 := rtpcapture.H264Streams(c.Streams)
	if len(h264) != 1 || h264[0].Destination != "10.0.0.2:20008" || h264[0].Pictures != 4 {
		t.Fatalf("H264 streams = %+v", h264)
	}
	data, err := json.Marshal(h264[0])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["pictures"] != float64(4) {
		t.Fatalf("JSON pictures = %v: %s", got["pictures"], data)
	}
}

// Review lượt 3 #4: Pictures chỉ có nghĩa với luồng H.264. Gói kết thúc DTMF (RFC 4733, phím 1/2/5: byte đầu
// 0x01/0x02/0x05, byte sau có bit E) trông như slice first_mb = 0 nhưng luồng không có SPS/PPS.
func TestPicturesOnlyForH264Streams(t *testing.T) {
	dtmf := func(ms int, seq uint16, event byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30004", Dst: "10.0.0.2:20004",
			RTP: capturetest.RTP(seq, 8000, 2222, 101, false, []byte{event, 0x8a, 0x03, 0x20})}
	}
	c := read(t, rtpcapture.Options{}, write(t, "dtmf.pcap", []capturetest.Packet{dtmf(0, 1, 1), dtmf(20, 2, 2), dtmf(40, 3, 5)}))
	if len(c.Streams) != 1 || c.Streams[0].Pictures != 0 {
		t.Fatalf("DTMF stream pictures = %d, want 0", c.Streams[0].Pictures)
	}
}
