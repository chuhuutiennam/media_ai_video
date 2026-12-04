package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"media-ai-gateway/internal/debug/rtpcapture"
	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

// F5 (trace MF 2026-12-03): phát lại được luồng RTP timestamp luôn 0, không bật marker. --inspect thấy
// luồng; không có marker để cắt nên phát lại cắt trước slice đầu của picture cuối trong khoảng phát (không
// biết picture đó đã đủ gói chưa); số frame gửi đếm theo picture.
func TestCaptureWithoutMarkerIsReplayed(t *testing.T) {
	path, want := mfCapture(t, 6)
	streams, err := readCapture(path)
	if err != nil {
		t.Fatal(err)
	}
	s := streams[0]
	if s.Frames != 0 || s.Pictures != want {
		t.Fatalf("inspect frames %d pictures %d, want 0/%d", s.Frames, s.Pictures, want)
	}
	lastStart := -1
	for i, p := range s.RTPPackets() {
		if rtpcapture.StartsPicture(p.RTP.Payload) {
			lastStart = i
		}
	}
	packets, _, err := capturePackets(path, 0, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != lastStart {
		t.Fatalf("replay %d packets, want %d (cut before the last picture)", len(packets), lastStart)
	}
	frames, sent := sendCapture(t, path, false)
	if frames != want-1 || sent != lastStart {
		t.Fatalf("sent %d frames / %d packets, want %d / %d", frames, sent, want-1, lastStart)
	}
	// --frames-dir lập chỉ mục frame theo RTP timestamp: với timestamp không đổi thì báo lỗi rõ, không ghi
	// timeline sai.
	if err := dumpFramesWithOptions(t.TempDir(), packets, false); err == nil || !strings.Contains(err.Error(), "unique RTP timestamp") {
		t.Fatalf("--frames-dir with constant RTP timestamp: %v", err)
	}
}

// Khoảng phát cắt giữa luồng không marker: chỉ giữ các picture đã có slice đầu của picture sau.
func TestCapturePacketsWithoutMarkerTrimsAtDuration(t *testing.T) {
	v := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, 0, 0x1234, 96, false, payload)}
	}
	path := writeCapture(t, "mf-short.pcap", []capturetest.Packet{
		v(0, 1, sps), v(0, 2, pps), v(0, 3, []byte{0x65, 0x88, 1}),
		v(100, 4, []byte{0x41, 0x9a, 2}),
		v(200, 5, []byte{0x41, 0x9a, 3}),
	})
	packets, _, err := capturePackets(path, 0, 150*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 3 || packets[2].Packet.SequenceNumber != 3 {
		t.Fatalf("got %d packets, want SPS, PPS and the first picture", len(packets))
	}
	if _, _, err := capturePackets(path, 0, 50*time.Millisecond, false); err == nil || !strings.Contains(err.Error(), "no complete H264 frame") {
		t.Fatalf("one picture only: %v", err)
	}
}

// Review lượt 3 #5: khoảng phát không có gói marker nào (marker chỉ xuất hiện sau khoảng phát) thì cắt theo
// picture như luồng không marker, không báo "no complete H264 frame".
func TestCapturePacketsMarkersOnlyAfterWindow(t *testing.T) {
	v := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 96, marker, payload)}
	}
	path := writeCapture(t, "late-marker.pcap", []capturetest.Packet{
		v(0, 1, false, sps), v(0, 2, false, pps), v(0, 3, false, []byte{0x65, 0x88, 1}),
		v(100, 4, false, []byte{0x41, 0x9a, 2}), v(200, 5, false, []byte{0x41, 0x9a, 3}),
		v(300, 6, true, []byte{0x41, 0x9a, 4}), v(400, 7, true, []byte{0x41, 0x9a, 5}),
	})
	packets, _, err := capturePackets(path, 0, 250*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(packets) != 4 || packets[3].Packet.SequenceNumber != 4 {
		t.Fatalf("got %d packets, want SPS, PPS and the pictures at 0 and 100 ms", len(packets))
	}
	// Khoảng phát có marker: cắt ở marker cuối như cũ.
	if all, _, err := capturePackets(path, 0, time.Second, false); err != nil || len(all) != 7 {
		t.Fatalf("full replay: %d packets, %v", len(all), err)
	}
}

// Review lượt 3 #2: luồng không marker giờ được đánh số cùng các luồng có marker, theo thứ tự gói đầu.
func TestReadCaptureNumbersStreamsWithoutMarker(t *testing.T) {
	noMarker := capturetest.Packet{Time: at(25), Src: "10.0.0.1:30006", Dst: "10.0.0.2:20006",
		RTP: capturetest.RTP(1, 0, 0x5678, 96, false, stapA(sps, pps, []byte{0x65, 0x88, 1}))}
	packets := twoVideoFlows()
	packets = append(packets[:4], append([]capturetest.Packet{noMarker}, packets[4:]...)...)
	streams, err := readCapture(writeCapture(t, "mixed.pcap", packets))
	if err != nil {
		t.Fatal(err)
	}
	if len(streams) != 3 || streams[1].Destination != "10.0.0.2:20006" || streams[2].Destination != "10.0.0.2:20002" {
		t.Fatalf("streams = %d, index 1 = %s", len(streams), streams[1].Destination)
	}
}

// mfCapture: capture một luồng H.264 thật fps frame/giây trong 1 s, gửi như MF (RTP timestamp 0, không marker).
func mfCapture(t *testing.T, fps int) (string, int) {
	t.Helper()
	frames, err := h264Frames(context.Background(), 64, 48, fps, time.Second, "", 1111)
	if err != nil {
		t.Fatal(err)
	}
	var packets []capturetest.Packet
	seq := uint16(0)
	for i, frame := range frames {
		for _, rp := range frame {
			seq++
			rp.SequenceNumber, rp.Marker, rp.Timestamp = seq, false, 0
			packets = append(packets, capturetest.Packet{Time: at(i * 1000 / fps), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", RTP: rp})
		}
	}
	return writeCapture(t, "mf.pcap", packets), len(frames)
}
