package rtpcapture_test

import (
	"bytes"
	"math/rand"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"

	"media-ai-gateway/internal/debug/rtpcapture"
)

// rp tạo một gói của luồng với Seq đã mở rộng; giờ bắt gói = RTP timestamp (90 kHz).
func rp(seq int64, ts uint32, marker bool, payload []byte) rtpcapture.Packet {
	return rtpcapture.Packet{
		RTP: &rtp.Packet{Header: rtp.Header{Version: 2, PayloadType: 96, SequenceNumber: uint16(seq), Timestamp: ts,
			SSRC: 1111, Marker: marker}, Payload: payload},
		Seq:  seq,
		Time: base.Add(time.Duration(ts) * time.Second / 90000),
	}
}

func annexB(nalus ...[]byte) []byte {
	var out []byte
	for _, n := range nalus {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

func stapAOf(nalus ...[]byte) []byte {
	out := []byte{0x78}
	for _, n := range nalus {
		out = append(out, byte(len(n)>>8), byte(len(n)))
		out = append(out, n...)
	}
	return out
}

// fuA chia nal thành parts mảnh FU-A.
func fuA(nal []byte, parts int) [][]byte {
	body := nal[1:]
	size := (len(body) + parts - 1) / parts
	var out [][]byte
	for i := 0; i < parts; i++ {
		end := min((i+1)*size, len(body))
		header := nal[0] & 0x1f
		if i == 0 {
			header |= 0x80
		}
		if i == parts-1 {
			header |= 0x40
		}
		out = append(out, append([]byte{nal[0]&0xe0 | 28, header}, body[i*size:end]...))
	}
	return out
}

func nal(header byte, size int, seed int64) []byte {
	b := make([]byte, size)
	rand.New(rand.NewSource(seed)).Read(b)
	b[0] = header
	if size > 1 {
		b[1] |= 0x80 // slice đầu frame: first_mb_in_slice = 0
	}
	return b
}

func checkStats(t *testing.T, got, want rtpcapture.H264Stats) {
	t.Helper()
	if got != want {
		t.Fatalf("stats = %+v\nwant    %+v", got, want)
	}
}

func TestDepacketizeSingleNALAndSTAPA(t *testing.T) {
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, stapAOf(sps, pps)), rp(2, 0, true, idr),
		rp(3, 6000, true, pSl),
	})
	if len(frames) != 2 {
		t.Fatalf("got %d frames", len(frames))
	}
	f0, f1 := frames[0], frames[1]
	if !bytes.Equal(f0.Data, annexB(sps, pps, idr)) || !f0.IDR || f0.Broken || f0.SeqFirst != 1 || f0.SeqLast != 2 ||
		f0.Timestamp != 0 || !f0.Time.Equal(base) || f0.Index != 0 {
		t.Fatalf("frame 0 = %+v", f0)
	}
	if !bytes.Equal(f1.Data, annexB(pSl)) || f1.IDR || f1.Broken || f1.Index != 1 || f1.Timestamp != 6000 {
		t.Fatalf("frame 1 = %+v", f1)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 2, IDRFrames: 1, SPS: 1, PPS: 1})
}

func TestDepacketizeFUAIsByteExact(t *testing.T) {
	big := nal(0x65, 3000, 1)
	parts := fuA(big, 3)
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(10, 0, false, sps), rp(11, 0, false, pps), rp(12, 0, false, parts[0]), rp(13, 0, false, parts[1]), rp(14, 0, true, parts[2]),
	})
	if len(frames) != 1 || !bytes.Equal(frames[0].Data, annexB(sps, pps, big)) || frames[0].Broken {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 1, IDRFrames: 1, SPS: 1, PPS: 1})
}

// Đóng gói bằng pion (STAP-A cho SPS/PPS, FU-A theo MTU) rồi ráp lại phải ra đúng bitstream.
func TestDepacketizeRoundTripWithPionPayloader(t *testing.T) {
	aus := [][][]byte{
		{sps, pps, nal(0x65, 5000, 2)},
		{nal(0x41, 2500, 3)},
		{nal(0x41, 40, 4)},
	}
	payloader := &codecs.H264Payloader{}
	var packets []rtpcapture.Packet
	seq := int64(65530) // qua vòng 16 bit
	for i, au := range aus {
		payloads := payloader.Payload(1200, annexB(au...))
		for j, payload := range payloads {
			packets = append(packets, rp(seq, uint32(i*6000), j == len(payloads)-1, payload))
			seq++
		}
	}
	frames, stats := rtpcapture.DepacketizeH264(packets)
	if len(frames) != len(aus) {
		t.Fatalf("got %d frames from %d packets", len(frames), len(packets))
	}
	for i, au := range aus {
		if !bytes.Equal(frames[i].Data, annexB(au...)) || frames[i].Broken {
			t.Fatalf("frame %d differs (broken=%v, %d bytes, want %d)", i, frames[i].Broken, len(frames[i].Data), len(annexB(au...)))
		}
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 3, IDRFrames: 1, SPS: 1, PPS: 1})
}

