package rtpcapture_test

// Test hồi quy cho các lỗi code review đã tái hiện (R: lượt 1, A: lượt 2, C: lượt 3, Review4: lượt 4). Mỗi test FAIL
// trên bản trước khi sửa.

import (
	"compress/gzip"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/gopacket"
	"github.com/google/gopacket/layers"
	"github.com/google/gopacket/pcapgo"
	"github.com/pion/rtp"

	"media-ai-gateway/internal/debug/rtpcapture"
	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

// R1/A1: cùng flow, seq nhảy xa (sender khởi động lại với seq ngẫu nhiên) trong lúc không tách luồng.
func TestReadSeqRestartIsNotLossOrReorder(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 10; i++ {
		packets = append(packets, call(i*10, uint16(100+i), true, pSl))
	}
	for i := 0; i < 5; i++ {
		packets = append(packets, call(200+i*10, uint16(40000+i), true, pSl))
	}
	packets = append(packets, again(packets[12], 250)) // bản sao của 40001 sau khi bắt đầu lại
	s := read(t, rtpcapture.Options{}, write(t, "jump.pcap", packets)).Streams[0]
	if s.Seq.Lost != 0 || s.Seq.Reordered != 0 || s.Seq.Restarts != 1 || s.Seq.Duplicate != 1 {
		t.Fatalf("seq stats = %+v, want restarts 1, duplicate 1, nothing lost or reordered", s.Seq)
	}
	got := seqs(s)
	for i := 1; i < 16; i++ {
		if got[i] != got[i-1]+1 {
			t.Fatalf("extended seq must keep capture order across the restart: %v", got)
		}
	}
	if got[16] != got[12] || s.RTPPackets()[16].RTP.SequenceNumber != 40001 {
		t.Fatalf("duplicate after restart = %d (raw %d), want %d", got[16], s.RTPPackets()[16].RTP.SequenceNumber, got[12])
	}
}

// R3: bản sao của H264Streams không dùng chung gói với luồng gốc.
func TestH264StreamsCopiesPackets(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "share.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr),
	}))
	h264 := rtpcapture.H264Streams(c.Streams)
	h264[0].RTPPackets()[0].RTP.PayloadType = 102 // như mock sender đổi PT khi phát lại
	if got := c.Streams[0].RTPPackets()[0].RTP.PayloadType; got != 96 {
		t.Fatalf("original stream packet PT changed to %d", got)
	}
}

// R4: mỗi datagram RTP bị phân mảnh IP đếm một lần; mảnh sau và datagram không phải RTP không đếm.
func TestReadCountsEachFragmentedRTPDatagramOnce(t *testing.T) {
	sip := []byte("INVITE sip:a@b SIP/2.0\r\nVia: SIP/2.0/UDP 10.0.0.1\r\n")
	first := call(10, 2, true, append([]byte{0x41, 0x9a}, make([]byte, 30)...))
	first.MoreFragments = true
	packets := []capturetest.Packet{call(0, 1, true, idr), first,
		{Time: at(10), Src: "10.0.0.1:30000", Dst: "10.0.0.2:20000", Raw: make([]byte, 40), FragOffset: 6}}
	for i := 0; i < 3; i++ {
		sipFragment := capturetest.Packet{Time: at(20 + i), Src: "10.0.0.1:5060", Dst: "10.0.0.2:5060", Raw: sip}
		sipFragment.MoreFragments = i < 2
		if i > 0 {
			sipFragment.FragOffset = uint16(i * 7)
		}
		packets = append(packets, sipFragment)
	}
	c := read(t, rtpcapture.Options{}, write(t, "frag.pcap", append(packets, call(30, 3, true, pSl))))
	if c.Fragments != 1 || len(c.Streams) != 1 || c.Streams[0].Packets != 2 {
		t.Fatalf("fragments %d, streams %+v; want 1 fragmented RTP datagram", c.Fragments, c.Streams)
	}
}

// R4: RTP qua IPv6 bị phân mảnh cũng được đếm thay vì mất im lặng.
func TestReadCountsIPv6FragmentedRTP(t *testing.T) {
	rtpBytes, err := capturetest.RTP(1, 0, 1111, 96, true, idr).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	udp := []byte{0x75, 0x30, 0x4e, 0x20, 0, 0, 0, 0} // 30000 → 20000
	length := 8 + len(rtpBytes)
	udp[4], udp[5] = byte(length>>8), byte(length)
	fragment := []byte{byte(layers.IPProtocolUDP), 0, 0x00, 0x01, 0, 0, 0, 7} // offset 0, M=1, id 7
	ip6 := &layers.IPv6{Version: 6, NextHeader: layers.IPProtocolIPv6Fragment, HopLimit: 64,
		SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2")}
	eth := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
		EthernetType: layers.EthernetTypeIPv6}
	buf := gopacket.NewSerializeBuffer()
	payload := append(append(fragment, udp...), rtpBytes...)
	if err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true}, eth, ip6, gopacket.Payload(payload)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "v6frag.pcap")
	f := capturetest.Create(t, path)
	w := pcapgo.NewWriter(f)
	if err := w.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	if err := w.WritePacket(gopacket.CaptureInfo{Timestamp: at(0), CaptureLength: len(data), Length: len(data)}, data); err != nil {
		t.Fatal(err)
	}
	capturetest.Close(t, f)
	if c := read(t, rtpcapture.Options{}, path); c.Fragments != 1 {
		t.Fatalf("IPv6 fragmented RTP: fragments = %d", c.Fragments)
	}
}

