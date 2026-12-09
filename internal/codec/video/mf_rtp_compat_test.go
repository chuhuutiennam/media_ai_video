package video

// Tái hiện đầu vào MF thật, hai trace server:
//   - 2026-12-03 (data/trace/ingress-20261203-152510-0001.pcap): RTP H.264 timestamp luôn 0, không bật marker ở
//     gói nào (FU-A, mỗi frame một slice, SPS/PPS trước mỗi IDR). Chỉ đóng access unit theo marker / timestamp đổi
//     thì không AU nào được giải mã: parser suy ranh giới AU từ slice header (rtp_compat.infer_frame_boundary,
//     Config.DisableAUBoundaryInference).
//   - 2026-12-08 (data/trace/20261208083732_trace/): timestamp, marker đúng, nhưng gói SPS, PPS đứng riêng cũng bật
//     marker — mỗi AU chỉ có SPS/PPS làm libavcodec báo "no frame!": parser ghép chúng vào frame sau
//     (rtp_compat.merge_parameter_sets, Config.DisableParamSetMerge).
// Các test ghi hành vi mong muốn: mỗi frame được giải mã; frame cuối chưa có frame sau để đóng thì được phép thiếu.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/rtp/codecs"

	"media-ai-gateway/internal/debug/rtpcapture"
)

// mfTrace: một trace MF thật. wantMerges: trace có AU chỉ gồm SPS/PPS (marker trên gói SPS, PPS) — bật ghép thì
// phải có lần ghép, để test không âm thầm thôi kiểm việc ghép nếu file trace bị thay.
type mfTrace struct {
	path       string
	wantMerges bool
}

// mfTraces: trace thật, không nằm trong repo (data/ trong .gitignore; thiếu thì bỏ qua). Mặc định cả hai trace MF:
// 2026-12-03 (RTP timestamp 0, không marker) và 2026-12-08 (marker cả trên gói SPS/PPS). MF_TRACE_PCAP thay bằng một
// trace. strict: trace mặc định — đã biết decode_errors 0 và kết quả khi tắt ghép; trace qua MF_TRACE_PCAP có thể
// hỏng thật nên chỉ ghi log.
func mfTraces() (traces []mfTrace, strict bool) {
	if p := os.Getenv("MF_TRACE_PCAP"); p != "" {
		return []mfTrace{{path: p}}, false
	}
	dir := filepath.Join("..", "..", "..", "data", "trace")
	return []mfTrace{
		{path: filepath.Join(dir, "ingress-20261203-152510-0001.pcap")},
		{path: filepath.Join(dir, "20261208083732_trace", "ingress-20261207-173844-0001.pcap"), wantMerges: true},
	}, true
}

// pushDrain đẩy một gói rồi rút mọi frame sẵn sàng, như sessionVideoPipeline.push.
func pushDrain(t *testing.T, dec *Decoder, seq uint16, ts uint32, marker bool, payload []byte) []*Frame {
	t.Helper()
	if _, err := dec.PushRTP(seq, ts, marker, payload); err != nil {
		t.Logf("push_rtp seq %d: %v", seq, err)
	}
	var out []*Frame
	for {
		f, ok := dec.ReceiveFrame()
		if !ok {
			return out
		}
		out = append(out, f)
	}
}

// vclStart: gói mở đầu một slice (gói đơn type 1/5, hoặc mảnh FU-A đầu của slice); trả type NAL.
func vclStart(payload []byte) (byte, bool) {
	switch nt := payload[0] & 0x1f; nt {
	case 1, 5:
		return nt, true
	case 28:
		if len(payload) > 1 && payload[1]&0x80 != 0 {
			if inner := payload[1] & 0x1f; inner == 1 || inner == 5 {
				return inner, true
			}
		}
	}
	return 0, false
}

