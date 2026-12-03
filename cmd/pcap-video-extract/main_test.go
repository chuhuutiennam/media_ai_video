package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"media-ai-gateway/internal/debug/rtpcapture"
	"media-ai-gateway/internal/debug/rtpcapture/capturetest"
)

var (
	base = time.Date(2026, 12, 2, 7, 57, 20, 0, time.UTC)
	sps  = []byte{0x67, 0x42, 0xc0, 0x1f}
	pps  = []byte{0x68, 0xce, 0x3c, 0x80}
	// Slice đầu frame: byte sau header có bit đầu 1 (first_mb_in_slice = 0), như bitstream thật.
	idr = []byte{0x65, 0x88, 2, 3}
	pSl = []byte{0x41, 0x9a}
)

func at(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }

func pkt(ms int, dstPort string, seq uint16, marker bool, payload []byte) capturetest.Packet {
	return capturetest.Packet{Time: at(ms), Src: "10.0.0.1:30000", Dst: "10.0.0.2:" + dstPort,
		RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, marker, payload)}
}

func annexB(nalus ...[]byte) []byte {
	var out []byte
	for _, n := range nalus {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

// Hai cuộc gọi cùng cổng 40010 (MF dùng SSRC cố định, cổng được cấp lại) cách nhau 6 s,
// và một cuộc gọi trên cổng 40020.
func twoCallsOnePort(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ingress-20261202-075720-0001.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		pkt(0, "40010", 100, false, sps), pkt(0, "40010", 101, false, pps), pkt(0, "40010", 102, true, idr),
		pkt(10, "40020", 7, false, sps), pkt(10, "40020", 8, false, pps), pkt(10, "40020", 9, true, idr),
		pkt(66, "40010", 103, true, pSl),
		pkt(6000, "40010", 500, false, sps), pkt(6000, "40010", 501, false, pps), pkt(6000, "40010", 502, true, idr),
		pkt(6066, "40010", 503, true, pSl), pkt(6133, "40010", 504, true, pSl),
	})
	return path
}

func runTool(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := run(args, &out)
	return out.String(), err
}

func readReport(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatal(err)
	}
	var r map[string]any
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func field(t *testing.T, r map[string]any, path string) any {
	t.Helper()
	var cur any = r
	for _, key := range strings.Split(path, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("%s: %v is not an object", path, cur)
		}
		cur = m[key]
	}
	return cur
}