// R5/A3: hai file chồng thời gian (hoặc giờ bắt lùi trong một file) không làm hỏng cả capture: gói
// giữ thứ tự trong capture, số gói có giờ lùi được đếm. Cùng một file truyền hai lần chỉ đọc một lần.
func TestReadOverlappingFilesCountsBackwardsTime(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
	capturetest.WritePCAP(t, a, []capturetest.Packet{call(0, 1, true, idr), call(20, 3, true, pSl), call(40, 5, true, pSl)})
	capturetest.WritePCAP(t, b, []capturetest.Packet{call(10, 2, true, pSl), call(30, 4, true, pSl), call(50, 6, true, pSl)})
	s := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, a, b, filepath.Join(dir, ".", "a.pcap")).Streams[0]
	if s.Packets != 6 || s.Seq.Lost != 0 || s.Seq.Duplicate != 0 || s.TimeBackwards != 2 {
		t.Fatalf("merged stream: packets %d seq %+v time_backwards %d", s.Packets, s.Seq, s.TimeBackwards)
	}
	if !s.End.Equal(at(50)) || s.Duration != 0.05 {
		t.Fatalf("end %v duration %v, want the latest capture time", s.End, s.Duration)
	}
	back := read(t, rtpcapture.Options{}, write(t, "back.pcap", []capturetest.Packet{
		call(0, 1, true, idr), call(20, 2, true, pSl), call(10, 3, true, pSl),
	})).Streams[0]
	if back.Packets != 3 || back.TimeBackwards != 1 || back.Seq.Lost != 0 {
		t.Fatalf("one file with time going backwards: packets %d time_backwards %d seq %+v", back.Packets, back.TimeBackwards, back.Seq)
	}
}

// R6: bản ghi cuối file chưa ghi xong (gateway đang ghi, hoặc bị dừng) chỉ làm mất gói đó.
// C5: bản ghi cuối chưa ghi xong được đếm riêng (Incomplete), không lẫn với gói bị cắt theo snaplen.
func TestReadIncompleteLastRecordCountsIncomplete(t *testing.T) {
	path := write(t, "partial.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr), call(40, 4, true, pSl),
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-5); err != nil {
		t.Fatal(err)
	}
	c := read(t, rtpcapture.Options{}, path)
	if c.Streams[0].Packets != 3 || c.Incomplete != 1 || c.Truncated != 0 {
		t.Fatalf("packets %d incomplete %d truncated %d, want 3, 1, 0", c.Streams[0].Packets, c.Incomplete, c.Truncated)
	}
}

// R7: pcapng có hai interface khác link type (Ethernet + Linux SLL): gói của interface sau không mất.
func TestReadPcapngMixedLinkTypes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed.pcapng")
	f := capturetest.Create(t, path)
	w, err := pcapgo.NewNgWriter(f, layers.LinkTypeEthernet)
	if err != nil {
		t.Fatal(err)
	}
	sllID, err := w.AddInterface(pcapgo.NgInterface{LinkType: layers.LinkTypeLinuxSLL, SnapLength: 65535})
	if err != nil {
		t.Fatal(err)
	}
	ip := &layers.IPv4{Version: 4, IHL: 5, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IP{10, 0, 0, 1}, DstIP: net.IP{10, 0, 0, 2}}
	udp := &layers.UDP{SrcPort: 30000, DstPort: 20000}
	if err := udp.SetNetworkLayerForChecksum(ip); err != nil {
		t.Fatal(err)
	}
	pkt := &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: 1, SSRC: 1111, Marker: true}, Payload: idr}
	rtpBytes, err := pkt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if err := gopacket.SerializeLayers(buf, opts, ip, udp, gopacket.Payload(rtpBytes)); err != nil {
		t.Fatal(err)
	}
	sll := []byte{0, 0, 0, 1, 0, 6, 2, 0, 0, 0, 0, 1, 0, 0, 0x08, 0x00} // host, ARPHRD_ETHER, địa chỉ 6 byte, IPv4
	data := append(sll, buf.Bytes()...)
	ci := gopacket.CaptureInfo{Timestamp: at(0), CaptureLength: len(data), Length: len(data), InterfaceIndex: sllID}
	if err := w.WritePacket(ci, data); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	capturetest.Close(t, f)
	if c := read(t, rtpcapture.Options{}, path); len(c.Streams) != 1 || c.Streams[0].Packets != 1 {
		t.Fatalf("RTP on the Linux SLL interface: streams %+v", c.Streams)
	}
}

// A4: gói RTP chỉ có padding (hoặc keepalive rỗng) thuộc luồng: không tạo seq thủng, không làm hỏng frame.
func TestPaddingOnlyRTPIsNotLoss(t *testing.T) {
	padding := call(30, 4, false, nil)
	padding.RTP.Padding, padding.RTP.PaddingSize = true, 8
	c := read(t, rtpcapture.Options{}, write(t, "padding.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr),
		padding, call(40, 5, false, nil), // probe dùng timestamp riêng, keepalive rỗng
		call(66, 6, true, pSl),
	}))
	s := c.Streams[0]
	if s.Packets != 6 || s.Seq.Lost != 0 || s.Frames != 2 {
		t.Fatalf("packets %d frames %d seq %+v", s.Packets, s.Frames, s.Seq)
	}
	frames, stats := rtpcapture.DepacketizeH264(s.RTPPackets())
	if len(frames) != 2 || stats.BrokenFrames != 0 || stats.Padding != 2 || stats.Unsupported != 0 {
		t.Fatalf("frames %d stats %+v", len(frames), stats)
	}
	// Mất gói ngay trước gói padding vẫn được nhận ra ở gói có dữ liệu kế tiếp.
	frames, stats = rtpcapture.DepacketizeH264([]rtpcapture.Packet{rp(1, 0, true, idr), rp(3, 6000, false, nil), rp(4, 6000, true, pSl)})
	if stats.BrokenFrames != 1 || !frames[1].Broken {
		t.Fatalf("loss before padding: frames %+v stats %+v", frames, stats)
	}
}

// A2: hai access unit cùng RTP timestamp, gói trước đã có marker: hai frame.
func TestDepacketizeSameTimestampAfterMarkerStartsNewFrame(t *testing.T) {
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{rp(1, 0, true, idr), rp(2, 0, true, pSl), rp(3, 6000, true, pSl)})
	if len(frames) != 3 || stats.RepeatedTimestamps != 1 || stats.BrokenFrames != 0 {
		t.Fatalf("got %d frames, stats %+v", len(frames), stats)
	}
	if !frames[0].IDR || frames[1].IDR || frames[1].Timestamp != 0 {
		t.Fatalf("frames = %+v", frames)
	}
}

// A6: frame thiếu slice đầu (capture bắt đầu giữa frame nhiều slice): first_mb_in_slice ≠ 0.
func TestDepacketizeFrameWithoutFirstSliceIsBroken(t *testing.T) {
	// 0x40 = '010…': ue(v) first_mb_in_slice = 1.
	secondSlice := []byte{0x65, 0x40, 1}
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, secondSlice), rp(2, 0, true, []byte{0x65, 0x60, 2}),
		rp(3, 6000, false, pSl), rp(4, 6000, true, []byte{0x41, 0x40, 3}), // frame đủ hai slice
	})
	if !frames[0].Broken || frames[1].Broken || stats.MissingFirstSlice != 1 || stats.BrokenFrames != 1 {
		t.Fatalf("frames broken %v/%v, stats %+v", frames[0].Broken, frames[1].Broken, stats)
	}
}

