package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

// Các test này giữ hành vi đọc capture mà test-video-e2e.sh dựa vào (--inspect → input.json,
// --pcap-stream N). Chúng được viết và chạy trên bản cũ trước khi chuyển sang package rtpcapture.

var (
	base = time.Unix(1_700_000_000, 0)
	sps  = []byte{0x67, 0x42, 0xc0, 0x1f}
	pps  = []byte{0x68, 0xce, 0x3c, 0x80}
)

func at(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

func stapA(nalus ...[]byte) []byte {
	out := []byte{0x78}
	for _, n := range nalus {
		out = append(out, byte(len(n)>>8), byte(len(n)))
		out = append(out, n...)
	}
	return out
}

// twoVideoFlows: luồng A (SPS/PPS gói đơn, PT 102), luồng B (SPS+PPS trong STAP-A, PT 96)
// cùng SSRC nhưng khác cổng, một luồng audio, và một gói RTCP.
func twoVideoFlows() []capturetest.Packet {
	a := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 102, marker, payload)}
	}
	b := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30002", Dst: "10.0.0.2:20002",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 96, marker, payload)}
	}
	audio := func(ms int, seq uint16) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30004", Dst: "10.0.0.2:20004",
			RTP: capturetest.RTP(seq, uint32(ms*8), 9, 0, seq == 1, make([]byte, 20))}
	}
	rtcp := capturetest.Packet{Time: at(60), Src: "10.0.0.1:30001", Dst: "10.0.0.2:20001",
		Raw: append([]byte{0x80, 200, 0, 6}, make([]byte, 24)...)}
	return []capturetest.Packet{
		a(0, 100, false, sps), a(0, 101, false, pps), a(0, 102, true, []byte{0x65, 1, 2, 3}),
		audio(20, 1),
		b(50, 7, false, stapA(sps, pps)), b(50, 8, true, []byte{0x65, 4, 5}),
		rtcp,
		a(100, 103, true, []byte{0x41, 1}),
		audio(120, 2),
		b(150, 9, true, []byte{0x41, 2}),
		a(200, 104, true, []byte{0x41, 3}),
	}
}

func writeCapture(t *testing.T, name string, packets []capturetest.Packet) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if strings.HasSuffix(name, ".pcapng") {
		capturetest.WritePCAPNG(t, path, packets)
	} else {
		capturetest.WritePCAP(t, path, packets)
	}
	return path
}

func TestReadCaptureListsH264Streams(t *testing.T) {
	for _, name := range []string{"flows.pcap", "flows.pcapng"} {
		t.Run(name, func(t *testing.T) {
			streams, err := readCapture(writeCapture(t, name, twoVideoFlows()))
			if err != nil {
				t.Fatal(err)
			}
			if len(streams) != 2 {
				t.Fatalf("got %d H264 streams, want 2 (audio and RTCP excluded)", len(streams))
			}
			a, b := streams[0], streams[1]
			if a.Index != 0 || a.Source != "10.0.0.1:30000" || a.Destination != "10.0.0.2:20000" || a.SSRC != 0x1234 ||
				a.PayloadType != 102 || a.Packets != 5 || a.Frames != 3 || a.Duration != 0.2 {
				t.Fatalf("stream A = %+v", a)
			}
			if b.Index != 1 || b.Destination != "10.0.0.2:20002" || b.PayloadType != 96 || b.Packets != 3 || b.Frames != 2 || b.Duration != 0.1 {
				t.Fatalf("stream B = %+v", b)
			}
		})
	}
}

// test-video-e2e.sh đọc các khoá này từ input.json (--inspect).
func TestInspectJSONKeys(t *testing.T) {
	streams, err := readCapture(writeCapture(t, "flows.pcap", twoVideoFlows()))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(streams[0])
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"index", "source", "destination", "ssrc", "payload_type", "duration_sec", "packets", "frames"} {
		if _, ok := got[key]; !ok {
			t.Fatalf("inspect JSON lacks %q: %s", key, data)
		}
	}
}