// Fixture x264 giống MF (Baseline 480x640, mỗi frame một slice, SPS/PPS trước mỗi IDR), mọi gói
// timestamp 0 và không marker.
func TestDecoder_MFZeroTimestampNoMarker(t *testing.T) {
	requireFFmpeg(t)
	const fps, seconds, gop = 15, 3, 15
	groups := genH264RTPFrameGroupsGOP(t, 480, 640, fps, seconds, gop)

	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()

	var frames []*Frame
	fua := 0
	for _, g := range groups {
		for _, p := range g {
			if p.Payload[0]&0x1f == 28 {
				fua++
			}
			frames = append(frames, pushDrain(t, dec, p.SequenceNumber, 0, false, p.Payload)...)
		}
	}
	st := dec.Stats()
	t.Logf("fixture %d AU (%d gói FU-A); giải mã %d frame; stats: packets=%d au_completed=%d idr=%d decoded=%d decode_errors=%d waiting_idr=%v inferred=%d",
		len(groups), fua, len(frames), st.RTPPacketsInput, st.AccessUnitsCompleted, st.IDRFrames, st.DecodedFrames, st.DecodeErrors, st.WaitingForIDR, st.InferredAUBoundaries)
	if want := len(groups) - 1; len(frames) < want {
		t.Fatalf("luồng kiểu MF (timestamp 0, không marker): giải mã %d/%d frame, muốn >= %d", len(frames), len(groups), want)
	}
	if st.DecodeErrors != 0 || st.InferredAUBoundaries == 0 {
		t.Fatalf("muốn decode_errors 0 và có AU đóng theo slice header; stats=%+v", st)
	}
}

// Công tắc tắt suy ranh giới AU: quay lại đúng RFC 6184 (chỉ marker / timestamp đổi), luồng kiểu MF
// không ra frame nào.
func TestDecoder_MFInferenceDisabled(t *testing.T) {
	requireFFmpeg(t)
	groups := genH264RTPFrameGroupsGOP(t, 320, 240, 15, 2, 15)
	dec, err := NewDecoder(Config{DisableAUBoundaryInference: true})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	var frames []*Frame
	for _, g := range groups {
		for _, p := range g {
			frames = append(frames, pushDrain(t, dec, p.SequenceNumber, 0, false, p.Payload)...)
		}
	}
	if st := dec.Stats(); len(frames) != 0 || st.AccessUnitsCompleted != 0 || st.InferredAUBoundaries != 0 {
		t.Fatalf("tắt suy ranh giới: muốn 0 frame, 0 AU; được %d frame, stats=%+v", len(frames), st)
	}
}

// Luồng chuẩn (marker ở gói cuối mỗi AU, timestamp tăng): không AU nào phải đóng theo slice header,
// giải mã đủ mọi frame như trước.
func TestDecoder_MarkerStreamNoInference(t *testing.T) {
	requireFFmpeg(t)
	groups := genH264RTPFrameGroupsGOP(t, 320, 240, 15, 2, 15)
	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	var frames []*Frame
	for _, g := range groups {
		for _, p := range g {
			frames = append(frames, pushDrain(t, dec, p.SequenceNumber, p.Timestamp, p.Marker, p.Payload)...)
		}
	}
	if st := dec.Stats(); len(frames) < len(groups)-1 || st.InferredAUBoundaries != 0 || st.DecodeErrors != 0 {
		t.Fatalf("luồng có marker: muốn >= %d frame, 0 AU suy ra, 0 lỗi; được %d frame, stats=%+v", len(groups)-1, len(frames), st)
	}
}