// A7: các frame sau IDR cuối cùng cũng tính vào max_frames_between_idr.
func TestH264TimingCountsFramesAfterLastIDR(t *testing.T) {
	packets := []rtpcapture.Packet{rp(1, 0, true, idr)}
	for i := 1; i < 10; i++ {
		packets = append(packets, rp(int64(i+1), uint32(i*6000), true, pSl))
	}
	frames, _ := rtpcapture.DepacketizeH264(packets)
	if got := rtpcapture.H264Timing(frames).MaxFramesBetweenIDR; got != 10 {
		t.Fatalf("MaxFramesBetweenIDR = %d, want 10 (one IDR then 9 P frames)", got)
	}
}

// C1: một gói đến muộn hơn maxMisorder (bản sao của gói đã có) là gói trùng chứ không phải dãy số bắt
// đầu lại: RFC 3550 A.1 chỉ coi là bắt đầu lại khi gói kế tiếp nối tiếp gói vừa nhảy.
func TestReadLateStrayPacketIsNotRestart(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 300; i++ {
		packets = append(packets, call(i, uint16(1000+i), true, pSl))
	}
	packets = append(packets, again(packets[100], 301)) // bản sao của seq 1100, đến muộn 200 seq
	for i := 301; i <= 310; i++ {
		packets = append(packets, call(i+1, uint16(1000+i), true, pSl))
	}
	s := read(t, rtpcapture.Options{}, write(t, "stray.pcap", packets)).Streams[0]
	if s.Seq.Lost != 0 || s.Seq.Duplicate != 1 || s.Seq.Restarts != 0 || s.Seq.Last-s.Seq.First != 310 {
		t.Fatalf("one late duplicate: seq %+v, want lost 0, duplicate 1, restarts 0, 311 seqs", s.Seq)
	}
	if p := s.RTPPackets()[301]; !p.Duplicate || p.RTP.SequenceNumber != 1100 {
		t.Fatalf("packet 301 = raw %d duplicate %v, want the late copy of 1100 in capture order", p.RTP.SequenceNumber, p.Duplicate)
	}
}

// C1: hai file chồng nhau hơn maxMisorder gói. Gói có giờ bắt lùi không bao giờ là bắt đầu lại.
func TestReadOverlapBeyondMisorderIsDuplicate(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
	var pa, pb []capturetest.Packet
	for i := 1; i <= 300; i++ {
		pa = append(pa, call(i, uint16(i), true, pSl))
	}
	for i := 150; i <= 450; i++ {
		pb = append(pb, call(i, uint16(i), true, pSl))
	}
	capturetest.WritePCAP(t, a, pa)
	capturetest.WritePCAP(t, b, pb)
	s := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, a, b).Streams[0]
	if s.Seq.Lost != 0 || s.Seq.Duplicate != 151 || s.Seq.Restarts != 0 || s.Seq.Last != 450 {
		t.Fatalf("overlapping files: seq %+v, want lost 0, duplicate 151, restarts 0, last 450", s.Seq)
	}
}

// C1: gói nhảy tiến xa mà gói kế tiếp không nối tiếp (gói đó mất): vẫn là bắt đầu lại, không tính hàng
// nghìn gói mất; chỉ gói mất thật sau đó được tính.
func TestReadUnconfirmedForwardJumpIsRestart(t *testing.T) {
	s := read(t, rtpcapture.Options{}, write(t, "jump.pcap", []capturetest.Packet{
		call(0, 1, true, pSl), call(10, 2, true, pSl), call(20, 4000, true, pSl) /* 4001 mất */, call(30, 4002, true, pSl),
		call(40, 4003, true, pSl),
	})).Streams[0]
	if s.Seq.Restarts != 1 || s.Seq.Lost != 1 || s.Seq.Last-s.Seq.First != 5 {
		t.Fatalf("seq %+v, want restarts 1, lost 1 (seq 4001)", s.Seq)
	}
	packets := s.RTPPackets()
	if packets[2].RTP.SequenceNumber != 4000 || !packets[2].Restart || packets[3].Restart {
		t.Fatalf("restart flag must be on packet 4000 only, in capture order: %+v", packets)
	}
}

// C2: mất ≥ maxDropout gói liền mà luồng không lặng: chỗ bắt đầu lại là chỗ đứt, frame trước nó (chưa có
// marker) hỏng; frame sau nó đủ gói thì không hỏng.
func TestDepacketizeLongLossMarksFrameBroken(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "longloss.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr),
		call(10, 4, false, pSl), // slice 1 của frame nhiều slice (NAL đơn, chưa có marker); phần còn lại mất
		call(20, 4000, true, pSl), call(30, 4001, true, pSl),
	}))
	frames, stats := rtpcapture.DepacketizeH264(c.Streams[0].RTPPackets())
	if len(frames) != 4 || !frames[1].Broken || frames[2].Broken || frames[3].Broken {
		t.Fatalf("frames %d %+v; seq %+v stats %+v", len(frames), frames, c.Streams[0].Seq, stats)
	}
}

// C2: dãy số bắt đầu lại ngay sau một frame đủ (có marker) và frame mới đủ gói (sender khởi động lại gửi
// SPS/PPS/IDR): không frame nào bị báo hỏng chỉ vì bắt đầu lại.
func TestDepacketizeRestartAfterCompleteFrame(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "restart.pcap", []capturetest.Packet{
		call(0, 1, false, sps), call(0, 2, false, pps), call(0, 3, true, idr), call(10, 4, true, pSl),
		call(20, 40000, false, sps), call(20, 40001, false, pps), call(20, 40002, true, idr), call(30, 40003, true, pSl),
	}))
	frames, stats := rtpcapture.DepacketizeH264(c.Streams[0].RTPPackets())
	if c.Streams[0].Seq.Restarts != 1 || len(frames) != 4 || stats.BrokenFrames != 0 {
		t.Fatalf("seq %+v, frames %d, stats %+v", c.Streams[0].Seq, len(frames), stats)
	}
}