func TestListShowsEachCallAsStream(t *testing.T) {
	path := twoCallsOnePort(t)
	out, err := runTool(t, "--list", path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) < 4 || !strings.Contains(lines[0], "IDX") {
		t.Fatalf("list output:\n%s", out)
	}
	if !strings.Contains(out, "2026-12-02T07:57:20.000Z") || !strings.Contains(out, "2026-12-02T07:57:26.000Z") ||
		strings.Count(out, "10.0.0.2:40010") != 2 || strings.Count(out, "10.0.0.2:40020") != 1 {
		t.Fatalf("list output:\n%s", out)
	}

	jsonOut, err := runTool(t, "--list", "--json", path)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Streams []struct {
			Index       int    `json:"index"`
			Destination string `json:"destination"`
			Packets     int    `json:"packets"`
		} `json:"streams"`
		Truncated *int `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &listed); err != nil {
		t.Fatalf("%v: %s", err, jsonOut)
	}
	if len(listed.Streams) != 3 || listed.Streams[2].Index != 2 || listed.Streams[2].Packets != 5 || listed.Truncated == nil {
		t.Fatalf("json list = %s", jsonOut)
	}
}

func TestExtractByPortAndTime(t *testing.T) {
	path := twoCallsOnePort(t)
	for _, when := range []string{"2026-12-02T07:57:26.050Z", "07:57:25", "2026-12-02T14:57:26+07:00"} {
		t.Run(when, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			out, err := runTool(t, "--port", "40010", "--at", when, "--out", dir, path)
			if err != nil {
				t.Fatal(err)
			}
			h264, err := os.ReadFile(filepath.Join(dir, "stream.h264"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(h264, annexB(sps, pps, idr, pSl, pSl)) {
				t.Fatalf("stream.h264 = %x", h264)
			}
			r := readReport(t, dir)
			if field(t, r, "stream.index") != 2.0 || field(t, r, "stream.seq.first") != 500.0 || field(t, r, "h264.frames") != 3.0 {
				t.Fatalf("report = %v", r)
			}
			if !strings.Contains(out, "10.0.0.2:40010") || !strings.Contains(out, "stream.h264") {
				t.Fatalf("summary:\n%s", out)
			}
		})
	}
}

func TestExtractByIndexAndUniquePort(t *testing.T) {
	path := twoCallsOnePort(t)
	dir := filepath.Join(t.TempDir(), "byindex")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	if h264, _ := os.ReadFile(filepath.Join(dir, "stream.h264")); !bytes.Equal(h264, annexB(sps, pps, idr, pSl)) {
		t.Fatalf("stream 0 = %x", h264)
	}
	dir = filepath.Join(t.TempDir(), "byport")
	if _, err := runTool(t, "--port", "40020", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	if r := readReport(t, dir); field(t, r, "stream.destination") != "10.0.0.2:40020" {
		t.Fatalf("report = %v", r)
	}
}

func TestSelectionErrors(t *testing.T) {
	path := twoCallsOnePort(t)
	out := filepath.Join(t.TempDir(), "o")
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--port", "40010", "--out", out, path}, "--at"},
		{[]string{"--port", "40010", "--at", "08:30:00", "--out", out, path}, "no stream"},
		{[]string{"--port", "41000", "--out", out, path}, "no stream"},
		{[]string{"--stream", "9", "--out", out, path}, "outside"},
		{[]string{"--out", out, path}, "--stream"},
		{[]string{"--stream", "0", path}, "--out"},
		{[]string{"--list"}, "capture file"},
		{[]string{"--port", "40010", "--at", "yesterday", "--out", out, path}, "--at"},
	}
	for _, tc := range cases {
		if _, err := runTool(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: error %v, want %q", tc.args, err, tc.want)
		}
	}
}

// Mất một mảnh FU-A, capture ghi mỗi gói hai lần (lo) và luồng bắt đầu giữa GOP.
func TestReportExplainsInputProblems(t *testing.T) {
	big := make([]byte, 600)
	big[0], big[1] = 0x65, 0x88
	fu := func(header byte, from, to int) []byte {
		return append([]byte{0x7c, header}, big[from:to]...)
	}
	var packets []capturetest.Packet
	for _, p := range []capturetest.Packet{
		pkt(0, "40010", 1, true, pSl), // trước IDR đầu tiên
		pkt(66, "40010", 2, false, sps), pkt(66, "40010", 3, false, pps),
		pkt(66, "40010", 4, false, fu(0x85, 1, 200)) /* 5 mất */, pkt(66, "40010", 6, true, fu(0x45, 400, 600)),
		pkt(133, "40010", 7, true, pSl),
	} {
		packets = append(packets, p, p)
	}
	path := filepath.Join(t.TempDir(), "lossy.pcap")
	capturetest.WritePCAP(t, path, packets)
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	checks := map[string]any{
		"stream.seq.lost": 1.0, "stream.seq.duplicate": 6.0, "h264.frames": 3.0, "h264.broken_frames": 1.0,
		"h264.dropped_nals": 1.0, "h264.duplicates_skipped": 6.0, "timing.first_idr_frame": -1.0, "capture.streams": 1.0,
	}
	for path, want := range checks {
		if got := field(t, r, path); got != want {
			t.Fatalf("%s = %v, want %v", path, got, want)
		}
	}
	if broken := field(t, r, "broken_frame_list").([]any); len(broken) != 1 || broken[0] != 1.0 {
		t.Fatalf("broken_frame_list = %v", broken)
	}
	if lost := field(t, r, "lost_seq_list").([]any); len(lost) != 1 || lost[0] != 5.0 {
		t.Fatalf("lost_seq_list = %v", lost)
	}
	notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n")
	for _, want := range []string{"trùng", "mất (seq 5)", "IDR"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes lack %q:\n%s", want, notes)
		}
	}
}

// Seq mất được liệt kê theo 16 bit (như Wireshark), kể cả khi mất ngay chỗ quay vòng.
func TestLostSeqListAcrossWraparound(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wrap.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		pkt(0, "40010", 65533, false, sps), pkt(0, "40010", 65534, false, pps), pkt(0, "40010", 65535, true, idr),
		/* 0 và 1 mất */ pkt(66, "40010", 2, true, pSl) /* 3 mất */, pkt(133, "40010", 4, true, pSl),
	})
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	lost := field(t, r, "lost_seq_list").([]any)
	if len(lost) != 3 || lost[0] != 0.0 || lost[1] != 1.0 || lost[2] != 3.0 || field(t, r, "stream.seq.lost") != 3.0 {
		t.Fatalf("lost_seq_list = %v", lost)
	}
}

func TestReportWarnsWithoutParameterSets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nosps.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{pkt(0, "40010", 1, true, idr), pkt(66, "40010", 2, true, pSl)})
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	notes := strings.Join(toStrings(field(t, readReport(t, dir), "notes").([]any)), "\n")
	if !strings.Contains(notes, "SPS/PPS") {
		t.Fatalf("notes:\n%s", notes)
	}
}

func toStrings(v []any) []string {
	out := make([]string, len(v))
	for i, s := range v {
		out[i], _ = s.(string)
	}
	return out
}

// Giờ không kèm ngày (--at HH:MM:SS) hiểu theo múi giờ máy chạy công cụ; test cố định múi giờ.
func TestMain(m *testing.M) {
	location = time.UTC
	os.Exit(m.Run())
}

func withLocation(t *testing.T, loc *time.Location) {
	t.Helper()
	old := location
	location = loc
	t.Cleanup(func() { location = old })
}

// B1: capture qua nửa đêm, --at HH:MM:SS phải tìm theo ngày của từng cuộc gọi.
func TestAtClockTimeAcrossMidnight(t *testing.T) {
	day1, day2 := time.Date(2026, 12, 1, 23, 59, 58, 0, time.UTC), time.Date(2026, 12, 2, 0, 10, 0, 0, time.UTC)
	p := func(when time.Time, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: when, Src: "10.0.0.1:30000", Dst: "10.0.0.2:20010",
			RTP: capturetest.RTP(seq, uint32(when.UnixMilli()*90), 1111, 96, marker, payload)}
	}
	path := filepath.Join(t.TempDir(), "midnight.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		p(day1, 1, false, sps), p(day1, 2, false, pps), p(day1, 3, true, idr),
		p(day2, 900, false, sps), p(day2, 901, false, pps), p(day2, 902, true, idr),
	})
	for when, want := range map[string]float64{"00:10:00": 1, "23:59:59": 0} {
		dir := filepath.Join(t.TempDir(), "out")
		if _, err := runTool(t, "--port", "20010", "--at", when, "--out", dir, path); err != nil {
			t.Fatalf("--at %s: %v", when, err)
		}
		if got := field(t, readReport(t, dir), "stream.index"); got != want {
			t.Fatalf("--at %s picked stream %v, want %v", when, got, want)
		}
	}
}

// B2: log gateway ghi giờ địa phương ("ts":"…+07:00"). HH:MM:SS theo múi giờ máy chạy công cụ, và
// danh sách in giờ kèm múi giờ để so trực tiếp với log.
func TestAtClockTimeUsesLocalZone(t *testing.T) {
	withLocation(t, time.FixedZone("ICT", 7*3600))
	path := twoCallsOnePort(t)
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--port", "40010", "--at", "14:57:26", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	if got := field(t, readReport(t, dir), "stream.index"); got != 2.0 {
		t.Fatalf("--at 14:57:26 (+07:00) picked stream %v, want 2 (07:57:26Z)", got)
	}
	out, err := runTool(t, "--list", path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "2026-12-02T14:57:20.000+07:00") {
		t.Fatalf("list must show local time with offset:\n%s", out)
	}
}

// B4: cờ chọn luồng mâu thuẫn hoặc thừa phải báo lỗi thay vì bị bỏ qua.
func TestConflictingSelectionFlags(t *testing.T) {
	path := twoCallsOnePort(t)
	out := filepath.Join(t.TempDir(), "o")
	for _, args := range [][]string{
		{"--stream", "0", "--port", "40020", "--out", out, path},
		{"--stream", "0", "--at", "07:57:20", "--out", out, path},
		{"--at", "07:57:20", "--out", out, path},
		{"--list", "--stream", "0", path},
		{"--list", "--out", out, path},
	} {
		if _, err := runTool(t, args...); err == nil {
			t.Errorf("%v: no error", args)
		}
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("nothing may be written on a usage error: %v", err)
	}
}

// B6: --out tương đối vẫn cho đường dẫn tuyệt đối trong report và tóm tắt.
func TestOutputPathsAreAbsolute(t *testing.T) {
	path := twoCallsOnePort(t)
	t.Chdir(t.TempDir())
	out, err := runTool(t, "--stream", "1", "--out", "rel", path)
	if err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs("rel")
	if got := field(t, readReport(t, "rel"), "output_h264"); got != filepath.Join(abs, "stream.h264") {
		t.Fatalf("output_h264 = %v", got)
	}
	if !strings.Contains(out, filepath.Join(abs, "report.json")) {
		t.Fatalf("summary must print absolute paths:\n%s", out)
	}
}

// R1: seq bắt đầu lại trong cùng luồng không tính là mất; seq mất vẫn in đúng giá trị 16 bit.
func TestReportSeqRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		pkt(0, "40010", 100, false, sps), pkt(0, "40010", 101, true, idr) /* 102 mất */, pkt(66, "40010", 103, true, pSl),
		pkt(133, "40010", 40000, false, sps), pkt(133, "40010", 40001, true, idr) /* 40002 mất */, pkt(200, "40010", 40003, true, pSl),
	})
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	lost := field(t, r, "lost_seq_list").([]any)
	if len(lost) != 2 || lost[0] != 102.0 || lost[1] != 40002.0 || field(t, r, "stream.seq.restarts") != 1.0 {
		t.Fatalf("lost_seq_list = %v, seq = %v", lost, field(t, r, "stream.seq"))
	}
	if notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n"); !strings.Contains(notes, "bắt đầu lại") {
		t.Fatalf("notes:\n%s", notes)
	}
}

// D5: hai luồng tới cùng cổng chồng thời gian (khác cổng nguồn); --at nằm trong cả hai → báo mơ hồ.
func TestAtInsideTwoStreamsIsAmbiguous(t *testing.T) {
	src := func(ms int, from string, seq uint16, marker bool, payload []byte) capturetest.Packet {
		return capturetest.Packet{Time: at(ms), Src: from, Dst: "10.0.0.2:40010",
			RTP: capturetest.RTP(seq, uint32(ms*90), 1111, 96, marker, payload)}
	}
	path := filepath.Join(t.TempDir(), "tie.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		src(0, "10.0.0.1:30000", 1, false, sps), src(0, "10.0.0.1:30000", 2, false, pps), src(0, "10.0.0.1:30000", 3, true, idr),
		src(10, "10.0.0.1:30002", 7, false, sps), src(10, "10.0.0.1:30002", 8, false, pps), src(10, "10.0.0.1:30002", 9, true, idr),
		src(1000, "10.0.0.1:30000", 4, true, pSl), src(1000, "10.0.0.1:30002", 10, true, pSl),
	})
	_, err := runTool(t, "--port", "40010", "--at", "07:57:20.500", "--out", filepath.Join(t.TempDir(), "o"), path)
	if err == nil || !strings.Contains(err.Error(), "--stream 0") || !strings.Contains(err.Error(), "--stream 1") {
		t.Fatalf("--at inside two overlapping streams: error %v, want an ambiguity error listing both --stream choices", err)
	}
	// Một luồng gần hơn hẳn thì vẫn chọn được.
	if _, err := runTool(t, "--port", "40010", "--at", "07:57:20.005", "--out", filepath.Join(t.TempDir(), "o"), path); err != nil {
		t.Fatalf("--at inside only one stream: %v", err)
	}
}

// D7: --json chỉ dùng với --list.
func TestJSONRequiresList(t *testing.T) {
	_, err := runTool(t, "--json", "--stream", "0", "--out", filepath.Join(t.TempDir(), "o"), twoCallsOnePort(t))
	if err == nil || !strings.Contains(err.Error(), "--json") {
		t.Fatalf("--json without --list: error %v", err)
	}
}

// D8: luồng không có IDR: tóm tắt không in chỉ số frame -1.
func TestSummaryWithoutIDR(t *testing.T) {
	path := filepath.Join(t.TempDir(), "noidr.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		pkt(0, "40010", 1, false, sps), pkt(0, "40010", 2, false, pps), pkt(0, "40010", 3, true, pSl), pkt(66, "40010", 4, true, pSl),
	})
	out, err := runTool(t, "--stream", "0", "--out", filepath.Join(t.TempDir(), "o"), path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "frame -1") || !strings.Contains(out, "không có IDR") {
		t.Fatalf("summary:\n%s", out)
	}
}

// C5: bản ghi cuối chưa ghi xong được báo riêng (capture.incomplete), không lẫn với gói bị cắt theo snaplen.
func TestReportIncompleteLastRecord(t *testing.T) {
	path := twoCallsOnePort(t)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, info.Size()-5); err != nil {
		t.Fatal(err)
	}
	listed, err := runTool(t, "--list", "--json", path)
	if err != nil {
		t.Fatal(err)
	}
	var list struct{ Incomplete, Truncated int }
	if err := json.Unmarshal([]byte(listed), &list); err != nil || list.Incomplete != 1 || list.Truncated != 0 {
		t.Fatalf("--list --json: %+v, %v", list, err)
	}
	dir := filepath.Join(t.TempDir(), "o")
	if _, err := runTool(t, "--stream", "0", "--out", dir, path); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n")
	if field(t, r, "capture.incomplete") != 1.0 || field(t, r, "capture.truncated") != 0.0 ||
		!strings.Contains(notes, "chưa ghi xong") || strings.Contains(notes, "bị cắt ngắn") {
		t.Fatalf("capture %v, notes:\n%s", field(t, r, "capture"), notes)
	}
}

// Review4 #5: file capture đổi giữa hai lần đọc (gateway xoay file): không trích nhầm luồng, không panic.
func TestRereadStreamDetectsChangedCapture(t *testing.T) {
	a := &rtpcapture.Stream{Index: 0, Source: "10.0.0.1:30000", Destination: "10.0.0.2:20010", SSRC: 1111, Start: at(0)}
	b := &rtpcapture.Stream{Index: 1, Source: "10.0.0.1:30000", Destination: "10.0.0.2:20020", SSRC: 1111, Start: at(10)}
	grown := *b
	grown.Packets = 99
	for name, tc := range map[string]struct {
		streams []*rtpcapture.Stream
		ok      bool
	}{
		"same":      {[]*rtpcapture.Stream{a, b}, true},
		"grown":     {[]*rtpcapture.Stream{a, &grown}, true},
		"fewer":     {[]*rtpcapture.Stream{a}, false},
		"reordered": {[]*rtpcapture.Stream{b, a}, false},
	} {
		s, err := rereadStream(&rtpcapture.Capture{Streams: tc.streams}, b)
		if tc.ok != (err == nil) || tc.ok && s != tc.streams[1] {
			t.Errorf("%s: stream %v, err %v", name, s, err)
		}
		if err != nil && !strings.Contains(err.Error(), "changed") {
			t.Errorf("%s: error %q does not explain the capture changed", name, err)
		}
	}
}

// noRTP ghi capture chỉ có một gói UDP không phải RTP.
func noRTP(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "no-rtp.pcap")
	capturetest.WritePCAP(t, path, []capturetest.Packet{
		{Time: at(0), Src: "10.0.0.1:5000", Dst: "10.0.0.2:6000", Raw: []byte("hello, this is not rtp")},
	})
	return path
}

// Review8 #6: --list --json trên capture không có luồng RTP in "streams": [] (script duyệt được), không phải null.
func TestListJSONWithoutStreams(t *testing.T) {
	out, err := runTool(t, "--list", "--json", noRTP(t))
	if err != nil {
		t.Fatal(err)
	}
	var list map[string]any
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatal(err)
	}
	if streams, ok := list["streams"].([]any); !ok || len(streams) != 0 {
		t.Fatalf("streams = %#v, want []", list["streams"])
	}
}

// Review8 #7: lỗi tham số báo ngay, trước khi đọc capture (pcap nhiều GB đọc mất vài phút, file hỏng che lỗi
// tham số); capture không có luồng RTP báo rõ thay vì "--stream 0 outside 0..-1".
func TestArgumentErrorsBeforeReading(t *testing.T) {
	notCapture := filepath.Join(t.TempDir(), "notes.pcap")
	if err := os.WriteFile(notCapture, []byte("not a capture file, but long enough for a header"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "o")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--port", "6000", notCapture}, "--out"},
		{[]string{"--stream", "0", notCapture}, "--out"},
		{[]string{"--out", out, notCapture}, "--stream"},
		{[]string{"--stream", "0", "--out", out, noRTP(t)}, "no RTP stream"},
		{[]string{"--port", "6000", "--out", out, noRTP(t)}, "no RTP stream"},
	} {
		if _, err := runTool(t, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%v: error %v, want %q", tc.args, err, tc.want)
		}
	}
}

// Review8 #5: gói có link type công cụ không đọc được (Linux SLL2 của `tcpdump -i any`) hiện trong --list,
// --list --json và report.json kèm cách bắt lại, thay vì danh sách rỗng không lời giải thích.
func TestReportsUnknownLinkType(t *testing.T) {
	good := twoCallsOnePort(t)
	raw, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint32(raw[20:], 276) // LINKTYPE_LINUX_SLL2
	sll2 := filepath.Join(t.TempDir(), "any.pcap")
	if err := os.WriteFile(sll2, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	listed, err := runTool(t, "--list", sll2)
	if err != nil || !strings.Contains(listed, "12 packets of an unsupported link type") || !strings.Contains(listed, "tcpdump -i <interface>") {
		t.Fatalf("--list: %v\n%s", err, listed)
	}
	listed, err = runTool(t, "--list", "--json", sll2)
	var list struct {
		UnknownLink int `json:"unknown_link"`
	}
	if err != nil || json.Unmarshal([]byte(listed), &list) != nil || list.UnknownLink != 12 {
		t.Fatalf("--list --json: %v\n%s", err, listed)
	}
	dir := filepath.Join(t.TempDir(), "o")
	if _, err := runTool(t, "--stream", "0", "--out", dir, good, sll2); err != nil {
		t.Fatal(err)
	}
	r := readReport(t, dir)
	notes := strings.Join(toStrings(field(t, r, "notes").([]any)), "\n")
	if field(t, r, "capture.unknown_link") != 12.0 || !strings.Contains(notes, "link type") {
		t.Fatalf("capture %v, notes:\n%s", field(t, r, "capture"), notes)
	}
}

// Review8 #8: chọn luồng theo --port vẫn đúng khi địa chỉ IPv6 in trong ngoặc vuông.
func TestDestinationPortIPv6(t *testing.T) {
	for addr, want := range map[string]int{"[2001:db8::2]:20000": 20000, "10.0.0.2:40010": 40010} {
		if got := destinationPort(addr); got != want {
			t.Fatalf("destinationPort(%q) = %d, want %d", addr, got, want)
		}
	}
}
