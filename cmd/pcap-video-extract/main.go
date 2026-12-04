// pcap-video-extract trích một luồng video H264 (MF → gateway) từ pcap do gateway ghi
// (pcap.enabled) thành Annex-B stream.h264 kèm report.json, để kiểm tra đầu vào MF gửi sang.
// Không giải mã, không mã hoá lại: scripts/pcap-to-mp4.sh đóng stream.h264 thành MP4 bằng ffmpeg -c copy.
//
//	pcap-video-extract --list [--json] FILE...
//	pcap-video-extract (--stream N | --port P [--at TIME]) --out DIR FILE...
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"media-ai-gateway/internal/debug/rtpcapture"
)

const (
	timeLayout   = "2006-01-02T15:04:05.000Z07:00"
	atTolerance  = 10 * time.Second // --at có thể là giờ log ANSWER, trước gói RTP đầu tiên
	maxBrokenIDs = 200
	maxLostSeqs  = 200
	maxNoteSeqs  = 10
)

// location: múi giờ để in giờ và hiểu --at HH:MM:SS. Log gateway ghi giờ địa phương của máy chạy
// gateway, nên chạy công cụ với cùng múi giờ (biến môi trường TZ) hoặc dán nguyên trường ts của log.
var location = time.Local

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "pcap-video-extract:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("pcap-video-extract", flag.ContinueOnError)
	list := fs.Bool("list", false, "list RTP streams and exit")
	asJSON := fs.Bool("json", false, "with --list: print JSON")
	index := fs.Int("stream", -1, "stream index from --list")
	port := fs.Int("port", 0, "select by destination port (tcore_video_rtp_port from ANSWER)")
	atText := fs.String("at", "", "with --port: time inside the call: the gateway log ts (RFC3339) or HH:MM:SS[.mmm] in local time (TZ)")
	splitGap := fs.Duration("split-gap", 2*time.Second, "silence that starts a new stream within one flow (0 = never)")
	out := fs.String("out", "", "output directory for stream.h264 and report.json")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: pcap-video-extract --list [--json] FILE...\n"+
			"       pcap-video-extract (--stream N | --port P [--at TIME]) --out DIR FILE...")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	files := fs.Args()
	if len(files) == 0 {
		return errors.New("no capture file given (flags go before files)")
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	switch {
	case *list && (set["stream"] || set["port"] || set["at"] || set["out"]):
		return errors.New("--list cannot be combined with --stream, --port, --at or --out")
	case set["stream"] && (set["port"] || set["at"]):
		return errors.New("choose a stream with either --stream N or --port P [--at TIME], not both")
	case set["at"] && !set["port"]:
		return errors.New("--at selects among the streams of --port P")
	case *asJSON && !*list:
		return errors.New("--json only works with --list")
	case !*list && !set["stream"] && !set["port"]:
		return errors.New("choose a stream with --stream N or --port P (see --list)")
	case !*list && *out == "":
		return errors.New("--out DIR is required to extract a stream")
	}
	opt := rtpcapture.Options{SplitGap: *splitGap, Keep: func(*rtpcapture.Stream) bool { return false }}
	listed, err := rtpcapture.Read(files, opt)
	if err != nil {
		return err
	}
	if *list {
		return printList(stdout, listed, *asJSON)
	}
	chosen, err := selectStream(listed.Streams, *index, *port, *atText)
	if err != nil {
		return err
	}
	// Lần đọc thứ hai chỉ giữ gói của luồng đã chọn (Index ổn định giữa hai lần đọc).
	opt.Keep = func(s *rtpcapture.Stream) bool { return s.Index == chosen.Index }
	capture, err := rtpcapture.Read(files, opt)
	if err != nil {
		return err
	}
	stream, err := rereadStream(capture, chosen)
	if err != nil {
		return err
	}
	return extract(stdout, files, *splitGap, capture, stream, *out)
}