// C3: B-frame làm RTP timestamp theo thứ tự giải mã đi lùi rồi nhảy tới; nhịp tính theo thứ tự hiển thị.
// Frame đến theo thứ tự giải mã, mỗi frame cách nhau 1/30 s.
func TestH264TimingWithBFrames(t *testing.T) {
	order := []int{0, 3, 1, 2, 6, 4, 5, 9, 7, 8, 12, 10, 11}
	var packets []rtpcapture.Packet
	for i, n := range order {
		payload := pSl
		if i == 0 {
			payload = idr
		}
		p := rp(int64(i+1), uint32(n*3000), true, payload)
		p.Time = base.Add(time.Duration(i) * time.Second / 30)
		packets = append(packets, p)
	}
	frames, _ := rtpcapture.DepacketizeH264(packets)
	got := rtpcapture.H264Timing(frames)
	if got.FPS != 30 || got.GapCount != 0 || got.IntervalMaxMs != 33.333 {
		t.Fatalf("B-frames at 30 fps: fps %v, interval max %v, gaps %d %+v", got.FPS, got.IntervalMaxMs, got.GapCount, got.Gaps)
	}
}

// C6: file ngắn hơn 4 byte không phải capture, không phải lỗi.
func TestIsCaptureShortFile(t *testing.T) {
	for _, content := range []string{"", "ab"} {
		path := filepath.Join(t.TempDir(), "short.txt")
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, err := rtpcapture.IsCapture(path); got || err != nil {
			t.Fatalf("IsCapture(%q) = %v, %v; want false, nil", content, got, err)
		}
	}
}

// C7: Offset tính từ gói đầu của luồng nên âm khi các file truyền vào chồng thời gian; khi đó
// TimeBackwards > 0 (mock-video-rtp-sender từ chối capture như vậy).
func TestReadNegativeOffsetOnlyWithBackwardsTime(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
	other := mf(0, "10.0.0.1:30002", "10.0.0.2:20002", 1, true, idr)
	capturetest.WritePCAP(t, a, []capturetest.Packet{other, call(100, 2, true, pSl), call(200, 3, true, pSl)})
	capturetest.WritePCAP(t, b, []capturetest.Packet{call(50, 1, true, idr)})
	for _, s := range read(t, rtpcapture.Options{}, a, b).Streams {
		for _, p := range s.RTPPackets() {
			if p.Offset < 0 && s.TimeBackwards == 0 {
				t.Fatalf("stream %d seq %d: Offset %v < 0 without TimeBackwards", s.Index, p.Seq, p.Offset)
			}
		}
		if s.Destination == "10.0.0.2:20000" && (s.TimeBackwards != 1 || s.RTPPackets()[2].Offset != -50*time.Millisecond) {
			t.Fatalf("stream %d: time_backwards %d, packets %+v", s.Index, s.TimeBackwards, s.RTPPackets())
		}
	}
}

// Review4 #1: capture trên lo (mỗi gói hai lần), sender bắt đầu lại ở seq lùi xa. Bản ghi thứ hai của gói
// nhảy xa không được làm hỏng việc xác nhận: không mất gói, bản sao là gói trùng, không có frame thừa.
func TestReadBackwardRestartOnLoopback(t *testing.T) {
	var packets []capturetest.Packet
	ms := 0
	for _, first := range []uint16{40000, 10000} {
		for i := uint16(0); i < 20; i++ {
			p := call(ms, first+i, true, pSl)
			packets = append(packets, p, p)
			ms += 10
		}
	}
	s := read(t, rtpcapture.Options{}, write(t, "lo-restart.pcap", packets)).Streams[0]
	frames, stats := rtpcapture.DepacketizeH264(s.RTPPackets())
	jump, copy := s.RTPPackets()[40], s.RTPPackets()[41]
	if s.Seq.Lost != 0 || s.Seq.Restarts != 1 || s.Seq.Duplicate != 40 || s.Seq.Reordered != 0 ||
		len(frames) != 40 || stats.BrokenFrames != 0 {
		t.Fatalf("seq %+v, frames %d, stats %+v", s.Seq, len(frames), stats)
	}
	if !jump.Restart || jump.Duplicate || copy.Restart || !copy.Duplicate || copy.Seq != jump.Seq || jump.Seq != 40020 {
		t.Fatalf("jump %+v, copy %+v", jump, copy)
	}
}

// Review4 #4: gói khác (RTP timestamp khác) cùng Seq với một gói đã có, ví dụ cuộc gọi sau trên cùng flow
// bắt đầu ở dãy số chồng lên cuộc gọi trước, không phải gói trùng: mock sender phải phát lại nó. Từ Review5
// T3 nó là chỗ dãy số bắt đầu lại.
func TestReadSameSeqDifferentPacketIsNotDuplicate(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(i*10, uint16(4900+i), true, pSl))
	}
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(6000+i*10, uint16(4950+i), true, pSl))
	}
	s := read(t, rtpcapture.Options{}, write(t, "overlap-call.pcap", packets)).Streams[0]
	for _, p := range s.RTPPackets() {
		if p.Duplicate {
			t.Fatalf("seq %d (ts %d) marked duplicate; seq %+v", p.Seq, p.RTP.Timestamp, s.Seq)
		}
	}
	if s.Seq.Duplicate != 0 || s.Seq.Lost != 0 || s.Seq.Restarts != 1 || s.Seq.Reordered != 0 || s.Frames != 202 {
		t.Fatalf("seq %+v, frames %d", s.Seq, s.Frames)
	}
}

// Review4 #8: mất đuôi frame trước và slice đầu frame sau trong cùng một chỗ mất: frame sau hỏng vì mất
// gói, không phải "thiếu slice đầu dù không mất gói".
func TestDepacketizeLossBeforeFrameIsNotMissingFirstSlice(t *testing.T) {
	notFirst := []byte{0x41, 0x40} // first_mb_in_slice ≠ 0
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, true, idr),
		rp(2, 3000, false, pSl), // mất 3 (đuôi frame 3000) và 4 (slice đầu frame 6000)
		rp(5, 6000, true, notFirst),
	})
	if len(frames) != 3 || !frames[1].Broken || !frames[2].Broken || stats.MissingFirstSlice != 0 || stats.BrokenFrames != 2 {
		t.Fatalf("frames %d, stats %+v", len(frames), stats)
	}
	// Không mất gói thì vẫn đếm.
	_, stats = rtpcapture.DepacketizeH264([]rtpcapture.Packet{rp(1, 0, true, idr), rp(2, 3000, true, notFirst)})
	if stats.MissingFirstSlice != 1 {
		t.Fatalf("no loss: stats %+v", stats)
	}
}