// MF (trace server 2026-12-08) gửi RTP timestamp theo frame và marker ở gói cuối mỗi frame, nhưng gói SPS và
// PPS đứng riêng trước mỗi IDR cũng bật marker. Mỗi gói đó thành một AU không có slice: libavcodec in
// "no frame!" và decode_errors tăng (2 mỗi IDR, trừ cặp đầu luồng chỉ vào cache). Mặc định ghép chúng vào AU
// IDR: 0 lỗi, đủ frame; tắt ghép (DisableParamSetMerge) ra đúng số lỗi như trên server.
func TestDecoder_MarkerOnParamSets(t *testing.T) {
	data := encodeAnnexB(t, 320, 240, 15, 3, "") // -g 15, 3 giây: 3 IDR, SPS/PPS trước mỗi IDR
	type pkt struct {
		ts     uint32
		marker bool
		nal    []byte
	}
	var pkts []pkt
	slices, idrs, ts := 0, 0, uint32(0)
	for _, n := range splitAnnexBNALUs(data) {
		switch n[0] & 0x1f {
		case 5:
			idrs++
			fallthrough
		case 1: // mỗi frame một slice (-threads 1): marker ở gói cuối frame, frame sau ts mới
			pkts = append(pkts, pkt{ts, true, n})
			slices++
			ts += 6000
		case 7, 8: // như MF: marker trên gói SPS / PPS, ts của IDR sau
			pkts = append(pkts, pkt{ts, true, n})
		default:
			pkts = append(pkts, pkt{ts, false, n})
		}
	}
	if idrs < 2 {
		t.Fatalf("fixture: %d IDR, muốn >= 2", idrs)
	}
	run := func(cfg Config) ([]*Frame, Stats) {
		dec, err := NewDecoder(cfg)
		if err != nil {
			t.Fatalf("NewDecoder: %v", err)
		}
		defer dec.Close()
		var frames []*Frame
		for i, p := range pkts {
			frames = append(frames, pushDrain(t, dec, uint16(i+1), p.ts, p.marker, p.nal)...)
		}
		return frames, dec.Stats()
	}
	frames, st := run(Config{})
	offFrames, off := run(Config{DisableParamSetMerge: true})
	t.Logf("%d slice, %d IDR; ghép: %d frame, au=%d decode_errors=%d; tắt ghép: %d frame, au=%d decode_errors=%d",
		slices, idrs, len(frames), st.AccessUnitsCompleted, st.DecodeErrors, len(offFrames), off.AccessUnitsCompleted, off.DecodeErrors)
	if len(frames) != slices || st.DecodeErrors != 0 || st.AccessUnitsCompleted != uint64(slices) || st.IDRFrames != uint64(idrs) ||
		st.ParamSetMerges != uint64(2*(idrs-1)) || off.ParamSetMerges != 0 {
		t.Fatalf("ghép NAL tham số: muốn %d frame, %d AU, %d IDR, 0 lỗi; được %d frame, stats=%+v", slices, slices, idrs, len(frames), st)
	}
	for _, f := range frames {
		if f.Width != 320 || f.Height != 240 {
			t.Fatalf("frame %dx%d, muốn 320x240", f.Width, f.Height)
		}
	}
	if want := uint64(2 * (idrs - 1)); off.DecodeErrors != want || len(offFrames) != slices {
		t.Fatalf("tắt ghép: muốn %d lỗi decode (AU chỉ SPS / chỉ PPS), %d frame; được %d lỗi, %d frame",
			want, slices, off.DecodeErrors, len(offFrames))
	}
}

// multiPPSStream: luồng x264 (slice dùng PPS 0, -g 15, 3 IDR) có marker trên SPS/PPS như MF, sau mỗi PPS 0 thêm gói
// PPS id 1 có marker. idrAt: chỉ số gói IDR.
func multiPPSStream(t *testing.T) (in []rtpIn, idrAt []int, slices int) {
	data := encodeAnnexB(t, 320, 240, 15, 3, "")
	ts := uint32(0)
	for _, n := range splitAnnexBNALUs(data) {
		switch n[0] & 0x1f {
		case 5:
			idrAt = append(idrAt, len(in))
			fallthrough
		case 1:
			in = append(in, rtpIn{ts, true, n})
			slices++
			ts += 6000
		case 7:
			in = append(in, rtpIn{ts, true, n})
		case 8:
			in = append(in, rtpIn{ts, true, n}, rtpIn{ts, true, nalPPS1})
		default:
			in = append(in, rtpIn{ts, false, n})
		}
	}
	if len(idrAt) < 3 {
		t.Fatalf("fixture: %d IDR, muốn >= 3", len(idrAt))
	}
	return in, idrAt, slices
}

// decodeRTPIn giải mã các gói; gap ≥ 0: sequence RTP nhảy 1 trước gói gap (mất một gói, không mất dữ liệu).
func decodeRTPIn(t *testing.T, cfg Config, in []rtpIn, gap int) (int, Stats) {
	t.Helper()
	dec, err := NewDecoder(cfg)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	frames, seq := 0, uint16(1)
	for i, p := range in {
		if i == gap {
			seq++
		}
		frames += len(pushDrain(t, dec, seq, p.ts, p.marker, p.payload))
		seq++
	}
	return frames, dec.Stats()
}