func TestCapturePacketsTrimsAtDurationAndLastMarker(t *testing.T) {
	v := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 102, marker, payload)}
	}
	path := writeCapture(t, "fua.pcap", []capturetest.Packet{
		v(0, 1, false, sps), v(0, 2, false, pps), v(0, 3, true, []byte{0x65, 1}),
		v(100, 4, false, []byte{0x7c, 0x81, 1}), // FU-A start, frame chưa kết thúc trước 150 ms
		v(200, 5, true, []byte{0x7c, 0x41, 2}),
	})
	packets, source, err := capturePackets(path, 0, 150*time.Millisecond, false)
	if err != nil {
		t.Fatal(err)
	}
	if source == nil || source.Index != 0 {
		t.Fatalf("source = %+v", source)
	}
	if len(packets) != 3 {
		t.Fatalf("got %d packets, want 3 (cut before the unfinished FU-A frame)", len(packets))
	}
	for i, p := range packets {
		if p.Packet.SequenceNumber != uint16(i+1) || p.Packet.PayloadType != 96 || p.Offset != 0 || p.Packet.SSRC != 0x1234 {
			t.Fatalf("packet %d = seq %d pt %d offset %v", i, p.Packet.SequenceNumber, p.Packet.PayloadType, p.Offset)
		}
	}
	all, _, err := capturePackets(path, 0, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 || all[4].Offset != 200*time.Millisecond {
		t.Fatalf("full replay = %d packets, last offset %v", len(all), all[len(all)-1].Offset)
	}
	if _, _, err := capturePackets(path, 1, time.Second, false); err == nil || !strings.Contains(err.Error(), "outside available streams") {
		t.Fatalf("index out of range error = %v", err)
	}
}

// Mock sender không tách luồng theo khoảng lặng: một flow dừng 10 s vẫn là một luồng.
func TestReadCaptureKeepsPausedFlowAsOneStream(t *testing.T) {
	v := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 96, true, payload)}
	}
	streams, err := readCapture(writeCapture(t, "pause.pcap", []capturetest.Packet{
		v(0, 1, stapA(sps, pps)), v(0, 2, []byte{0x65, 1}), v(10_000, 3, []byte{0x41, 1}),
	}))
	if err != nil {
		t.Fatal(err)
	}
	if len(streams) != 1 || streams[0].Packets != 3 || streams[0].Duration != 10 {
		t.Fatalf("streams = %+v", streams)
	}
}

func TestReadCaptureErrors(t *testing.T) {
	video := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 0x1234, 96, true, payload)}
	}
	truncated := video(40, 3, []byte{0x41, 1, 2, 3, 4, 5})
	truncated.Snap = 50
	backwards := video(10, 3, []byte{0x41, 1})
	cases := map[string]struct {
		packets []capturetest.Packet
		want    string
	}{
		"truncated": {[]capturetest.Packet{video(0, 1, stapA(sps, pps)), video(20, 2, []byte{0x65, 1}), truncated}, "truncated"},
		"no h264": {[]capturetest.Packet{{Time: at(0), Src: "10.0.0.1:30004", Dst: "10.0.0.2:20004",
			RTP: capturetest.RTP(1, 0, 9, 0, true, make([]byte, 20))}}, "no plaintext H264"},
		"backwards": {[]capturetest.Packet{video(0, 1, stapA(sps, pps)), video(20, 2, []byte{0x65, 1}), backwards}, "backwards"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := readCapture(writeCapture(t, name+".pcap", tc.packets))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestIsCapture(t *testing.T) {
	pcapPath := writeCapture(t, "a.pcap", twoVideoFlows())
	ngPath := writeCapture(t, "a.pcapng", twoVideoFlows())
	text := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(text, []byte("not a capture"), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{pcapPath: true, ngPath: true, text: false, "": false} {
		got, err := isCapture(path)
		if err != nil || got != want {
			t.Fatalf("isCapture(%q) = %v, %v; want %v", path, got, err, want)
		}
	}
}

// R2 (review lượt 1): capture trên lo ghi mỗi gói hai lần. Mặc định chỉ phát lại một bản, nên số frame
// phát ra khớp "frames" của --inspect; --pcap-keep-duplicates phát y nguyên capture.
func TestCapturePacketsSkipsDuplicatesUnlessAsked(t *testing.T) {
	v := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, marker, payload)}
	}
	var packets []capturetest.Packet
	for _, p := range []capturetest.Packet{v(0, 1, false, sps), v(0, 2, false, pps), v(0, 3, true, []byte{0x65, 1}),
		v(100, 4, true, []byte{0x41, 1}), v(200, 5, true, []byte{0x41, 2})} {
		packets = append(packets, p, p)
	}
	path := writeCapture(t, "dup.pcap", packets)
	streams, err := readCapture(path)
	if err != nil {
		t.Fatal(err)
	}
	for keep, want := range map[bool]int{false: 5, true: 10} {
		sent, _, err := capturePackets(path, 0, time.Second, keep)
		if err != nil {
			t.Fatal(err)
		}
		markers := 0
		for i, p := range sent {
			if p.Packet.Marker {
				markers++
			}
			if !keep && p.Packet.SequenceNumber != uint16(i+1) {
				t.Fatalf("packet %d seq %d: duplicates must be skipped", i, p.Packet.SequenceNumber)
			}
		}
		if len(sent) != want || !keep && markers != streams[0].Frames {
			t.Fatalf("keep duplicates %v: sent %d packets, %d markers; inspect frames %d", keep, len(sent), markers, streams[0].Frames)
		}
	}
}