// Review5 T3: sender bắt đầu lại ở seq nằm trong 100 seq dưới seq lớn nhất. Gói mới chiếm Seq của gói cũ
// (khác timestamp nên không trùng) và gói sau nối tiếp nó: là dãy số bắt đầu lại, xếp sau Seq lớn nhất.
// Bản trước xếp chung Seq nên bộ ráp xen kẽ gói của hai dãy và báo 51 frame hỏng dù không mất gói.
func TestReadSenderRestartBehindIsRestart(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(i*10, uint16(900+i), true, pSl))
	}
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(2000+i*10, uint16(950+i), true, pSl))
	}
	s := read(t, rtpcapture.Options{}, write(t, "restart-behind.pcap", packets)).Streams[0]
	frames, stats := rtpcapture.DepacketizeH264(s.RTPPackets())
	if s.Seq.Restarts != 1 || s.Seq.Reordered != 0 || s.Seq.Lost != 0 || s.Seq.Duplicate != 0 ||
		len(frames) != 202 || stats.BrokenFrames != 0 {
		t.Fatalf("seq %+v, frames %d, stats %+v", s.Seq, len(frames), stats)
	}
	for i := 1; i < len(frames); i++ {
		if frames[i].Time.Before(frames[i-1].Time) {
			t.Fatalf("frame %d placed after frame %d although captured earlier", i, i-1)
		}
	}
	if p := s.RTPPackets()[101]; !p.Restart || p.Seq != 1001 {
		t.Fatalf("first packet of the new sequence: %+v", p)
	}
}

// Review6 #2: sender bắt đầu lại ở seq thấp hơn seq đầu luồng và gói ngay sau gói đầu bị mất (không xác
// nhận được). Gói đó không thể là gói đến muộn của luồng (dưới seq đầu tiên): là chỗ bắt đầu lại. Bản trước
// xếp nó ở seq 500: First 500, Lost 499 giả, và gói đầu cuộc gọi mới đứng trước cả luồng.
func TestReadUnconfirmedRestartBelowFirstIsRestart(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(i*10, uint16(1000+i), true, pSl))
	}
	packets = append(packets, call(2000, 500, true, pSl)) // 501 mất
	for i := 2; i <= 50; i++ {
		packets = append(packets, call(2000+i*10, uint16(500+i), true, pSl))
	}
	s := read(t, rtpcapture.Options{}, write(t, "restart-low-lost.pcap", packets)).Streams[0]
	if s.Seq.First != 1000 || s.Seq.Lost != 1 || s.Seq.Restarts != 1 || s.Seq.Reordered != 0 {
		t.Fatalf("seq %+v, want first 1000, lost 1 (seq 501), restarts 1", s.Seq)
	}
	if p := s.RTPPackets()[101]; !p.Restart || p.Seq != 1101 {
		t.Fatalf("first packet of the new sequence: %+v", p)
	}
}

// Review6 #3: khoảng lặng SplitGap tính từ gói bắt muộn nhất của luồng, kể cả gói nhảy xa đang chờ. Bản
// trước tính từ End: gói đầu cuộc gọi mới (1,99 s sau) chờ trong luồng cũ, gói thứ hai (2,01 s sau End) mở
// luồng mới, nên luồng mới mất gói SPS/PPS và luồng cũ có một lần bắt đầu lại.
func TestReadSplitGapCountsPendingPacket(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i <= 100; i++ {
		packets = append(packets, call(i*100, uint16(1+i), true, pSl)) // cuộc gọi cũ tới 10,000 s
	}
	packets = append(packets, call(11990, 30000, false, stapAOf(sps, pps)), call(12010, 30001, true, idr))
	for i := 2; i <= 20; i++ {
		packets = append(packets, call(12010+i*100, uint16(30000+i), true, pSl))
	}
	c := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, write(t, "split-pending.pcap", packets))
	if len(c.Streams) != 1 {
		t.Fatalf("%d streams, want one: no gap between two packets exceeds 2 s", len(c.Streams))
	}
	if s := c.Streams[0]; s.Packets != 122 || s.Seq.Restarts != 1 || s.Seq.Lost != 0 || !s.SPS || !s.PPS {
		t.Fatalf("packets %d seq %+v sps/pps %v/%v", s.Packets, s.Seq, s.SPS, s.PPS)
	}
}

// Review6 #4: luồng audio không phải H.264 dù byte đầu payload có type 7/8: PCMU (PT tĩnh 0, byte 0x47 và
// 0xe8) và DTMF telephone-event (PT động 101, byte đầu là phím 7, 8: nal_ref_idc = 0).
func TestReadAudioStreamsAreNotH264(t *testing.T) {
	pcmu := func(ms int, seq uint16, marker bool, b0 byte) capturetest.Packet {
		payload := make([]byte, 160)
		for i := range payload {
			payload[i] = 0xd5
		}
		payload[0] = b0
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30002", Dst: "10.0.0.2:20002",
			RTP: capturetest.RTP(seq, uint32(ms*8), 2222, 0, marker, payload)}
	}
	dtmf := func(ms int, seq uint16, marker bool, digit byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30004", Dst: "10.0.0.2:20004",
			RTP: capturetest.RTP(seq, 8000, 3333, 101, marker, []byte{digit, 0x0a, 0x00, 0xa0})}
	}
	c := read(t, rtpcapture.Options{}, write(t, "audio.pcap", []capturetest.Packet{
		pcmu(0, 1, true, 0x47), pcmu(20, 2, false, 0xe8), pcmu(40, 3, false, 0x67), pcmu(60, 4, false, 0x68),
		dtmf(80, 10, true, 7), dtmf(100, 11, false, 8),
		call(120, 100, false, stapAOf(sps, pps)), call(120, 101, true, idr),
	}))
	for _, s := range c.Streams {
		if want := s.PayloadType == 96; s.SPS != want || s.PPS != want {
			t.Errorf("%s pt %d: sps/pps %v/%v, want %v", s.Destination, s.PayloadType, s.SPS, s.PPS, want)
		}
	}
	if h := rtpcapture.H264Streams(c.Streams); len(h) != 1 || h[0].PayloadType != 96 {
		t.Fatalf("H264 streams: %d", len(h))
	}
}

