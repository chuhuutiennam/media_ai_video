package rtpcapture_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"media-ai-gateway/internal/debug/rtpcapture"
	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

var (
	base = time.Unix(1_700_000_000, 0)
	sps  = []byte{0x67, 0x42, 0xc0, 0x1f}
	pps  = []byte{0x68, 0xce, 0x3c, 0x80}
	// Slice đầu frame: byte sau header có bit đầu 1 (first_mb_in_slice = 0), như bitstream thật.
	idr = []byte{0x65, 0x88, 2, 3}
	pSl = []byte{0x41, 0x9a}
)

func at(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

// mf tạo gói video MF → gateway: SSRC cố định 1111 như MF thật.
func mf(ms int, src, dst string, seq uint16, marker bool, payload []byte) capturetest.Packet {
	return capturetest.Packet{Time: at(ms), Src: src, Dst: dst,
		RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, marker, payload)}
}

func call(ms int, seq uint16, marker bool, payload []byte) capturetest.Packet {
	return mf(ms, "10.0.0.1:30000", "10.0.0.2:20000", seq, marker, payload)
}

// again là bản ghi lại của p (cùng gói RTP) ở giờ bắt ms, như capture trên lo hoặc mạng nhân đôi gói.
func again(p capturetest.Packet, ms int) capturetest.Packet {
	p.Time = at(ms)
	return p
}

func write(t *testing.T, name string, packets []capturetest.Packet) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if strings.HasSuffix(name, ".pcapng") {
		capturetest.WritePCAPNG(t, path, packets)
	} else {
		capturetest.WritePCAP(t, path, packets)
	}
	return path
}

func read(t *testing.T, opt rtpcapture.Options, paths ...string) *rtpcapture.Capture {
	t.Helper()
	c, err := rtpcapture.Read(paths, opt)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func seqs(s *rtpcapture.Stream) []int64 {
	var out []int64
	for _, p := range s.RTPPackets() {
		out = append(out, p.Seq)
	}
	return out
}

// MF dùng SSRC cố định, gateway cấp lại cổng sau 5 s: hai cuộc gọi có thể trùng cả flow.
func TestReadSplitsFlowOnIdleGap(t *testing.T) {
	path := write(t, "calls.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(40, 2, false, pps), call(80, 3, true, idr),
		call(6000, 500, false, sps), call(6040, 501, false, pps), call(6080, 502, true, idr),
	})
	c := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, path)
	if len(c.Streams) != 2 {
		t.Fatalf("got %d streams, want 2", len(c.Streams))
	}
	first, second := c.Streams[0], c.Streams[1]
	if first.Index != 0 || !first.Start.Equal(at(0)) || !first.End.Equal(at(80)) || first.Packets != 3 || first.Duration != 0.08 ||
		first.Seq.First != 1 || first.Seq.Last != 3 || first.Seq.Lost != 0 {
		t.Fatalf("first call = %+v", first)
	}
	if second.Index != 1 || !second.Start.Equal(at(6000)) || second.Packets != 3 || second.Seq.First != 500 || second.Seq.Lost != 0 {
		t.Fatalf("second call = %+v", second)
	}
	if got := second.RTPPackets()[2].Offset; got != 80*time.Millisecond {
		t.Fatalf("offset is relative to the stream start: got %v", got)
	}

	// SplitGap = 0: không tách, khoảng nhảy seq hiện thành mất gói.
	merged := read(t, rtpcapture.Options{}, path)
	if len(merged.Streams) != 1 || merged.Streams[0].Packets != 6 || merged.Streams[0].Seq.Lost != 496 {
		t.Fatalf("without split: %+v", merged.Streams)
	}
}

func TestReadSeparatesFlowsBySourceAndDestination(t *testing.T) {
	c := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, write(t, "ports.pcap", []capturetest.Packet{
		mf(0, "10.0.0.1:30000", "10.0.0.2:20000", 1, true, idr),
		mf(10, "10.0.0.1:30002", "10.0.0.2:20002", 1, true, idr),
		mf(20, "10.0.0.1:30000", "10.0.0.2:20000", 2, true, pSl),
	}))
	if len(c.Streams) != 2 || c.Streams[0].Destination != "10.0.0.2:20000" || c.Streams[0].Packets != 2 ||
		c.Streams[1].Source != "10.0.0.1:30002" || c.Streams[1].Destination != "10.0.0.2:20002" {
		t.Fatalf("streams = %+v", c.Streams)
	}
}