// firstGOPSlices: số slice từ IDR đầu tới trước IDR thứ hai.
func firstGOPSlices(in []rtpIn, idrAt []int) int {
	n := 0
	for _, p := range in[idrAt[0]:idrAt[1]] {
		if t := p.payload[0] & 0x1f; t == 1 || t == 5 {
			n++
		}
	}
	return n
}

// Review lượt 2 F1 + lượt 3 R1: nguồn dùng nhiều PPS id. Ghép phải đưa đủ PPS 0 và PPS 1 cho decoder (lượt 2:
// ghép chỉ PPS cuối → 0/45 frame); cache theo id nên IDR đầu cũng nhận đủ. Tắt ghép = như trước (lượt 4 N5):
// cache 1 bản, IDR đầu chỉ có PPS 1, mất GOP đầu (30/45).
func TestDecoder_MarkerOnParamSetsMultiplePPS(t *testing.T) {
	in, idrAt, slices := multiPPSStream(t)
	on, st := decodeRTPIn(t, Config{}, in, -1)
	offFrames, off := decodeRTPIn(t, Config{DisableParamSetMerge: true}, in, -1)
	t.Logf("%d slice, %d IDR; ghép: %d frame, decode_errors=%d, merges=%d; tắt ghép: %d frame, decode_errors=%d",
		slices, len(idrAt), on, st.DecodeErrors, st.ParamSetMerges, offFrames, off.DecodeErrors)
	if wantOff := slices - firstGOPSlices(in, idrAt); on != slices || st.DecodeErrors != 0 || offFrames != wantOff {
		t.Fatalf("ghép %d frame / %d lỗi, tắt ghép %d frame: muốn %d frame / 0 lỗi, tắt ghép %d frame",
			on, st.DecodeErrors, offFrames, slices, wantOff)
	}
}

// Review lượt 3 (R1): mất gói ngay sau các AU SPS, PPS 0, PPS 1 (đã ghép, chưa tới decoder) và trước IDR 2. Bản
// lượt 2 xoá phần giữ khi mất gói, IDR 2 chỉ được ghép SPS + PPS 1 (cache 1 bản): ghép 15/45 frame, tắt 30/45.
// Tắt ghép = như trước (lượt 4 N5): mất GOP đầu; PPS 0 trước IDR 2 đã tới decoder riêng nên GOP 2 giải mã.
func TestDecoder_MultiplePPSLossBeforeIDR(t *testing.T) {
	in, idrAt, slices := multiPPSStream(t)
	on, st := decodeRTPIn(t, Config{}, in, idrAt[1])
	offFrames, off := decodeRTPIn(t, Config{DisableParamSetMerge: true}, in, idrAt[1])
	t.Logf("mất gói trước IDR 2: ghép %d frame (decode_errors %d, wait_idr %d); tắt ghép %d frame (decode_errors %d)",
		on, st.DecodeErrors, st.WaitIDREpisodes, offFrames, off.DecodeErrors)
	if wantOff := slices - firstGOPSlices(in, idrAt); on != slices || offFrames != wantOff || st.WaitIDREpisodes != 1 {
		t.Fatalf("muốn %d frame (ghép), %d (tắt ghép), 1 đợt chờ IDR; ghép %d, tắt %d, stats=%+v",
			slices, wantOff, on, offFrames, st)
	}
}

// Trace thật từ server: đẩy từng gói của mỗi luồng H.264 qua decoder như gateway (listener bỏ gói không
// payload; capture trên interface thật không có gói trùng nhưng vẫn bỏ cho chắc).
func TestDecoder_MFTraceReplay(t *testing.T) {
	traces, strict := mfTraces()
	for _, tr := range traces {
		t.Run(filepath.Base(tr.path), func(t *testing.T) { replayMFTrace(t, tr, strict) })
	}
}