// Review6 #4: MF thật (data/video/input_video.pcap, 10444 → 10448) gửi SPS/PPS trong STAP-A có header 0x18
// (nal_ref_idc = 0, trái RFC 6184): vẫn là luồng H.264. Bản đầu của bản sửa #4 kiểm NRI cả header STAP-A
// nên báo luồng này không có SPS/PPS.
func TestReadSTAPAWithZeroNRIHasParameterSets(t *testing.T) {
	stap := append([]byte{0x18}, stapAOf(sps, pps)[1:]...)
	c := read(t, rtpcapture.Options{}, write(t, "stap-nri0.pcap", []capturetest.Packet{
		call(0, 1, false, stap), call(0, 2, true, idr),
	}))
	if s := c.Streams[0]; !s.SPS || !s.PPS || len(rtpcapture.H264Streams(c.Streams)) != 1 {
		t.Fatalf("sps/pps %v/%v", s.SPS, s.PPS)
	}
}

// Review6 #4: SPS phải có profile_idc H.264 hợp lệ: byte 0x67 rồi 0x00 (PT động, header NAL hợp lệ) không
// phải SPS.
func TestReadSPSNeedsKnownProfile(t *testing.T) {
	c := read(t, rtpcapture.Options{}, write(t, "bad-profile.pcap", []capturetest.Packet{
		call(0, 1, false, []byte{0x67, 0x00, 0x1f}), call(0, 2, false, pps), call(0, 3, true, idr),
	}))
	if s := c.Streams[0]; s.SPS || !s.PPS {
		t.Fatalf("sps/pps %v/%v, want false/true", s.SPS, s.PPS)
	}
}

// Review6 #5: frame không phải RTP bị cắt theo snaplen (SIP, TCP lớn) không tính vào Truncated: chỉ gói RTP
// bị cắt mới làm capture không dùng được (mock sender từ chối capture khi Truncated > 0).
func TestReadTruncatedNonRTPIsNotCounted(t *testing.T) {
	sip := capturetest.Packet{Time: at(5), Src: "10.0.0.1:5060", Dst: "10.0.0.2:5060", Raw: make([]byte, 1500), Snap: 200}
	c := read(t, rtpcapture.Options{}, write(t, "trunc-sip.pcap", []capturetest.Packet{
		call(0, 1, false, stapAOf(sps, pps)), sip, call(10, 2, true, idr),
	}))
	if c.Truncated != 0 || len(c.Streams) != 1 || c.Streams[0].Packets != 2 {
		t.Fatalf("truncated %d, streams %d", c.Truncated, len(c.Streams))
	}
	// UDP bị cắt trước hết header RTP (8 byte): không biết có phải RTP không, vẫn tính.
	short := call(20, 3, true, pSl)
	short.Snap = 50
	if c := read(t, rtpcapture.Options{}, write(t, "trunc-short.pcap", []capturetest.Packet{call(0, 1, true, idr), short})); c.Truncated != 1 {
		t.Fatalf("UDP cut inside the RTP header: truncated %d, want 1", c.Truncated)
	}
}

// Review6 #6: file pcap dừng ngay sau header 16 byte của bản ghi cuối (gateway ghi header và dữ liệu bằng
// hai lần ghi): bản ghi chưa ghi xong. Bản trước không đếm vì pcapgo trả io.EOF khi chưa đọc được byte dữ
// liệu nào.
func TestReadIncompleteAfterRecordHeader(t *testing.T) {
	last := call(40, 4, true, pSl)
	path := write(t, "header-only.pcap", []capturetest.Packet{call(0, 1, false, stapAOf(sps, pps)), call(0, 3, true, idr), last})
	one := write(t, "one.pcap", []capturetest.Packet{last})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	oneInfo, err := os.Stat(one)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-(oneInfo.Size()-24-16)); err != nil { // bỏ dữ liệu, giữ header
		t.Fatal(err)
	}
	c := read(t, rtpcapture.Options{}, path)
	if c.Streams[0].Packets != 2 || c.Incomplete != 1 || c.Truncated != 0 {
		t.Fatalf("packets %d incomplete %d truncated %d, want 2, 1, 0", c.Streams[0].Packets, c.Incomplete, c.Truncated)
	}
	if c := read(t, rtpcapture.Options{}, one); c.Incomplete != 0 {
		t.Fatalf("complete file: incomplete %d", c.Incomplete)
	}
}

// Review6 #7: hai file chồng nhau hơn 32767 gói: gói có giờ bắt lùi ở xa phía sau Seq lớn nhất. Bản trước
// lấy int16 nên xếp chúng ở phía trước: Last 125535, Lost 25536.
func TestReadOverlapBeyondHalfSeqSpaceIsDuplicate(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
	var pa, pb []capturetest.Packet
	for i := 0; i < 50000; i++ {
		pa = append(pa, call(i, uint16(i), true, pSl))
	}
	for i := 10000; i < 60000; i++ {
		pb = append(pb, call(i, uint16(i), true, pSl))
	}
	capturetest.WritePCAP(t, a, pa)
	capturetest.WritePCAP(t, b, pb)
	s := read(t, rtpcapture.Options{SplitGap: 2 * time.Second}, a, b).Streams[0]
	if s.Seq.Duplicate != 40000 || s.Seq.Lost != 0 || s.Seq.Last != 59999 || s.Seq.Restarts != 0 {
		t.Fatalf("seq %+v, want duplicate 40000, lost 0, last 59999", s.Seq)
	}
}