// rereadStream trả luồng đã chọn trong lần đọc thứ hai. File capture đổi giữa hai lần đọc (gateway xoay
// file) thì báo lỗi thay vì trích nhầm luồng; file chỉ dài thêm thì vẫn là luồng đó.
func rereadStream(c *rtpcapture.Capture, chosen *rtpcapture.Stream) (*rtpcapture.Stream, error) {
	if chosen.Index < len(c.Streams) {
		s := c.Streams[chosen.Index]
		if s.Source == chosen.Source && s.Destination == chosen.Destination && s.SSRC == chosen.SSRC && s.Start.Equal(chosen.Start) {
			return s, nil
		}
	}
	return nil, errors.New("capture files changed while reading (the gateway may have rotated them): run again")
}

func printList(w io.Writer, c *rtpcapture.Capture, asJSON bool) error {
	if asJSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		streams := c.Streams
		if streams == nil {
			streams = []*rtpcapture.Stream{} // JSON [] thay vì null
		}
		return enc.Encode(map[string]any{"streams": streams, "truncated": c.Truncated, "fragments": c.Fragments,
			"incomplete": c.Incomplete, "unknown_link": c.UnknownLink})
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "IDX\tSTART\tDUR(s)\tSOURCE\tDESTINATION\tSSRC\tPT\tPACKETS\tLOST\tDUP\tFRAMES\tSPS/PPS")
	for _, s := range c.Streams {
		fmt.Fprintf(tw, "%d\t%s\t%.2f\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d\t%s\n", s.Index, formatTime(s.Start), s.Duration,
			s.Source, s.Destination, s.SSRC, s.PayloadType, s.Packets, s.Seq.Lost, s.Seq.Duplicate, s.Frames, yesNo(s.SPS && s.PPS))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if c.Truncated > 0 || c.Fragments > 0 || c.Incomplete > 0 {
		fmt.Fprintf(w, "skipped: %d truncated packets, %d IP fragments, %d incomplete last records\n",
			c.Truncated, c.Fragments, c.Incomplete)
	}
	if c.UnknownLink > 0 {
		fmt.Fprintf(w, "skipped: %d packets of an unsupported link type (Linux SLL2 of tcpdump -i any?): "+
			"use the gateway pcap or capture with tcpdump -i <interface>\n", c.UnknownLink)
	}
	return nil
}

func selectStream(streams []*rtpcapture.Stream, index, port int, atText string) (*rtpcapture.Stream, error) {
	if len(streams) == 0 {
		return nil, errors.New("no RTP stream in the capture files (see --list)")
	}
	if index >= 0 {
		if index >= len(streams) {
			return nil, fmt.Errorf("--stream %d outside 0..%d (see --list)", index, len(streams)-1)
		}
		return streams[index], nil
	}
	if port <= 0 {
		return nil, errors.New("choose a stream with --stream N or --port P (see --list)")
	}
	var candidates []*rtpcapture.Stream
	for _, s := range streams {
		if destinationPort(s.Destination) == port {
			candidates = append(candidates, s)
		}
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no stream to port %d (see --list)", port)
	}
	if atText == "" {
		if len(candidates) == 1 {
			return candidates[0], nil
		}
		return nil, fmt.Errorf("%d streams to port %d: add --at TIME or use --stream N:\n%s", len(candidates), port, describe(candidates))
	}
	at, err := parseAt(atText)
	if err != nil {
		return nil, err
	}
	// Luồng gần --at nhất; nhiều luồng cùng gần nhất (ví dụ cùng chứa --at) thì không chọn thay người dùng.
	var best []*rtpcapture.Stream
	bestDistance := atTolerance + 1
	for _, s := range candidates {
		d := bestDistance + 1
		for _, when := range at.times(s) {
			d = min(d, distance(s, when))
		}
		switch {
		case d < bestDistance:
			best, bestDistance = []*rtpcapture.Stream{s}, d
		case d == bestDistance:
			best = append(best, s)
		}
	}
	if len(best) == 0 || bestDistance > atTolerance {
		return nil, fmt.Errorf("no stream to port %d within %v of --at %s (%s):\n%s", port, atTolerance, atText, at.zone(), describe(candidates))
	}
	if len(best) > 1 {
		return nil, fmt.Errorf("--at %s matches %d streams to port %d equally: use --stream N:\n%s", atText, len(best), port, describe(best))
	}
	return best[0], nil
}