func TestDepacketizeLostFUAMiddleDropsOnlyThatNAL(t *testing.T) {
	parts := fuA(nal(0x65, 900, 5), 3)
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, sps), rp(2, 0, false, pps), rp(3, 0, false, parts[0]) /* 4 mất */, rp(5, 0, true, parts[2]),
		rp(6, 6000, true, pSl),
	})
	if len(frames) != 2 {
		t.Fatalf("got %d frames", len(frames))
	}
	if !frames[0].Broken || frames[0].IDR || !bytes.Equal(frames[0].Data, annexB(sps, pps)) {
		t.Fatalf("frame 0 = broken %v idr %v data %x", frames[0].Broken, frames[0].IDR, frames[0].Data)
	}
	if frames[1].Broken || !bytes.Equal(frames[1].Data, annexB(pSl)) {
		t.Fatalf("frame 1 must be intact: %+v", frames[1])
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 2, BrokenFrames: 1, DroppedNALs: 1, SPS: 1, PPS: 1})
}

// Mất mảnh đầu FU-A: các mảnh còn lại của NAL đó chỉ tính là một NAL bị bỏ.
func TestDepacketizeLostFUAStartCountsOneNAL(t *testing.T) {
	parts := fuA(nal(0x41, 900, 6), 3)
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, true, idr),
		/* 2 mất */ rp(3, 6000, false, parts[1]), rp(4, 6000, true, parts[2]),
		rp(5, 12000, true, pSl),
	})
	if len(frames) != 3 || frames[0].Broken || !frames[1].Broken || len(frames[1].Data) != 0 || frames[2].Broken {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 3, BrokenFrames: 1, DroppedNALs: 1, IDRFrames: 1})
}

// Mất gói cuối (mang marker) của một frame: frame đó hỏng, frame sau còn nguyên.
func TestDepacketizeLostFrameTailBlamesThatFrame(t *testing.T) {
	parts := fuA(nal(0x65, 900, 7), 3)
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, parts[0]), rp(2, 0, false, parts[1]), /* 3 (marker) mất */
		rp(4, 6000, true, pSl),
	})
	if len(frames) != 2 || !frames[0].Broken || len(frames[0].Data) != 0 || frames[1].Broken {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 2, BrokenFrames: 1, DroppedNALs: 1})
}

// Mất gói sau một frame đã có marker: các gói mất thuộc đầu frame sau (hoặc cả frame) → frame sau hỏng.
func TestDepacketizeLostFrameHeadBlamesNextFrame(t *testing.T) {
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, true, idr) /* 2 mất */, rp(3, 6000, true, pSl),
	})
	if len(frames) != 2 || frames[0].Broken || !frames[1].Broken {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 2, BrokenFrames: 1, IDRFrames: 1})
}

func TestDepacketizeSkipsDuplicatesAndReorders(t *testing.T) {
	dup := rp(3, 0, true, idr)
	dup.Duplicate = true
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, sps), rp(3, 0, true, idr), rp(2, 0, false, pps), dup,
	})
	if len(frames) != 1 || frames[0].Broken || !bytes.Equal(frames[0].Data, annexB(sps, pps, idr)) {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 1, IDRFrames: 1, SPS: 1, PPS: 1, Duplicates: 1})
}

func TestDepacketizeUnsupportedMissingMarkerAndUnfinishedLastFrame(t *testing.T) {
	// Frame 0 không có marker nhưng không mất gói; frame 1 là FU-B (packetization-mode=1 không
	// dùng); frame 3 không có marker vì capture kết thúc giữa frame.
	frames, stats := rtpcapture.DepacketizeH264([]rtpcapture.Packet{
		rp(1, 0, false, idr), rp(2, 6000, true, []byte{0x5d, 0x81, 1}), rp(3, 12000, true, pSl), rp(4, 18000, false, []byte{0x41, 0x89, 9}),
	})
	if len(frames) != 4 || frames[0].Broken || !frames[1].Broken || frames[2].Broken || !frames[3].Broken {
		t.Fatalf("frames = %+v", frames)
	}
	checkStats(t, stats, rtpcapture.H264Stats{Frames: 4, BrokenFrames: 2, Unsupported: 1, MissingMarker: 1, IDRFrames: 1})
}

func TestH264Timing(t *testing.T) {
	var packets []rtpcapture.Packet
	for i, ts := range []uint32{0, 6000, 12000, 18000, 36000, 42000} { // 18000 → 36000: thiếu 2 frame
		payload := pSl
		if i == 1 || i == 4 {
			payload = idr
		}
		packets = append(packets, rp(int64(i+1), ts, true, payload))
	}
	frames, _ := rtpcapture.DepacketizeH264(packets)
	timing := rtpcapture.H264Timing(frames)
	if timing.FPS != 15 || timing.IntervalMedianMs != 66.667 || timing.IntervalMaxMs != 200 || timing.CaptureIntervalMaxMs != 200 {
		t.Fatalf("timing = %+v", timing)
	}
	if len(timing.Gaps) != 1 || timing.Gaps[0].AfterFrame != 3 || timing.Gaps[0].RTPMs != 200 || timing.Gaps[0].CaptureMs != 200 {
		t.Fatalf("gaps = %+v", timing.Gaps)
	}
	if timing.FirstIDRFrame != 1 || timing.MaxFramesBetweenIDR != 3 {
		t.Fatalf("IDR timing = %+v", timing)
	}
	if empty := rtpcapture.H264Timing(nil); empty.FPS != 0 || empty.FirstIDRFrame != -1 {
		t.Fatalf("empty timing = %+v", empty)
	}
}