func replayMFTrace(t *testing.T, tr mfTrace, strict bool) {
	if _, err := os.Stat(tr.path); err != nil {
		if strict {
			t.Skipf("không có trace MF (%v). Trace 12-08 nằm trong data/trace/20261208083732_trace.tar.gz (tar không "+
				"nén): mkdir -p data/trace/20261208083732_trace && tar -xf data/trace/20261208083732_trace.tar.gz "+
				"-C data/trace/20261208083732_trace. MF_TRACE_PCAP chạy trace khác nhưng chỉ ghi log decode_errors", err)
		}
		t.Skipf("không có trace MF_TRACE_PCAP (%v)", err)
	}
	c, err := rtpcapture.Read([]string{tr.path}, rtpcapture.Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Lọc luồng có SPS và PPS, đủ cho trace MF (rtpcapture.H264Streams cũng nhận các luồng này nhưng sao chép gói).
	var streams []*rtpcapture.Stream
	for _, s := range c.Streams {
		if s.SPS && s.PPS {
			streams = append(streams, s)
		}
	}
	if len(streams) == 0 {
		t.Fatal("trace không có luồng H.264 (SPS/PPS)")
	}
	for _, s := range streams {
		t.Run(s.Destination, func(t *testing.T) {
			dec, err := NewDecoder(Config{})
			if err != nil {
				t.Fatalf("NewDecoder: %v", err)
			}
			defer dec.Close()

			var frames []*Frame
			packets, markers, tsChanges, slices, fromIDR := 0, 0, 0, 0, 0
			seenIDR := false
			var lastTS uint32
			for i, p := range s.RTPPackets() {
				if p.Duplicate || len(p.RTP.Payload) == 0 {
					continue
				}
				packets++
				if p.RTP.Marker {
					markers++
				}
				if i > 0 && p.RTP.Timestamp != lastTS {
					tsChanges++
				}
				lastTS = p.RTP.Timestamp
				if nt, ok := vclStart(p.RTP.Payload); ok {
					slices++
					seenIDR = seenIDR || nt == 5
					if seenIDR {
						fromIDR++
					}
				}
				frames = append(frames, pushDrain(t, dec, p.RTP.SequenceNumber, p.RTP.Timestamp, p.RTP.Marker, p.RTP.Payload)...)
			}
			st := dec.Stats()
			t.Logf("%s ssrc=%d: %d gói, marker %d, RTP timestamp đổi %d lần (gói đầu %d); %d slice, %d từ IDR đầu; "+
				"giải mã %d frame; stats: au_completed=%d idr=%d decoded=%d decode_errors=%d param_set_merges=%d corrupted_au=%d waiting_idr=%v",
				s.Destination, s.SSRC, packets, markers, tsChanges, s.RTPPackets()[0].RTP.Timestamp, slices, fromIDR,
				len(frames), st.AccessUnitsCompleted, st.IDRFrames, st.DecodedFrames, st.DecodeErrors, st.ParamSetMerges,
				st.CorruptedAccessUnits, st.WaitingForIDR)
			if want := fromIDR - 1; len(frames) < want {
				t.Errorf("giải mã %d frame, muốn >= %d (slice từ IDR đầu, trừ frame cuối chưa đóng)", len(frames), want)
			}
			if !strict {
				return
			}
			// Trace 2026-12-08: AU chỉ có SPS / PPS (marker trên gói SPS, PPS) từng cho decode_errors > 0.
			if st.DecodeErrors != 0 {
				t.Errorf("decode_errors %d, muốn 0", st.DecodeErrors)
			}
			if tr.wantMerges && st.ParamSetMerges == 0 {
				t.Errorf("param_set_merges 0: trace này có AU chỉ gồm SPS/PPS, bật ghép phải ghép")
			}
			// Tắt ghép = như trước khi có tính năng (review lượt 5 M1): cùng số frame; mỗi AU chỉ SPS/PPS lại ra
			// decoder riêng, mỗi AU một lỗi decode.
			offFrames, off := decodeTraceStream(t, s, Config{DisableParamSetMerge: true})
			t.Logf("tắt ghép: %d frame, decode_errors=%d", offFrames, off.DecodeErrors)
			if offFrames != len(frames) || off.DecodeErrors != st.ParamSetMerges {
				t.Errorf("tắt ghép %d frame / %d lỗi decode, muốn %d frame / %d (= param_set_merges khi bật)",
					offFrames, off.DecodeErrors, len(frames), st.ParamSetMerges)
			}
		})
	}
}

// decodeTraceStream giải mã một luồng trace với cfg như replayMFTrace; trả số frame và stats.
func decodeTraceStream(t *testing.T, s *rtpcapture.Stream, cfg Config) (int, Stats) {
	t.Helper()
	dec, err := NewDecoder(cfg)
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	frames := 0
	for _, p := range s.RTPPackets() {
		if p.Duplicate || len(p.RTP.Payload) == 0 {
			continue
		}
		frames += len(pushDrain(t, dec, p.RTP.SequenceNumber, p.RTP.Timestamp, p.RTP.Marker, p.RTP.Payload))
	}
	return frames, dec.Stats()
}

// encodeAnnexB encode testsrc2 bằng x264 Baseline (-threads 1, SPS/PPS trước mỗi IDR) và trả elementary
// stream Annex-B. x264Params thêm vào repeat-headers=1.
func encodeAnnexB(t *testing.T, w, h, fps, seconds int, x264Params string) []byte {
	t.Helper()
	requireFFmpeg(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	raw := filepath.Join(t.TempDir(), "raw.h264")
	params := "repeat-headers=1"
	if x264Params != "" {
		params += ":" + x264Params
	}
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=duration="+itoa(seconds)+":size="+itoa(w)+"x"+itoa(h)+":rate="+itoa(fps),
		"-threads", "1", "-c:v", "libx264", "-profile:v", "baseline", "-tune", "zerolatency",
		"-x264-params", params, "-g", itoa(fps), "-pix_fmt", "yuv420p", "-f", "h264", raw)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	data, err := os.ReadFile(raw)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Mỗi frame 4 slice, timestamp 0, không marker: chỉ slice có first_mb_in_slice = 0 mở frame mới, các
// slice sau của cùng frame không được tách thành AU riêng (tách sai sẽ ra nhiều frame hơn và lỗi decode).
func TestDecoder_MFMultiSliceNoMarker(t *testing.T) {
	data := encodeAnnexB(t, 320, 240, 15, 2, "slices=4")

	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatalf("NewDecoder: %v", err)
	}
	defer dec.Close()
	var frames []*Frame
	pictures, slices := 0, 0
	seq := uint16(100)
	payloader := &codecs.H264Payloader{} // một payloader: nó giữ SPS/PPS để ghép STAP-A với NAL sau
	for _, nal := range splitAnnexBNALUs(data) {
		if nt := nal[0] & 0x1f; nt == 1 || nt == 5 {
			slices++
			if nal[1]&0x80 != 0 { // first_mb_in_slice = 0
				pictures++
			}
		}
		for _, payload := range payloader.Payload(1200, nal) {
			frames = append(frames, pushDrain(t, dec, seq, 0, false, payload)...)
			seq++
		}
	}
	st := dec.Stats()
	t.Logf("%d frame, %d slice; giải mã %d frame; stats=%+v", pictures, slices, len(frames), st)
	if slices < 3*pictures {
		t.Fatalf("fixture: %d slice cho %d frame, muốn ~4 slice/frame", slices, pictures)
	}
	if len(frames) < pictures-1 || len(frames) > pictures || st.DecodeErrors != 0 {
		t.Fatalf("giải mã %d frame (lỗi %d), muốn %d..%d và 0 lỗi", len(frames), st.DecodeErrors, pictures-1, pictures)
	}
}

// paramSetsAndFrames tách elementary stream thành SPS, PPS và các nhóm NAL theo frame (nhóm kết thúc ở
// slice; mỗi frame một slice). SEI của x264 nằm trong nhóm IDR đầu.
func paramSetsAndFrames(t *testing.T, data []byte) (sps, pps []byte, frames [][][]byte) {
	t.Helper()
	var cur [][]byte
	for _, nal := range splitAnnexBNALUs(data) {
		switch nal[0] & 0x1f {
		case 7:
			sps = nal
		case 8:
			pps = nal
		case 1, 5:
			frames = append(frames, append(cur, nal))
			cur = nil
		default:
			cur = append(cur, nal)
		}
	}
	if sps == nil || pps == nil || len(frames) < 3 {
		t.Fatalf("fixture: sps %d byte, pps %d byte, %d frame", len(sps), len(pps), len(frames))
	}
	return sps, pps, frames
}

// pushNALs đẩy từng NAL thành một gói đơn (không marker) với cùng ts, rút frame giải mã được.
func pushNALs(t *testing.T, dec *Decoder, seq *uint16, ts uint32, nals ...[]byte) []*Frame {
	t.Helper()
	var out []*Frame
	for _, n := range nals {
		out = append(out, pushDrain(t, dec, *seq, ts, false, n)...)
		*seq++
	}
	return out
}

// checkSize: mọi frame giải mã có kích thước w x h, không lỗi giải mã — tức IDR được giải mã với đúng SPS
// của nó (SPS của luồng kia khác độ phân giải, cùng sps_id 0).
func checkSize(t *testing.T, dec *Decoder, frames []*Frame, w, h int) {
	t.Helper()
	st := dec.Stats()
	if len(frames) == 0 || st.DecodeErrors != 0 {
		t.Fatalf("muốn frame %dx%d, 0 lỗi; được %d frame, stats=%+v", w, h, len(frames), st)
	}
	for _, f := range frames {
		if f.Width != w || f.Height != h {
			t.Fatalf("frame %dx%d, muốn %dx%d (IDR giải mã bằng SPS cũ)", f.Width, f.Height, w, h)
		}
	}
}

// Review 2 #2: SPS tới đúng lúc NAL chờ vượt MaxAccessUnitSize vẫn phải vào cache, để IDR sau đó được
// ghép với SPS mới. Lỗi cũ: SPS bị bỏ trước khi ghi cache, IDR dùng SPS cũ.
func TestDecoder_PendingOverflowKeepsNewSPS(t *testing.T) {
	spsA, ppsA, a := paramSetsAndFrames(t, encodeAnnexB(t, 320, 240, 15, 1, ""))
	spsB, ppsB, b := paramSetsAndFrames(t, encodeAnnexB(t, 160, 128, 15, 1, ""))
	size := func(nals ...[]byte) int {
		n := 0
		for _, x := range nals {
			n += 4 + len(x)
		}
		return n
	}
	limit := max(size(append([][]byte{spsA, ppsA}, a[0]...)...), size(append([][]byte{spsB, ppsB}, b[0]...)...)) + 64
	sei := append([]byte{0x06, 0x05}, make([]byte, limit-10)...) // 4+len = limit-4: SPS B sau đó làm tràn

	dec, err := NewDecoder(Config{MaxAccessUnitSize: limit})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	seq := uint16(1)
	pushNALs(t, dec, &seq, 0, append([][]byte{spsA, ppsA}, a[0]...)...)
	pushNALs(t, dec, &seq, 0, sei, spsB) // AU IDR A bị bỏ (tràn), chờ IDR
	frames := pushNALs(t, dec, &seq, 0, append([][]byte{ppsB}, b[0]...)...)
	frames = append(frames, pushNALs(t, dec, &seq, 0, b[1]...)...) // slice frame sau đóng AU IDR B
	checkSize(t, dec, frames, 160, 128)
}

// Review 2 #3: NAL chờ (mang timestamp frame trước) sang AU sau phải đứng trước SPS/PPS của chính AU đó.
// Lỗi cũ: chúng được ghép ở slice đầu, sau SPS mới, nên IDR dùng SPS cũ.
func TestDecoder_CarriedPendingKeepsArrivalOrder(t *testing.T) {
	spsA, ppsA, a := paramSetsAndFrames(t, encodeAnnexB(t, 320, 240, 15, 1, ""))
	spsB, ppsB, b := paramSetsAndFrames(t, encodeAnnexB(t, 160, 128, 15, 1, ""))
	dec, err := NewDecoder(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer dec.Close()
	seq := uint16(1)
	pushNALs(t, dec, &seq, 0, append([][]byte{spsA, ppsA}, a[0]...)...)
	pushNALs(t, dec, &seq, 3000, append(a[1], spsA, ppsA)...) // SPS/PPS A gửi lại sau slice: chờ
	pushNALs(t, dec, &seq, 6000, spsB)                        // timestamp đổi: ra frame P của A; SPS/PPS A sang AU này
	frames := pushNALs(t, dec, &seq, 6000, append([][]byte{ppsB}, b[0]...)...)
	frames = append(frames, pushNALs(t, dec, &seq, 9000, b[1]...)...)
	checkSize(t, dec, frames, 160, 128)
}