// Review7 #2b: gói có giờ bắt lùi (file chồng nhau) mang seq của một gói khác đã có: không bao giờ là bắt đầu
// lại. Bản trước đưa nó vào nhánh chờ xác nhận của T3 và gói sau xác nhận thành restart.
func TestReadBackwardsTimeCollisionIsNotRestart(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
	var pa, pb []capturetest.Packet
	for i := 1; i <= 300; i++ {
		pa = append(pa, call(i, uint16(i), true, pSl))
	}
	for i := 250; i <= 260; i++ { // cùng seq, RTP timestamp khác, giờ bắt sớm hơn cuối file a
		p := call(i-150, uint16(i), true, pSl)
		p.RTP.Timestamp += 12345
		pb = append(pb, p)
	}
	capturetest.WritePCAP(t, a, pa)
	capturetest.WritePCAP(t, b, pb)
	s := read(t, rtpcapture.Options{}, a, b).Streams[0]
	if s.Seq.Restarts != 0 || s.Seq.Last != 300 || s.Seq.Lost != 0 || s.TimeBackwards != 11 {
		t.Fatalf("seq %+v time_backwards %d, want no restart, last 300", s.Seq, s.TimeBackwards)
	}
}

// Review7 #1: pcapng bị cắt giữa block cuối, hoặc chỉ mất trailer 4 byte của block (gói đó bị bỏ dù dữ liệu
// đủ): bản ghi chưa ghi xong. Bản trước không đếm vì NgReader trả io.EOF. File pcapng đủ thì không đếm.
func TestReadIncompletePcapng(t *testing.T) {
	packets := []capturetest.Packet{call(0, 1, false, stapAOf(sps, pps)), call(0, 2, true, idr),
		call(40, 3, true, pSl), call(80, 4, true, pSl)}
	if c := read(t, rtpcapture.Options{}, write(t, "full.pcapng", packets)); c.Incomplete != 0 || c.Streams[0].Packets != 4 {
		t.Fatalf("complete pcapng: incomplete %d packets %d", c.Incomplete, c.Streams[0].Packets)
	}
	for _, cut := range []int64{30, 4} {
		path := write(t, "cut.pcapng", packets)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, info.Size()-cut); err != nil {
			t.Fatal(err)
		}
		if c := read(t, rtpcapture.Options{}, path); c.Incomplete != 1 || c.Streams[0].Packets != 3 {
			t.Fatalf("pcapng cut by %d bytes: incomplete %d packets %d, want 1 and 3", cut, c.Incomplete, c.Streams[0].Packets)
		}
	}
}

// Review7 #5: file rỗng hoặc ngắn hơn header file (gateway vừa tạo file, hoặc ghi header lỗi khi đầy đĩa)
// không làm hỏng cả lần đọc: bị bỏ qua và đếm vào Incomplete. Bản trước trả lỗi EOF cho cả bộ file.
func TestReadSkipsFileShorterThanHeader(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.pcap")
	capturetest.WritePCAP(t, good, []capturetest.Packet{call(0, 1, false, stapAOf(sps, pps)), call(0, 2, true, idr)})
	for name, content := range map[string][]byte{
		"empty.pcap":     nil,
		"partial.pcap":   {0xd4, 0xc3, 0xb2, 0xa1, 2, 0},
		"partial.pcapng": {0x0a, 0x0d, 0x0d, 0x0a, 0x1c, 0, 0},
	} {
		bad := filepath.Join(dir, name)
		if err := os.WriteFile(bad, content, 0o644); err != nil {
			t.Fatal(err)
		}
		c, err := rtpcapture.Read([]string{bad, good}, rtpcapture.Options{})
		if err != nil {
			t.Fatalf("%s among inputs: %v", name, err)
		}
		if c.Incomplete != 1 || len(c.Streams) != 1 || c.Streams[0].Packets != 2 {
			t.Fatalf("%s: incomplete %d streams %d", name, c.Incomplete, len(c.Streams))
		}
	}
	// File không phải capture vẫn là lỗi.
	text := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(text, []byte("not a capture file at all, long enough for a header"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := rtpcapture.Read([]string{good, text}, rtpcapture.Options{}); err == nil {
		t.Fatal("a text file among inputs: want an error")
	}
}

// Review7 #6: pcap nén gzip được Read đọc thì IsCapture cũng nhận (mock sender chọn chế độ capture theo nó).
// Gzip của thứ khác không phải capture.
func TestIsCaptureGzipPcap(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "a.pcap")
	capturetest.WritePCAP(t, plain, []capturetest.Packet{call(0, 1, false, stapAOf(sps, pps)), call(0, 2, true, idr)})
	data, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	gzipped := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		f := capturetest.Create(t, path)
		w := gzip.NewWriter(f)
		if _, err := w.Write(content); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		capturetest.Close(t, f)
		return path
	}
	for path, want := range map[string]bool{
		gzipped("a.pcap.gz", data):              true,
		gzipped("notes.gz", []byte("hello")):    false,
		gzipped("short.gz", []byte{0xd4, 0xc3}): false,
	} {
		if got, err := rtpcapture.IsCapture(path); err != nil || got != want {
			t.Fatalf("IsCapture(%s) = %v, %v; want %v", filepath.Base(path), got, err, want)
		}
	}
	if c := read(t, rtpcapture.Options{}, filepath.Join(dir, "a.pcap.gz")); c.Streams[0].Packets != 2 {
		t.Fatalf("Read gzip pcap: %d packets", c.Streams[0].Packets)
	}
}

// Review8 #1: gói nhảy tiến xa (sender bắt đầu lại) có giờ bắt sớm hơn gói trước một chút (giờ trong một file
// không đơn điệu: đồng hồ chỉnh lùi, capture gộp nhiều interface). Chỗ xếp lùi của nó nằm dưới First nên không
// thể là gói đã ghi ở file khác: vẫn là bắt đầu lại. Bản trước xếp nó ở Seq -45536 và báo mất 45536 gói.
func TestReadForwardRestartWithEarlierTimeIsRestart(t *testing.T) {
	var packets []capturetest.Packet
	for i := 0; i < 100; i++ {
		packets = append(packets, call(i*10, uint16(1+i), true, pSl))
	}
	j := call(0, 20000, true, pSl)
	j.Time = at(990).Add(-time.Microsecond)
	packets = append(packets, j)
	for i := 1; i < 50; i++ {
		packets = append(packets, call(1000+i*10, uint16(20000+i), true, pSl))
	}
	s := read(t, rtpcapture.Options{}, write(t, "restart-time.pcap", packets)).Streams[0]
	if s.Seq != (rtpcapture.SeqStats{First: 1, Last: 150, Restarts: 1}) || s.TimeBackwards != 1 {
		t.Fatalf("seq %+v time_backwards %d, want first 1, last 150, one restart, nothing lost", s.Seq, s.TimeBackwards)
	}
}