func TestReadSequenceStats(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "seq.pcap", []capturetest.Packet{
		call(0, 10, false, sps), call(1, 11, true, idr), call(2, 13, false, pSl),
		call(3, 12, true, pSl), again(call(3, 12, true, pSl), 4), // 12 đến muộn, rồi trùng
		call(5, 15, true, pSl), // mất 14
	}))
	s := c.Streams[0]
	if s.Packets != 6 || s.Seq.First != 10 || s.Seq.Last != 15 || s.Seq.Lost != 1 || s.Seq.Duplicate != 1 || s.Seq.Reordered != 1 {
		t.Fatalf("stats = packets %d seq %+v", s.Packets, s.Seq)
	}
	if s.Frames != 3 {
		t.Fatalf("frames = %d, want 3 (duplicate marker not counted)", s.Frames)
	}
	packets := s.RTPPackets()
	for i, dup := range []bool{false, false, false, false, true, false} {
		if packets[i].Duplicate != dup {
			t.Fatalf("packet %d duplicate = %v", i, packets[i].Duplicate)
		}
	}
	if got := seqs(s); len(got) != 6 || got[2] != 13 || got[3] != 12 {
		t.Fatalf("packets are kept in capture order: %v", got)
	}
}

func TestReadSequenceWraparound(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "wrap.pcap", []capturetest.Packet{
		call(0, 65534, true, idr), call(1, 65535, true, pSl), call(2, 0, true, pSl), call(3, 1, true, pSl),
	}))
	s := c.Streams[0]
	if got := seqs(s); got[0] != 65534 || got[2] != 65536 || got[3] != 65537 || s.Seq.Lost != 0 || s.Seq.Reordered != 0 {
		t.Fatalf("seq = %v stats %+v", got, s.Seq)
	}
}

// Gateway chia file khi đạt max_size_mb: đọc nhiều file theo thời gian, dù truyền theo thứ tự nào.
func TestReadJoinsRotatedFilesInTimeOrder(t *testing.T) {
	dir := t.TempDir()
	older := filepath.Join(dir, "ingress-0001.pcap")
	newer := filepath.Join(dir, "ingress-0002.pcapng")
	capturetest.WritePCAP(t, older, []capturetest.Packet{call(0, 1, false, sps), call(10, 2, false, pps), call(20, 3, true, idr)})
	capturetest.WritePCAPNG(t, newer, []capturetest.Packet{call(60, 4, true, pSl), call(100, 5, true, pSl)})
	c := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, newer, older)
	if len(c.Streams) != 1 {
		t.Fatalf("got %d streams, want 1", len(c.Streams))
	}
	s := c.Streams[0]
	if got := seqs(s); len(got) != 5 || got[0] != 1 || got[4] != 5 || !s.Start.Equal(at(0)) || s.Seq.Lost != 0 || s.Seq.Reordered != 0 {
		t.Fatalf("seq = %v start %v stats %+v", got, s.Start, s.Seq)
	}
}

