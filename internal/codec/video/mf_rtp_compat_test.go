package video

// Tái hiện đầu vào MF thật (trace server 2026-12-03, data/trace/ingress-20261203-152510-0001.pcap):
// MF gửi RTP H.264 với timestamp luôn 0 và không bật marker ở gói nào (FU-A, mỗi frame một slice,
// SPS/PPS trước mỗi IDR). h264_rtp_parser.cpp chỉ đóng access unit khi có marker hoặc timestamp đổi,
// nên với luồng này không AU nào được giải mã. Các test ghi hành vi mong muốn: mỗi frame vẫn được
// giải mã; frame cuối chưa có frame sau để đóng thì được phép thiếu.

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

// mfTracePath: trace thật, không nằm trong repo. MF_TRACE_PCAP ghi đè đường dẫn mặc định.
func mfTracePath() string {
	if p := os.Getenv("MF_TRACE_PCAP"); p != "" {
		return p
	}
	return filepath.Join("..", "..", "..", "data", "trace", "ingress-20261203-152510-0001.pcap")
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

// Trace thật từ server: đẩy từng gói của mỗi luồng H.264 qua decoder như gateway (listener bỏ gói không
// payload; capture trên interface thật không có gói trùng nhưng vẫn bỏ cho chắc).
func TestDecoder_MFTraceReplay(t *testing.T) {
	path := mfTracePath()
	if _, err := os.Stat(path); err != nil {
		t.Skipf("không có trace MF (%v); đặt MF_TRACE_PCAP", err)
	}
	c, err := rtpcapture.Read([]string{path}, rtpcapture.Options{})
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
				"giải mã %d frame; stats: au_completed=%d idr=%d decoded=%d decode_errors=%d corrupted_au=%d waiting_idr=%v",
				s.Destination, s.SSRC, packets, markers, tsChanges, s.RTPPackets()[0].RTP.Timestamp, slices, fromIDR,
				len(frames), st.AccessUnitsCompleted, st.IDRFrames, st.DecodedFrames, st.DecodeErrors, st.CorruptedAccessUnits, st.WaitingForIDR)
			if want := fromIDR - 1; len(frames) < want {
				t.Errorf("giải mã %d frame, muốn >= %d (slice từ IDR đầu, trừ frame cuối chưa đóng)", len(frames), want)
			}
		})
	}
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