// realH264Capture ghi 3 frame H264 thật (x264, 64x48, 3 fps) thành capture một luồng, seq liên tục từ 1.
// extra(packet) trả các gói ghi vào cho mỗi gói H264 (ví dụ chèn gói padding, hoặc ghi hai lần).
func realH264Capture(t *testing.T, name string, extra func(p capturetest.Packet) []capturetest.Packet) (string, int) {
	t.Helper()
	frames, err := h264Frames(context.Background(), 64, 48, 3, time.Second, "", 1111)
	if err != nil {
		t.Fatal(err)
	}
	var packets []capturetest.Packet
	for i, frame := range frames {
		for _, rp := range frame {
			packets = append(packets, extra(capturetest.Packet{Time: at(i * 333), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", RTP: rp})...)
		}
	}
	seq := uint16(0) // bản ghi hai lần dùng chung *rtp.Packet nên cùng seq
	for i := range packets {
		if i == 0 || packets[i].RTP != packets[i-1].RTP {
			seq++
		}
		packets[i].RTP.SequenceNumber = seq
	}
	return writeCapture(t, name, packets), len(frames)
}

func dumpedFrames(t *testing.T, packets []timedPacket) int {
	t.Helper()
	return len(dumpedManifest(t, packets))
}

func dumpedManifest(t *testing.T, packets []timedPacket) []sourceFrame {
	t.Helper()
	dir := t.TempDir()
	if err := dumpFramesWithOptions(dir, packets, false); err != nil {
		t.Fatalf("--frames-dir: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "frames.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest []sourceFrame
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest
}

// sendCapture phát luồng 0 của capture tới một cổng UDP cục bộ và trả số frame, số gói send báo.
func sendCapture(t *testing.T, path string, keepDuplicates bool) (frames, packets int) {
	t.Helper()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	stdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	err = send(listener.LocalAddr().String(), 0, 0, 0, time.Second, path, 0, 0, keepDuplicates, "", "", false, nil)
	os.Stdout = stdout
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	var result struct{ Frames, Packets int }
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return result.Frames, result.Packets
}

// C4: gói RTP chỉ có padding được phát lại như MF gửi, còn --frames-dir bỏ nó mà vẫn giải mã đủ frame
// (decoder native coi chỗ seq không liên tục là mất gói).
func TestPaddingOnlyPacketIsReplayedButNotDecoded(t *testing.T) {
	added := false
	path, want := realH264Capture(t, "padding.pcap", func(p capturetest.Packet) []capturetest.Packet {
		if added || !p.RTP.Marker {
			return []capturetest.Packet{p}
		}
		added = true
		padding := capturetest.Packet{Time: p.Time, Src: p.Src, Dst: p.Dst,
			RTP: capturetest.RTP(0, p.RTP.Timestamp, p.RTP.SSRC, p.RTP.PayloadType, false, nil)}
		padding.RTP.Padding, padding.RTP.PaddingSize = true, 8
		return []capturetest.Packet{p, padding}
	})
	packets, _, err := capturePackets(path, 0, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	empty := 0
	for _, p := range packets {
		if len(p.Packet.Payload) == 0 {
			empty++
		}
	}
	if empty != 1 {
		t.Fatalf("replay has %d padding-only packets, want the 1 in the capture", empty)
	}
	if got := dumpedFrames(t, packets); got != want {
		t.Fatalf("dumped %d frames, want %d", got, want)
	}
}

// D2: --pcap-keep-duplicates phát lại cả gói trùng, nhưng --frames-dir chỉ giải mã một bản và "frames"
// đếm mỗi frame một lần.
func TestKeepDuplicatesDumpsAndCountsEachFrameOnce(t *testing.T) {
	path, want := realH264Capture(t, "dup.pcap", func(p capturetest.Packet) []capturetest.Packet {
		return []capturetest.Packet{p, p} // capture trên lo: mỗi gói hai lần
	})
	packets, _, err := capturePackets(path, 0, time.Second, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := dumpedFrames(t, packets); got != want {
		t.Fatalf("dumped %d frames, want %d", got, want)
	}
	if frames, sent := sendCapture(t, path, true); frames != want || sent != len(packets) {
		t.Fatalf("sent %d frames and %d packets, want %d frames and all %d packets", frames, sent, want, len(packets))
	}
}

// C5: bản ghi cuối chưa ghi xong (gateway đang ghi) không phải lỗi snaplen: phát lại các gói trước nó.
func TestReadCaptureIgnoresIncompleteLastRecord(t *testing.T) {
	v := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, true, payload)}
	}
	path := writeCapture(t, "partial.pcap", []capturetest.Packet{v(0, 1, stapA(sps, pps)), v(0, 2, []byte{0x65, 1}), v(40, 3, []byte{0x41, 1})})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-5); err != nil {
		t.Fatal(err)
	}
	streams, err := readCapture(path)
	if err != nil || len(streams) != 1 || streams[0].Packets != 2 {
		t.Fatalf("readCapture: %v, streams %+v", err, streams)
	}
}

// videoPackets trả các gói RTP H264 thật (3 frame, x264) theo thứ tự seq, chưa đánh số.
func videoPackets(t *testing.T) ([]capturetest.Packet, int) {
	t.Helper()
	frames, err := h264Frames(context.Background(), 64, 48, 3, time.Second, "", 1111)
	if err != nil {
		t.Fatal(err)
	}
	var packets []capturetest.Packet
	for i, frame := range frames {
		for _, rp := range frame {
			packets = append(packets, capturetest.Packet{Time: at(i * 333), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", RTP: rp})
		}
	}
	return packets, len(frames)
}

func paddingPacket(like capturetest.Packet, seq uint16, ts uint32, marker bool) capturetest.Packet {
	p := capturetest.Packet{Time: like.Time, Src: like.Src, Dst: like.Dst,
		RTP: capturetest.RTP(seq, ts, like.RTP.SSRC, like.RTP.PayloadType, marker, nil)}
	p.RTP.Padding, p.RTP.PaddingSize = true, 8
	return p
}

// Review4 #3: gói padding (seq ngay sau video[j]) đến trước video[j]. --frames-dir bỏ gói padding và dời
// seq theo thứ tự seq, không theo thứ tự trong capture: decoder không thấy seq trùng hay lỗ.
func TestPaddingReorderedBeforeLowerSeqDumpsAllFrames(t *testing.T) {
	for _, j := range []int{1, 3} { // 1: trong frame IDR; 3: frame P đầu
		t.Run(fmt.Sprint("j=", j), func(t *testing.T) {
			video, want := videoPackets(t)
			for i := range video {
				seq := uint16(i + 1)
				if i > j {
					seq++ // seq j+2 là của gói padding
				}
				video[i].RTP.SequenceNumber = seq
			}
			padding := paddingPacket(video[j], uint16(j+2), video[j].RTP.Timestamp, false)
			ordered := append(append(append([]capturetest.Packet{}, video[:j]...), padding), video[j:]...)
			packets, _, err := capturePackets(writeCapture(t, "reorder.pcap", ordered), 0, time.Minute, false)
			if err != nil {
				t.Fatal(err)
			}
			if got := dumpedFrames(t, packets); got != want {
				t.Fatalf("dumped %d frames, want %d", got, want)
			}
		})
	}
}

// Review4 #4: cuộc gọi sau trên cùng flow bắt đầu ở dãy số chồng lên cuộc gọi trước (trong 100 seq dưới
// seq lớn nhất): các gói đó không phải gói trùng, phải được phát lại.
func TestSecondCallWithOverlappingSeqIsReplayed(t *testing.T) {
	v := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000",
			RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, true, payload)}
	}
	var packets []capturetest.Packet
	for i := 0; i <= 100; i++ {
		payload := []byte{0x41, 0x9a}
		if i == 0 {
			payload = stapA(sps, pps)
		}
		packets = append(packets, v(i*10, uint16(4900+i), payload))
	}
	for i := 0; i <= 100; i++ {
		packets = append(packets, v(6000+i*10, uint16(4950+i), []byte{0x41, 0x9a}))
	}
	sent, _, err := capturePackets(writeCapture(t, "two-calls.pcap", packets), 0, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != len(packets) {
		t.Fatalf("replayed %d of %d packets", len(sent), len(packets))
	}
}

// Review4 #6: gói chỉ có padding mà có marker vẫn được phát, nhưng không đếm là frame (như --inspect).
func TestSentFramesSkipPaddingWithMarker(t *testing.T) {
	added := false
	path, want := realH264Capture(t, "padding-marker.pcap", func(p capturetest.Packet) []capturetest.Packet {
		if added || !p.RTP.Marker {
			return []capturetest.Packet{p}
		}
		added = true
		return []capturetest.Packet{p, paddingPacket(p, 0, p.RTP.Timestamp, true)}
	})
	streams, err := readCapture(path)
	if err != nil {
		t.Fatal(err)
	}
	frames, sent := sendCapture(t, path, false)
	if frames != want || streams[0].Frames != want || sent != streams[0].Packets {
		t.Fatalf("sent %d frames / %d packets, inspect %d frames / %d packets, want %d frames",
			frames, sent, streams[0].Frames, streams[0].Packets, want)
	}
}

// Review4 #9: capture mở đầu bằng gói padding có RTP timestamp khác: time_sec của frame tính từ gói video đầu.
func TestFrameTimesStartAtFirstVideoPacket(t *testing.T) {
	first := true
	path, _ := realH264Capture(t, "padding-first.pcap", func(p capturetest.Packet) []capturetest.Packet {
		if !first {
			return []capturetest.Packet{p}
		}
		first = false
		return []capturetest.Packet{paddingPacket(p, 0, p.RTP.Timestamp-90000, false), p}
	})
	packets, _, err := capturePackets(path, 0, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if manifest := dumpedManifest(t, packets); manifest[0].Time != 0 {
		t.Fatalf("first frame time_sec %v, want 0", manifest[0].Time)
	}
}

// Review6 #5: capture có một gói SIP bị cắt theo snaplen (RTP nguyên vẹn) vẫn phát được.
func TestCaptureWithTruncatedNonRTPIsReplayed(t *testing.T) {
	v := func(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: time.Unix(1_700_000_000, 0).Add(time.Duration(ms) * time.Millisecond),
			Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, marker, payload)}
	}
	sip := capturetest.Packet{Time: time.Unix(1_700_000_000, 0).Add(5 * time.Millisecond),
		Src: "10.0.0.1:5060", Dst: "10.0.0.2:5060", Raw: make([]byte, 1500), Snap: 200}
	packets := []capturetest.Packet{v(0, 1, false, stapA(sps, pps)), sip, v(0, 2, true, []byte{0x65, 0x88})}
	sent, _, err := capturePackets(writeCapture(t, "trunc-sip.pcap", packets), 0, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 {
		t.Fatalf("replayed %d packets, want 2", len(sent))
	}
}