func TestReadSkipsNonRTPAndCountsUnusablePackets(t *testing.T) {
	truncated := call(30, 4, true, append([]byte{0x41}, make([]byte, 40)...))
	truncated.Snap = 60
	fragment := call(40, 5, true, pSl)
	fragment.MoreFragments = true
	c := read(t, rtpcapture.Options{}, write(t, "mixed.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr),
		// RTCP SR
		{Time: at(10), Src: "10.0.0.1:30001", Dst: "10.0.0.2:20001", Raw: append([]byte{0x80, 200, 0, 6}, make([]byte, 24)...)},
		// quá ngắn để là RTP
		{Time: at(11), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", Raw: []byte{0x80, 96, 0, 1}},
		// version 1
		{Time: at(12), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", Raw: append([]byte{0x40, 96}, make([]byte, 14)...)},
		truncated, fragment,
		call(50, 6, true, pSl),
	}))
	if c.Truncated != 1 || c.Fragments != 1 {
		t.Fatalf("truncated %d fragments %d, want 1 and 1", c.Truncated, c.Fragments)
	}
	if len(c.Streams) != 1 || c.Streams[0].Packets != 4 {
		t.Fatalf("streams = %+v", c.Streams)
	}
}

func TestReadParameterSetsAndH264Filter(t *testing.T) {
	stap := []byte{0x78, 0, byte(len(sps))}
	stap = append(stap, sps...)
	stap = append(stap, 0, byte(len(pps)))
	stap = append(stap, pps...)
	c := read(t, rtpcapture.Options{}, write(t, "h264.pcap", []capturetest.Packet{
		mf(0, "10.0.0.1:1", "10.0.0.2:20000", 1, false, sps), mf(0, "10.0.0.1:1", "10.0.0.2:20000", 2, false, pps),
		mf(0, "10.0.0.1:1", "10.0.0.2:20000", 3, true, idr),
		mf(5, "10.0.0.1:2", "10.0.0.2:20002", 1, true, pSl), // không có SPS/PPS (MF chỉ gửi trong SDP?)
		mf(10, "10.0.0.1:3", "10.0.0.2:20004", 1, false, stap), mf(10, "10.0.0.1:3", "10.0.0.2:20004", 2, true, idr),
		mf(15, "10.0.0.1:4", "10.0.0.2:20006", 1, false, sps), mf(15, "10.0.0.1:4", "10.0.0.2:20006", 2, false, pps), // không có frame
	}))
	want := []struct{ sps, pps bool }{{true, true}, {false, false}, {true, true}, {true, true}}
	if len(c.Streams) != len(want) {
		t.Fatalf("got %d streams", len(c.Streams))
	}
	for i, w := range want {
		if c.Streams[i].SPS != w.sps || c.Streams[i].PPS != w.pps {
			t.Fatalf("stream %d sps/pps = %v/%v", i, c.Streams[i].SPS, c.Streams[i].PPS)
		}
	}
	h264 := rtpcapture.H264Streams(c.Streams)
	if len(h264) != 2 || h264[0].Destination != "10.0.0.2:20000" || h264[0].Index != 0 ||
		h264[1].Destination != "10.0.0.2:20004" || h264[1].Index != 1 {
		t.Fatalf("H264 streams = %+v", h264)
	}
}

// Keep: pcap gateway có thể tới 1 GB; chỉ giữ gói của luồng được chọn, thống kê các luồng vẫn đủ.
func TestReadKeepOnlySelectedStream(t *testing.T) {
	path := write(t, "keep.pcap", []capturetest.Packet{
		mf(0, "10.0.0.1:30000", "10.0.0.2:20000", 1, true, idr),
		mf(10, "10.0.0.1:30002", "10.0.0.2:20002", 7, true, idr),
		mf(20, "10.0.0.1:30000", "10.0.0.2:20000", 2, true, pSl), again(mf(20, "10.0.0.1:30000", "10.0.0.2:20000", 2, true, pSl), 21),
		mf(30, "10.0.0.1:30002", "10.0.0.2:20002", 9, true, pSl),
	})
	all := read(t, rtpcapture.Options{}, path)
	var seen []string
	kept := read(t, rtpcapture.Options{Keep: func(s *rtpcapture.Stream) bool {
		seen = append(seen, s.Destination)
		return s.Index == 1
	}}, path)
	if len(seen) != 2 || seen[0] != "10.0.0.2:20000" || seen[1] != "10.0.0.2:20002" {
		t.Fatalf("Keep called for %v", seen)
	}
	if len(kept.Streams[0].RTPPackets()) != 0 || len(kept.Streams[1].RTPPackets()) != 2 {
		t.Fatalf("kept packets = %d, %d", len(kept.Streams[0].RTPPackets()), len(kept.Streams[1].RTPPackets()))
	}
	for i := range all.Streams {
		a, k := *all.Streams[i], *kept.Streams[i]
		if a.Packets != k.Packets || a.Frames != k.Frames || a.Seq != k.Seq || a.Duration != k.Duration || !a.End.Equal(k.End) {
			t.Fatalf("stream %d stats differ: all %+v kept %+v", i, a, k)
		}
	}
	if kept.Streams[0].Seq.Duplicate != 1 {
		t.Fatalf("duplicates are still detected without keeping packets: %+v", kept.Streams[0].Seq)
	}
}

func TestReadErrors(t *testing.T) {
	if _, err := rtpcapture.Read(nil, rtpcapture.Options{}); err == nil {
		t.Fatal("no files: want error")
	}
	text := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(text, []byte("not a capture file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rtpcapture.Read([]string{text}, rtpcapture.Options{}); err == nil || !strings.Contains(err.Error(), text) {
		t.Fatalf("not a capture: error %v should name the file", err)
	}
}

func TestIsCapture(t *testing.T) {
	packets := []capturetest.Packet{call(0, 1, true, idr)}
	text := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(text, []byte("not a capture"), 0o644); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{write(t, "a.pcap", packets): true, write(t, "a.pcapng", packets): true, text: false, "": false} {
		got, err := rtpcapture.IsCapture(path)
		if err != nil || got != want {
			t.Fatalf("IsCapture(%q) = %v, %v; want %v", path, got, err, want)
		}
	}
}
