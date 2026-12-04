package main

import (
	"fmt"
	"os"
	"time"

	"github.com/pion/rtp"

	"media-ai-gateway/internal/debug/rtpcapture"
)

type timedPacket struct {
	Packet *rtp.Packet
	Offset time.Duration
	Seq    int64 // số thứ tự đã mở rộng qua vòng 16 bit; chỉ có khi phát từ capture
	// Duplicate: bản ghi thứ hai của một gói (--pcap-keep-duplicates): được gửi đi, nhưng không giải mã
	// lại (--frames-dir) và không đếm thêm frame.
	Duplicate bool
}

// captureStream là một luồng H264 trong capture; JSON của nó là một phần tử "streams" của --inspect.
type captureStream = rtpcapture.Stream

func isCapture(path string) (bool, error) {
	return rtpcapture.IsCapture(path)
}

// readCapture trả các luồng H264 (SPS/PPS trong RTP, có frame) của capture, đánh số từ 0.
// Không tách flow theo khoảng lặng: giữ cách đánh số --pcap-stream mà E2E đang dùng.
func readCapture(path string) ([]*captureStream, error) {
	c, err := rtpcapture.Read([]string{path}, rtpcapture.Options{})
	if err != nil {
		return nil, err
	}
	if c.Truncated > 0 {
		return nil, fmt.Errorf("capture contains truncated packets; record with full snaplen")
	}
	if c.Incomplete > 0 {
		fmt.Fprintln(os.Stderr, "warning: capture ends with an incomplete record (file still being written?); ignored")
	}
	// Phát lại theo giờ bắt gói: giờ lùi sẽ làm sai nhịp gửi.
	for _, s := range c.Streams {
		if s.TimeBackwards > 0 {
			return nil, fmt.Errorf("capture timestamps go backwards for SSRC %d (%d packets)", s.SSRC, s.TimeBackwards)
		}
	}
	h264 := rtpcapture.H264Streams(c.Streams)
	if len(h264) == 0 {
		return nil, fmt.Errorf("no plaintext H264 RTP stream with SPS/PPS found in capture")
	}
	return h264, nil
}

// capturePackets trả các gói của luồng index trong duration đầu, cắt ở marker cuối. Khoảng phát không có gói
// marker nào (MF thật: RTP timestamp luôn 0, không marker) thì cắt trước slice đầu của picture cuối: picture
// kết thúc khi picture sau bắt đầu, nên không biết picture cuối đã đủ gói chưa. Gói trùng (capture trên lo ghi mỗi gói hai lần) bị bỏ,
// trừ khi keepDuplicates: phát y nguyên capture. Gói không có payload (chỉ padding, keepalive) được phát
// như MF gửi; --frames-dir không giải mã chúng.
func capturePackets(path string, index int, duration time.Duration, keepDuplicates bool) ([]timedPacket, *captureStream, error) {
	streams, err := readCapture(path)
	if err != nil {
		return nil, nil, err
	}
	if index < 0 || index >= len(streams) {
		return nil, nil, fmt.Errorf("pcap-stream %d outside available streams 0..%d", index, len(streams)-1)
	}
	s := streams[index]
	var packets []timedPacket
	markerCut, pictureCut, marker, started := 0, 0, false, false
	for _, item := range s.RTPPackets() {
		if item.Offset >= duration {
			break
		}
		if item.Duplicate && !keepDuplicates {
			continue
		}
		if !item.Duplicate && rtpcapture.StartsPicture(item.RTP.Payload) {
			if started {
				pictureCut = len(packets) // picture trước đã đủ gói
			}
			started = true
		}
		// The lab negotiates PT 96. Keep sequence, SSRC, timestamp, extensions,
		// padding and H264 payload; only remap the dynamic payload type.
		item.RTP.PayloadType = 96
		packets = append(packets, timedPacket{Packet: item.RTP, Offset: item.Offset, Seq: item.Seq, Duplicate: item.Duplicate})
		if item.RTP.Marker {
			markerCut, marker = len(packets), true
		}
	}
	complete := pictureCut
	if marker {
		complete = markerCut
	}
	packets = packets[:complete] // Never end replay halfway through a fragmented AU.
	if len(packets) == 0 {
		return nil, nil, fmt.Errorf("no complete H264 frame in selected capture interval")
	}
	return packets, s, nil
}