// atTime là giá trị --at: một thời điểm (RFC3339, như trường ts của log gateway), hoặc chỉ giờ trong
// ngày theo location, khi đó ngày được thử theo từng luồng (capture có thể qua nửa đêm).
type atTime struct {
	abs   time.Time
	clock time.Time // chỉ dùng giờ, phút, giây, nano giây
}

func parseAt(text string) (atTime, error) {
	if t, err := time.Parse(time.RFC3339Nano, text); err == nil {
		return atTime{abs: t}, nil
	}
	clock, err := time.Parse("15:04:05.999999999", text)
	if err != nil {
		return atTime{}, fmt.Errorf("--at %q: want the gateway log ts (2026-12-02T14:57:21.123+07:00) or HH:MM:SS in local time (%s)",
			text, time.Now().In(location).Format("Z07:00"))
	}
	return atTime{clock: clock}, nil
}

// times trả các thời điểm --at có thể chỉ tới khi xét luồng s: chính thời điểm đó, hoặc giờ đó vào
// ngày trước, cùng ngày và ngày sau ngày bắt đầu của s.
func (a atTime) times(s *rtpcapture.Stream) []time.Time {
	if !a.abs.IsZero() {
		return []time.Time{a.abs}
	}
	day := s.Start.In(location)
	out := make([]time.Time, 0, 3)
	for offset := -1; offset <= 1; offset++ {
		out = append(out, time.Date(day.Year(), day.Month(), day.Day()+offset,
			a.clock.Hour(), a.clock.Minute(), a.clock.Second(), a.clock.Nanosecond(), location))
	}
	return out
}

func (a atTime) zone() string {
	if !a.abs.IsZero() {
		return formatTime(a.abs)
	}
	return "local time " + time.Now().In(location).Format("Z07:00")
}

// formatTime in giờ theo location kèm độ lệch múi giờ, cùng dạng trường ts của log gateway.
func formatTime(t time.Time) string { return t.In(location).Format(timeLayout) }

func distance(s *rtpcapture.Stream, when time.Time) time.Duration {
	switch {
	case when.Before(s.Start):
		return s.Start.Sub(when)
	case when.After(s.End):
		return when.Sub(s.End)
	}
	return 0
}

func destinationPort(addr string) int {
	port, err := strconv.Atoi(addr[strings.LastIndex(addr, ":")+1:])
	if err != nil {
		return -1
	}
	return port
}

func describe(streams []*rtpcapture.Stream) string {
	var b strings.Builder
	for _, s := range streams {
		fmt.Fprintf(&b, "  --stream %d: %s → %s, %s .. %s\n", s.Index, s.Source, s.Destination, formatTime(s.Start), formatTime(s.End))
	}
	return b.String()
}

type captureSummary struct {
	Streams     int `json:"streams"`
	Truncated   int `json:"truncated"`
	Fragments   int `json:"fragments"`
	Incomplete  int `json:"incomplete"`
	UnknownLink int `json:"unknown_link"`
}

type report struct {
	Inputs       []string               `json:"inputs"`
	SplitGapSec  float64                `json:"split_gap_sec"`
	Capture      captureSummary         `json:"capture"`
	Stream       *rtpcapture.Stream     `json:"stream"`
	H264         rtpcapture.H264Stats   `json:"h264"`
	Timing       rtpcapture.FrameTiming `json:"timing"`
	BrokenFrames []int                  `json:"broken_frame_list"` // tối đa maxBrokenIDs frame đầu
	LostSeqs     []int                  `json:"lost_seq_list"`     // seq 16 bit như Wireshark, tối đa maxLostSeqs
	OutputH264   string                 `json:"output_h264"`
	Notes        []string               `json:"notes"`

	// constantTS: mọi gói có dữ liệu (không tính gói trùng) cùng RTP timestamp rtpTS; pictureSpan: giờ bắt
	// từ slice đầu picture đầu tới picture cuối (chỉ dùng cho notes).
	constantTS  bool
	rtpTS       uint32
	pictureSpan time.Duration
}

