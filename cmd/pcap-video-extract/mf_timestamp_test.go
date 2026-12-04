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

// Note F4 chỉ cho luồng vừa không marker vừa giữ nguyên RTP timestamp; report đếm picture theo slice header.
func TestConstantTimestampNoteOnlyWithoutMarker(t *testing.T) {
	const note = "RTP timestamp không đổi"
	p := func(ms int, seq uint16, ts uint32, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:40010",
			RTP: capturetest.RTP(seq, ts, 1111, 96, marker, payload)}
	}
	for _, tc := range []struct {
		name     string
		packets  []capturetest.Packet
		want     bool
		pictures float64
	}{
		{"no_marker_constant_ts", []capturetest.Packet{p(0, 1, 7, false, sps), p(0, 2, 7, false, pps), p(0, 3, 7, false, idr),
			p(60, 4, 7, false, pSl), p(120, 5, 7, false, pSl)}, true, 3},
		{"no_marker_ts_changes", []capturetest.Packet{p(0, 1, 0, false, sps), p(0, 2, 0, false, pps), p(0, 3, 0, false, idr),
			p(60, 4, 5400, false, pSl), p(120, 5, 10800, false, pSl)}, false, 3},
		{"marker_constant_ts", []capturetest.Packet{p(0, 1, 0, false, sps), p(0, 2, 0, false, pps), p(0, 3, 0, true, idr),
			p(60, 4, 0, true, pSl), p(120, 5, 0, true, pSl)}, false, 3},
		{"marker_ts_changes", []capturetest.Packet{p(0, 1, 0, false, sps), p(0, 2, 0, false, pps), p(0, 3, 0, true, idr),
			p(60, 4, 5400, true, pSl), p(120, 5, 10800, true, pSl)}, false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "s.pcap")
			capturetest.WritePCAP(t, path, tc.packets)
			dir := filepath.Join(t.TempDir(), "out")
			if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
				t.Fatal(err)
			}
			r := readReport(t, dir)
			notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n")
			if strings.Contains(notes, note) != tc.want || field(t, r, "stream.pictures") != tc.pictures {
				t.Fatalf("pictures %v, notes:\n%s", field(t, r, "stream.pictures"), notes)
			}
			// Review lượt 3 #3: fps = (picture − 1) / khoảng từ slice đầu picture đầu tới picture cuối
			// (0, 60, 120 ms → 16.7), không chia số picture cho cả thời lượng luồng (3 / 0.12 s = 25).
			if tc.want && (!strings.Contains(notes, "3 picture") || !strings.Contains(notes, "≈ 16.7 fps")) {
				t.Fatalf("note lacks the picture count or rate:\n%s", notes)
			}
		})
	}
}
