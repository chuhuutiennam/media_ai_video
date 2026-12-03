package main

import (
	"path/filepath"
	"strings"
	"testing"

	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

// Tái hiện F4 (trace MF server 2026-12-03): MF gửi RTP timestamp luôn 0 và không bật marker. Report chỉ
// ghi "1 frame hỏng", fps 0, không nói nguyên nhân, trong khi MP4 vẫn xem được (ffmpeg tách frame theo
// slice header) nên dễ hiểu nhầm là đầu vào tốt. Report phải nói rõ timestamp không đổi và không có marker.
func TestReportExplainsConstantTimestampWithoutMarker(t *testing.T) {
	big := make([]byte, 600)
	big[0], big[1] = 0x65, 0x88
	fu := func(header byte, from, to int) []byte { return append([]byte{0x7c, header}, big[from:to]...) }
	mf := func(ms int, seq uint16, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:40010",
			RTP: capturetest.RTP(seq, 0, 1111, 96, false, payload)}
	}
	path := filepath.Join(t.TempDir(), "mf.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		mf(0, 1, fu(0x01, 100, 300)), mf(0, 2, fu(0x41, 300, 400)), // luồng bắt đầu giữa một slice P, như trace
		mf(60, 3, sps), mf(60, 4, pps),
		mf(60, 5, fu(0x85, 1, 200)), mf(60, 6, fu(0x05, 200, 400)), mf(60, 7, fu(0x45, 400, 600)),
		mf(120, 8, pSl), mf(180, 9, pSl), mf(240, 10, pSl),
	})
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n")
	t.Logf("h264.frames=%v broken=%v timing.fps=%v; notes:\n%s",
		field(t, r, "h264.frames"), field(t, r, "h264.broken_frames"), field(t, r, "timing.fps"), notes)
	for _, want := range []string{"RTP timestamp không đổi", "marker"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q", want)
		}
	}
}