// Review8 #3: ngưỡng chồng file ghi trong tài liệu của Read: chồng tới 62537 gói (65536 − maxDropout + 1) thì
// mọi gói của bản sao là gói trùng, từ 62538 gói thì không (tài liệu trước ghi 65536).
func TestReadOverlapThresholdMatchesDoc(t *testing.T) {
	for _, tc := range []struct{ n, duplicates int }{{62537, 62537}, {62538, 0}} {
		dir := t.TempDir()
		a, b := filepath.Join(dir, "a.pcap"), filepath.Join(dir, "b.pcap")
		packets := make([]capturetest.Packet, tc.n)
		for i := range packets {
			packets[i] = call(i, uint16(i), true, pSl)
		}
		capturetest.WritePCAP(t, a, packets)
		capturetest.WritePCAP(t, b, packets)
		if s := read(t, rtpcapture.Options{}, a, b).Streams[0]; s.Seq.Duplicate != tc.duplicates {
			t.Fatalf("file and its copy of %d packets: duplicates %d, want %d (keep the Read doc in step)", tc.n,
				s.Seq.Duplicate, tc.duplicates)
		}
	}
}

// Review8 #4: bản ghi dài hơn snaplen ghi trong header file (Python dpkt ghi snaplen 1500 mà không cắt gói) vẫn
// đọc được, như tcpdump và Wireshark. Bản trước: cả lần đọc lỗi "capture length exceeds snap length".
func TestReadRecordLongerThanHeaderSnaplen(t *testing.T) {
	big := append(append([]byte{}, idr...), make([]byte, 1500)...)
	path := write(t, "snap1500.pcap", []capturetest.Packet{call(0, 1, false, stapAOf(sps, pps)), call(0, 2, true, big)})
	setPcapHeader(t, path, 16, 1500) // snaplen
	c := read(t, rtpcapture.Options{}, path)
	if s := c.Streams[0]; s.Packets != 2 || s.Frames != 1 || c.Truncated != 0 {
		t.Fatalf("packets %d frames %d truncated %d", s.Packets, s.Frames, c.Truncated)
	}
}

// Review8 #5: capture có link type gopacket không giải mã được (Linux SLL2 của `tcpdump -i any` bản mới) được
// đếm (Capture.UnknownLink) thay vì cho danh sách luồng rỗng không lời giải thích. Frame Ethernet không mang IP
// (LLDP, ethertype lạ) không tính.
func TestReadCountsUnknownLinkType(t *testing.T) {
	path := write(t, "sll2.pcap", []capturetest.Packet{call(0, 1, true, idr), call(10, 2, true, pSl)})
	setPcapHeader(t, path, 20, 276) // LINKTYPE_LINUX_SLL2
	if c := read(t, rtpcapture.Options{}, path); len(c.Streams) != 0 || c.UnknownLink != 2 {
		t.Fatalf("streams %d unknown_link %d, want 0 and 2", len(c.Streams), c.UnknownLink)
	}
	var frames [][]byte
	for _, ethType := range []layers.EthernetType{layers.EthernetTypeLinkLayerDiscovery, 0x88b5} {
		eth := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
			EthernetType: ethType}
		buf := gopacket.NewSerializeBuffer()
		if err := gopacket.SerializeLayers(buf, gopacket.SerializeOptions{}, eth, gopacket.Payload(make([]byte, 46))); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, buf.Bytes())
	}
	if c := read(t, rtpcapture.Options{}, writeFrames(t, "non-ip.pcap", frames)); c.UnknownLink != 0 {
		t.Fatalf("Ethernet frames without IP counted as an unknown link type: %d", c.UnknownLink)
	}
}

// Review8 #8: địa chỉ IPv6 có ngoặc vuông ("[2001:db8::1]:30000") để tách được địa chỉ và cổng; IPv4 giữ
// nguyên dạng "10.0.0.1:30000". Bản trước in "2001:db8::1:30000".
func TestReadIPv6EndpointsHaveBrackets(t *testing.T) {
	rtpBytes, err := capturetest.RTP(1, 0, 1111, 96, true, idr).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	ip6 := &layers.IPv6{Version: 6, NextHeader: layers.IPProtocolUDP, HopLimit: 64,
		SrcIP: net.ParseIP("2001:db8::1"), DstIP: net.ParseIP("2001:db8::2")}
	udp := &layers.UDP{SrcPort: 30000, DstPort: 20000}
	if err := udp.SetNetworkLayerForChecksum(ip6); err != nil {
		t.Fatal(err)
	}
	eth := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2},
		EthernetType: layers.EthernetTypeIPv6}
	buf := gopacket.NewSerializeBuffer()
	opts := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	if err := gopacket.SerializeLayers(buf, opts, eth, ip6, udp, gopacket.Payload(rtpBytes)); err != nil {
		t.Fatal(err)
	}
	s := read(t, rtpcapture.Options{}, writeFrames(t, "v6.pcap", [][]byte{buf.Bytes()})).Streams[0]
	if s.Source != "[2001:db8::1]:30000" || s.Destination != "[2001:db8::2]:20000" {
		t.Fatalf("source %q destination %q", s.Source, s.Destination)
	}
	v4 := read(t, rtpcapture.Options{}, write(t, "v4.pcap", []capturetest.Packet{call(0, 1, true, idr)})).Streams[0]
	if v4.Source != "10.0.0.1:30000" || v4.Destination != "10.0.0.2:20000" {
		t.Fatalf("IPv4: source %q destination %q", v4.Source, v4.Destination)
	}
}

// setPcapHeader ghi value (32 bit) vào header file pcap ở offset (capturetest ghi pcap little-endian).
func setPcapHeader(t *testing.T, path string, offset int, value uint32) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(raw[offset:], value)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeFrames ghi các frame Ethernet ra file pcap, cách nhau 1 ms.
func writeFrames(t *testing.T, name string, frames [][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f := capturetest.Create(t, path)
	w := pcapgo.NewWriter(f)
	if err := w.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		t.Fatal(err)
	}
	for i, data := range frames {
		if err := w.WritePacket(gopacket.CaptureInfo{Timestamp: at(i), CaptureLength: len(data), Length: len(data)}, data); err != nil {
			t.Fatal(err)
		}
	}
	capturetest.Close(t, f)
	return path
}