func extract(stdout io.Writer, files []string, splitGap time.Duration, c *rtpcapture.Capture, s *rtpcapture.Stream, dir string) error {
	frames, stats := rtpcapture.DepacketizeH264(s.RTPPackets())
	r := report{
		Inputs: files, SplitGapSec: splitGap.Seconds(),
		Capture: captureSummary{Streams: len(c.Streams), Truncated: c.Truncated, Fragments: c.Fragments, Incomplete: c.Incomplete,
			UnknownLink: c.UnknownLink},
		Stream: s, H264: stats, Timing: rtpcapture.H264Timing(frames), BrokenFrames: []int{},
		LostSeqs: lostSeqs(s.RTPPackets(), maxLostSeqs),
	}
	r.rtpTS, r.constantTS = constantTimestamp(s.RTPPackets())
	r.pictureSpan = pictureSpan(s.RTPPackets())
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	r.OutputH264 = filepath.Join(dir, "stream.h264")
	var data []byte
	for _, f := range frames {
		data = append(data, f.Data...)
		if f.Broken && len(r.BrokenFrames) < maxBrokenIDs {
			r.BrokenFrames = append(r.BrokenFrames, f.Index)
		}
	}
	if err := os.WriteFile(r.OutputH264, data, 0o644); err != nil {
		return err
	}
	r.Notes = notes(r)
	encoded, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	reportPath := filepath.Join(dir, "report.json")
	if err := os.WriteFile(reportPath, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	printSummary(stdout, r, reportPath)
	return nil
}

func notes(r report) []string {
	s, h, t := r.Stream, r.H264, r.Timing
	out := []string{}
	if !s.SPS || !s.PPS {
		out = append(out, "Luồng không có SPS/PPS trong RTP: MP4 tạo ra sẽ không giải mã được.")
	}
	if s.Frames == 0 && r.constantTS {
		rate := ""
		if s.Pictures > 1 && r.pictureSpan > 0 {
			rate = fmt.Sprintf(", picture đầu tới picture cuối %.1f s (≈ %.1f fps theo giờ bắt)",
				r.pictureSpan.Seconds(), float64(s.Pictures-1)/r.pictureSpan.Seconds())
		}
		out = append(out, fmt.Sprintf("Luồng không bật marker và RTP timestamp không đổi (luôn %d), không theo RFC 6184 (MF thật "+
			"gửi như vậy): h264.frames, broken_frames và timing (fps, khoảng cách frame) tính theo marker/RTP timestamp nên "+
			"không dùng được. Theo slice header có %d picture%s. stream.h264 vẫn đủ dữ liệu, MP4 xem được vì "+
			"ffmpeg tách frame theo slice header. Gateway chỉ ra frame từ luồng này khi bật video.rtp_compat "+
			"(infer_frame_boundary, arrival_timestamp; mặc định bật).", r.rtpTS, s.Pictures, rate))
	}
	if s.Seq.Lost > 0 {
		seqs := make([]string, 0, maxNoteSeqs)
		for _, q := range r.LostSeqs[:min(len(r.LostSeqs), maxNoteSeqs)] {
			seqs = append(seqs, strconv.Itoa(q))
		}
		if s.Seq.Lost > maxNoteSeqs {
			seqs = append(seqs, "…")
		}
		out = append(out, fmt.Sprintf("%d gói mất (seq %s). Nguyên nhân có thể là MF/mạng, hoặc bộ ghi pcap của gateway bỏ gói: "+
			"xem log gateway 'pcap: packets dropped' và trường kernel_dropped, dropped của 'pcap: capture stopped' "+
			"(khác 0 là bộ ghi bỏ).", s.Seq.Lost, strings.Join(seqs, ", ")))
	}
	if s.Seq.Duplicate > 0 {
		out = append(out, fmt.Sprintf("%d gói trùng đã bỏ khi ráp frame. Capture AF_PACKET trên lo ghi mỗi gói hai lần; "+
			"trên interface thật thì đây là gói trùng từ mạng/MF.", s.Seq.Duplicate))
	}
	if s.Seq.Reordered > 0 {
		out = append(out, fmt.Sprintf("%d gói đến sai thứ tự (đã sắp lại theo seq).", s.Seq.Reordered))
	}
	if s.Seq.Restarts > 0 {
		out = append(out, fmt.Sprintf("Seq nhảy xa %d lần: coi là dãy số bắt đầu lại (sender khởi động lại), không tính là mất gói. "+
			"Nếu đó là hai cuộc gọi khác nhau trong cùng luồng, giảm --split-gap.", s.Seq.Restarts))
	}
	if s.TimeBackwards > 0 {
		out = append(out, fmt.Sprintf("%d gói có giờ bắt sớm hơn gói trước (các file truyền vào chồng thời gian?): frame vẫn "+
			"ráp theo seq, nhưng nhịp theo giờ bắt (capture_ms) có thể sai. Công cụ không hỗ trợ file chồng nhau: chồng "+
			"từ 62538 gói, hoặc file sau chứa lại cuộc gọi trước, cho kết quả sai; chỉ truyền các file không chồng nhau.",
			s.TimeBackwards))
	}
	switch {
	case t.FirstIDRFrame < 0:
		out = append(out, "Không có frame IDR nào: không giải mã được frame nào.")
	case t.FirstIDRFrame > 0:
		out = append(out, fmt.Sprintf("%d frame đầu đến trước IDR đầu tiên nên không giải mã được (bình thường nếu capture "+
			"bắt đầu giữa cuộc gọi).", t.FirstIDRFrame))
	}
	if h.BrokenFrames > 0 {
		out = append(out, fmt.Sprintf("%d frame hỏng (thiếu gói hoặc gói không hỗ trợ), xem broken_frame_list.", h.BrokenFrames))
	}
	if h.Unsupported > 0 {
		out = append(out, fmt.Sprintf("%d gói không thuộc packetization-mode=1 (gói đơn, STAP-A, FU-A) hoặc bị hỏng.", h.Unsupported))
	}
	if h.MissingMarker > 0 {
		out = append(out, fmt.Sprintf("%d frame không có marker bit ở gói cuối.", h.MissingMarker))
	}
	if h.MissingFirstSlice > 0 {
		out = append(out, fmt.Sprintf("%d frame thiếu slice đầu (first_mb_in_slice ≠ 0) dù không mất gói: thường do capture "+
			"bắt đầu giữa một frame nhiều slice.", h.MissingFirstSlice))
	}
	if h.RepeatedTimestamps > 0 {
		out = append(out, fmt.Sprintf("%d frame dùng lại RTP timestamp của frame trước (sau marker): nhịp theo RTP của các frame "+
			"này bằng 0.", h.RepeatedTimestamps))
	}
	if t.GapCount > 0 {
		out = append(out, fmt.Sprintf("%d khoảng hở bất thường giữa các frame, xem timing.gaps.", t.GapCount))
	}
	if r.Capture.Truncated > 0 || r.Capture.Fragments > 0 {
		out = append(out, fmt.Sprintf("Capture có %d gói bị cắt ngắn và %d mảnh IP đã bỏ qua (tính trên mọi luồng).",
			r.Capture.Truncated, r.Capture.Fragments))
	}
	if r.Capture.Incomplete > 0 {
		out = append(out, fmt.Sprintf("%d file kết thúc bằng bản ghi chưa ghi xong (gateway đang ghi hoặc bị dừng giữa chừng): "+
			"đã bỏ bản ghi đó, các gói trước nó vẫn đọc đủ.", r.Capture.Incomplete))
	}
	if r.Capture.UnknownLink > 0 {
		out = append(out, fmt.Sprintf("%d gói có link type công cụ không đọc được (Linux SLL2 của tcpdump -i any bản mới?) "+
			"đã bỏ qua: dùng file gateway ghi hoặc bắt bằng tcpdump -i <interface>.", r.Capture.UnknownLink))
	}
	return out
}

// constantTimestamp: các gói có dữ liệu (không tính gói trùng), ít nhất hai gói, cùng một RTP timestamp.
func constantTimestamp(packets []rtpcapture.Packet) (uint32, bool) {
	n, ts := 0, uint32(0)
	for _, p := range packets {
		if p.Duplicate || len(p.RTP.Payload) == 0 {
			continue
		}
		if n > 0 && p.RTP.Timestamp != ts {
			return 0, false
		}
		n, ts = n+1, p.RTP.Timestamp
	}
	return ts, n >= 2
}

// pictureSpan: giờ bắt từ gói mở picture (rtpcapture.StartsPicture) sớm nhất tới muộn nhất, không tính gói trùng.
func pictureSpan(packets []rtpcapture.Packet) time.Duration {
	var first, last time.Time
	for _, p := range packets {
		if p.Duplicate || !rtpcapture.StartsPicture(p.RTP.Payload) {
			continue
		}
		if first.IsZero() || p.Time.Before(first) {
			first = p.Time
		}
		if p.Time.After(last) {
			last = p.Time
		}
	}
	return last.Sub(first)
}

// lostSeqs liệt kê các seq không có trong luồng (giữa seq nhỏ nhất và lớn nhất), dạng 16 bit như
// trên dây. Tính từ seq thật của gói ngay trước chỗ mất, vì sau một lần bắt đầu lại (Seq.Restarts)
// Seq mở rộng không còn trùng 16 bit thấp với seq thật.
func lostSeqs(packets []rtpcapture.Packet, limit int) []int {
	kept := make([]rtpcapture.Packet, 0, len(packets))
	for _, p := range packets {
		if !p.Duplicate {
			kept = append(kept, p)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Seq < kept[j].Seq })
	out := []int{}
	for i := 1; i < len(kept) && len(out) < limit; i++ {
		prev := kept[i-1]
		for q := prev.Seq + 1; q < kept[i].Seq && len(out) < limit; q++ {
			out = append(out, int(prev.RTP.SequenceNumber+uint16(q-prev.Seq)))
		}
	}
	return out
}

func printSummary(w io.Writer, r report, reportPath string) {
	s, h, t := r.Stream, r.H264, r.Timing
	fmt.Fprintf(w, "Luồng %d: %s → %s, SSRC %d, PT %d, %s .. %s (%.2f s)\n", s.Index, s.Source, s.Destination, s.SSRC, s.PayloadType,
		formatTime(s.Start), formatTime(s.End), s.Duration)
	fmt.Fprintf(w, "Gói: %d (mất %d, trùng %d, sai thứ tự %d); SPS/PPS: %s\n", s.Packets, s.Seq.Lost, s.Seq.Duplicate, s.Seq.Reordered,
		yesNo(s.SPS && s.PPS))
	firstIDR := "không có IDR"
	if t.FirstIDRFrame >= 0 {
		firstIDR = fmt.Sprintf("IDR đầu ở frame %d", t.FirstIDRFrame)
	}
	fmt.Fprintf(w, "Frame: %d (hỏng %d, IDR %d, %s), fps %.3f, khoảng lớn nhất %.1f ms (RTP) / %.1f ms (giờ bắt)\n",
		h.Frames, h.BrokenFrames, h.IDRFrames, firstIDR, t.FPS, t.IntervalMaxMs, t.CaptureIntervalMaxMs)
	for _, n := range r.Notes {
		fmt.Fprintln(w, "  - "+n)
	}
	fmt.Fprintf(w, "Đã ghi: %s, %s\n", r.OutputH264, reportPath)
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}
