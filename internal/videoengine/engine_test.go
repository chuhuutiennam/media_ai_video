package videoengine

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	pb "media-ai-gateway/internal/ai/proto"
)

// A worker answers a frame it could not process with status "error" and keeps
// the stream open (mediapipe segmenter.py, gesture server.py). The engine must
// drop that one result instead of failing the task for the rest of the call.
func TestWorkerFrameErrors(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit       int      // Config.MaxConsecutiveFrameErrors
		script      []string // worker reply per frame, in arrival order
		wantFrames  []int64  // frame ids forwarded to RTPGW as results, in order
		wantFailed  bool     // task_status failed and Process ends Unavailable
		wantHandled int32    // frames the worker answered before the task ended
		wantErrors  uint64   // video_engine_worker_frame_errors_total
	}{
		{"isolated error frame is skipped", 10, []string{"ok", "error", "ok"}, []int64{1, 3}, false, 3, 1},
		{"ok result resets consecutive errors", 1, []string{"error", "ok", "error", "ok"}, []int64{2, 4}, false, 4, 2},
		{"errors beyond limit fail the task", 2, []string{"error", "error", "error", "ok"}, nil, true, 3, 3},
		{"limit zero fails on first error", 0, []string{"error", "ok"}, nil, true, 1, 1},
		{"error result for another frame fails", 10, []string{"ok", "error-other-frame", "ok"}, []int64{1}, true, 2, 0},
		{"error result for another rtp timestamp fails", 10, []string{"ok", "error-other-rtp", "ok"}, []int64{1}, true, 2, 0},
		{"out-of-contract status fails", 10, []string{"ok", "no-status", "ok"}, []int64{1}, true, 2, 0},
	} {
		for _, service := range []string{"segmentation", "gesture_recognition"} {
			t.Run(service+"/"+tc.name, func(t *testing.T) {
				e, out := runTask(t, service, tc.limit, tc.script)

				var frames []int64
				for i, r := range out.results {
					id, st := resultFrame(r)
					if st != "ok" || r.AiService != service || r.Seq != uint64(i+1) {
						t.Errorf("result %d: want ok %s result with seq %d, got %+v", i, service, i+1, r)
						continue
					}
					frames = append(frames, id)
				}
				if !equalIDs(frames, tc.wantFrames) {
					t.Errorf("forwarded frames = %v, want %v", frames, tc.wantFrames)
				}
				if out.handled != tc.wantHandled {
					t.Errorf("worker answered %d frames, want %d", out.handled, tc.wantHandled)
				}
				if len(out.statuses) != 1 || out.statuses[0].AiService != service {
					t.Fatalf("task statuses = %+v, want one %s status", out.statuses, service)
				}
				if failed := out.statuses[0].Status == "failed"; failed != tc.wantFailed {
					t.Errorf("task status = %+v, want failed=%v", out.statuses[0], tc.wantFailed)
				}
				if tc.wantFailed && status.Code(out.endErr) != codes.Unavailable {
					t.Errorf("Process ended with %v, want Unavailable", out.endErr)
				}
				if !tc.wantFailed && out.endErr != nil {
					t.Errorf("Process ended with %v, want clean EOF", out.endErr)
				}
				if got, ok := metricValue(e, "video_engine_worker_frame_errors_total"); !ok || got != tc.wantErrors {
					t.Errorf("video_engine_worker_frame_errors_total = %d (present=%v), want %d", got, ok, tc.wantErrors)
				}
			})
		}
	}
}

// A mask with status "ok" but no usable RLE (empty, or not summing to width × height) is a frame error like
// status "error": dropped and counted, under the same consecutive limit. Before 2026-12-08 the engine forwarded
// it and RTPGW's source client failed the whole source stream ("invalid mask RLE"), gesture included.
func TestSegmentationInvalidRLEIsFrameError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit       int
		script      []string
		wantFrames  []int64
		wantFailed  bool
		wantHandled int32
	}{
		{"invalid rle frames are skipped", 10, []string{"ok", "ok-empty-rle", "ok-bad-rle-sum", "ok"}, []int64{1, 4}, false, 4},
		{"invalid rle beyond limit fails the task", 1, []string{"ok-empty-rle", "ok-bad-rle-sum", "ok"}, nil, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, out := runTask(t, "segmentation", tc.limit, tc.script)
			var frames []int64
			for _, r := range out.results {
				id, _ := resultFrame(r)
				frames = append(frames, id)
			}
			if !equalIDs(frames, tc.wantFrames) || out.handled != tc.wantHandled {
				t.Errorf("forwarded %v after %d worker replies, want %v after %d", frames, out.handled, tc.wantFrames, tc.wantHandled)
			}
			if len(out.statuses) != 1 || (out.statuses[0].Status == "failed") != tc.wantFailed {
				t.Errorf("task statuses = %+v, want failed=%v", out.statuses, tc.wantFailed)
			}
			if got, _ := metricValue(e, "video_engine_worker_frame_errors_total"); got != 2 {
				t.Errorf("video_engine_worker_frame_errors_total = %d, want 2", got)
			}
			// The failed task says why: the worker gave no error text, so the last cause is named.
			if tc.wantFailed && len(out.statuses) == 1 && out.statuses[0].ErrorMessage !=
				"invalid worker mask: 2 consecutive frame errors, last: invalid mask RLE" {
				t.Errorf("task error %q, want the consecutive count and last cause", out.statuses[0].ErrorMessage)
			}
		})
	}
}

// Each kind of frame error is logged once per task: a later, different cause (invalid RLE after a status
// "error") must not hide behind the first log line and only show as video_engine_worker_frame_errors_total.
func TestFrameErrorLoggedOncePerCause(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	runTask(t, "segmentation", 10, []string{"error", "ok-empty-rle", "error", "ok-bad-rle-sum", "ok"})
	out := buf.String()
	for cause, want := range map[string]int{"result dropped (status error)": 1, "result dropped (invalid mask RLE)": 1} {
		if got := strings.Count(out, cause); got != want {
			t.Errorf("%q logged %d times, want %d:\n%s", cause, got, want, out)
		}
	}
	if !strings.Contains(out, `"JPEG decode failed or dimensions do not match config"`) {
		t.Errorf("status error log lost the worker's error text:\n%s", out)
	}
}

// A gesture error result is dropped only when every source identity field
// matches the frame just sent; any mismatch, and an ok result with more hands
// than the profile allows, still fails the task at once.
func TestGestureWorkerResultMustMatchFrame(t *testing.T) {
	for _, variant := range []string{"error-other-epoch", "error-other-ext-rtp", "error-other-time", "error-other-size", "ok-too-many-hands"} {
		t.Run(variant, func(t *testing.T) {
			e, out := runTask(t, "gesture_recognition", 10, []string{"ok", variant, "ok"})
			var frames []int64
			for _, r := range out.results {
				id, _ := resultFrame(r)
				frames = append(frames, id)
			}
			if !equalIDs(frames, []int64{1}) || out.handled != 2 {
				t.Errorf("forwarded %v after %d worker replies, want [1] after 2", frames, out.handled)
			}
			if len(out.statuses) != 1 || out.statuses[0].Status != "failed" || status.Code(out.endErr) != codes.Unavailable {
				t.Errorf("statuses=%+v end=%v, want the gesture task failed and Unavailable", out.statuses, out.endErr)
			}
			if got, _ := metricValue(e, "video_engine_worker_frame_errors_total"); got != 0 {
				t.Errorf("video_engine_worker_frame_errors_total = %d, want 0", got)
			}
		})
	}
}

func resultFrame(r *pb.VideoResponse) (int64, string) {
	if m := r.GetMask(); m != nil {
		return m.FrameId, m.Status
	}
	if g := r.GetGesture(); g != nil {
		return g.FrameId, g.Status
	}
	return 0, ""
}

func TestNewRejectsNegativeFrameErrorLimit(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConsecutiveFrameErrors = -1
	if e, err := New(cfg); err == nil {
		e.Close()
		t.Fatal("negative MaxConsecutiveFrameErrors accepted")
	}
}

type taskRun struct {
	results  []*pb.VideoResponse
	statuses []*pb.VideoTaskStatus
	endErr   error // nil when Process ended with io.EOF
	handled  int32
}

// runTask opens a source with one task of the given service and sends one frame
// per script entry through a real Engine to a scripted worker, waiting for each
// worker reply before sending the next frame so the engine's latest-frame queue
// never drops input.
func runTask(t *testing.T, service string, limit int, script []string) (*Engine, taskRun) {
	t.Helper()
	worker := &scriptedWorker{service: service, script: script, replied: make(chan struct{}, len(script))}
	backend := newMemListener()
	bserver := grpc.NewServer()
	bserver.RegisterService(&grpc.ServiceDesc{ServiceName: "video.VideoStream", HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{{StreamName: "Segment", Handler: worker.segment, ClientStreams: true, ServerStreams: true}}}, struct{}{})
	go bserver.Serve(backend)

	cfg := DefaultConfig()
	cfg.SegmentationTarget, cfg.GestureTarget = "passthrough:///worker", "passthrough:///worker"
	cfg.MaxConsecutiveFrameErrors = limit
	cfg.TaskTimeout, cfg.MaxFrameAge = 3*time.Second, 3*time.Second
	cfg.WorkerDialOptions = []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return backend.dial(ctx) })}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	front := newMemListener()
	server := grpc.NewServer()
	e.Register(server)
	go server.Serve(front)
	conn, err := grpc.NewClient("passthrough:///engine", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return front.dial(ctx) }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
		e.Close()
		bserver.Stop()
		front.Close()
		backend.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := conn.NewStream(ctx, &grpc.StreamDesc{StreamName: "Process", ClientStreams: true, ServerStreams: true}, "/video.VideoAIService/Process")
	if err != nil {
		t.Fatal(err)
	}
	open := &pb.SourceOpen{SessionId: "call-tcore", StreamId: "call-tcore", MediaEpoch: "media-1", SelectedService: "change_background",
		InputFps: 15, InputMaxDimension: 32}
	if service == "segmentation" {
		open.Segmentation = &pb.VideoConfig{AiService: "segmentation", InputFormat: "jpeg", MediaEpoch: "media-1",
			SelectedService: "change_background", EffectType: "bg_replace", InferenceWidth: 4, InferenceHeight: 4, InferenceFps: 5}
	} else {
		open.Gesture = &pb.VideoConfig{AiService: "gesture_recognition", InputFormat: "jpeg", MediaEpoch: "media-1",
			SelectedService: "change_background", InferenceWidth: 32, InferenceFps: 5, MaxHands: 2}
	}
	if err := stream.SendMsg(&pb.SourceRequest{Payload: &pb.SourceRequest_Open{Open: open}}); err != nil {
		t.Fatal(err)
	}

	var out taskRun
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var r pb.SourceResponse
			if err := stream.RecvMsg(&r); err != nil {
				if err != io.EOF {
					out.endErr = err
				}
				return
			}
			switch p := r.Payload.(type) {
			case *pb.SourceResponse_Result:
				out.results = append(out.results, p.Result)
			case *pb.SourceResponse_TaskStatus:
				out.statuses = append(out.statuses, p.TaskStatus)
			}
		}
	}()

	jpegBytes := testJPEG(t)
send:
	for i := range script {
		id := int64(i + 1)
		frame := &pb.VideoFrame{FrameId: id, RtpTimestamp: id * 9000, ExtendedRtpTimestamp: uint64(id * 9000), TimestampMs: id * 200,
			OriginalWidth: 8, OriginalHeight: 4, Width: 8, Height: 4, Encoding: "jpeg", ImageData: jpegBytes}
		if err := stream.SendMsg(&pb.SourceRequest{Payload: &pb.SourceRequest_Frame{Frame: frame}}); err != nil {
			break
		}
		select {
		case <-worker.replied:
		case <-done: // the source ended, e.g. its only task failed
			break send
		case <-ctx.Done():
			t.Fatalf("worker never answered frame %d", id)
		}
	}
	_ = stream.SendMsg(&pb.SourceRequest{Payload: &pb.SourceRequest_Close{Close: true}})
	_ = stream.CloseSend()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("Process did not end")
	}
	out.handled = worker.handled.Load()
	return e, out
}

// scriptedWorker mirrors the workers' Segment replies: every frame gets exactly
// one VideoResponse with the frame's ids echoed. For segmentation (mediapipe
// segmenter.py) an error result carries status/error_message and an empty
// mask; for gesture (gesture server.py) status "error" and no hands.
type scriptedWorker struct {
	service string
	script  []string
	handled atomic.Int32
	replied chan struct{}
}

func (w *scriptedWorker) segment(_ any, s grpc.ServerStream) error {
	var first pb.VideoRequest
	if err := s.RecvMsg(&first); err != nil {
		return err
	}
	if w.service == "gesture_recognition" {
		return w.gesture(first.GetConfig(), s)
	}
	for i := 0; ; i++ {
		var req pb.VideoRequest
		if err := s.RecvMsg(&req); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		f := req.GetFrame()
		if f == nil {
			return nil // EOS
		}
		if i >= len(w.script) {
			return status.Error(codes.Internal, "frame beyond test script")
		}
		m := &pb.VideoMask{FrameId: f.FrameId, RtpTimestamp: f.RtpTimestamp, LatencyMs: 1}
		switch w.script[i] {
		case "ok":
			m.MaskWidth, m.MaskHeight, m.RleCounts, m.Status = int32(f.Width), int32(f.Height), []uint32{0, f.Width * f.Height}, "ok"
		case "error":
			m.Status, m.ErrorMessage = "error", "JPEG decode failed or dimensions do not match config"
		case "error-other-frame":
			m.FrameId++
			m.Status, m.ErrorMessage = "error", "JPEG decode failed or dimensions do not match config"
		case "error-other-rtp":
			m.RtpTimestamp++
			m.Status, m.ErrorMessage = "error", "JPEG decode failed or dimensions do not match config"
		case "ok-empty-rle": // status ok, right size, no rle_counts
			m.MaskWidth, m.MaskHeight, m.Status = int32(f.Width), int32(f.Height), "ok"
		case "ok-bad-rle-sum": // status ok, right size, rle_counts not summing to width × height
			m.MaskWidth, m.MaskHeight, m.RleCounts, m.Status = int32(f.Width), int32(f.Height), []uint32{1}, "ok"
		case "no-status": // broken worker: frame echoed, status left at the proto default
		}
		// Count before sending: once the engine has the reply it may end the source
		// before this goroutine runs again.
		w.handled.Add(1)
		if err := s.SendMsg(&pb.VideoResponse{SessionId: req.SessionId, StreamId: req.StreamId, IsFinal: true,
			Result: &pb.VideoResponse_Mask{Mask: m}}); err != nil {
			return err
		}
		w.replied <- struct{}{}
	}
}

func (w *scriptedWorker) gesture(cfg *pb.VideoConfig, s grpc.ServerStream) error {
	for i := 0; ; i++ {
		var req pb.VideoRequest
		if err := s.RecvMsg(&req); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		f := req.GetFrame()
		if f == nil {
			return nil // EOS
		}
		if i >= len(w.script) {
			return status.Error(codes.Internal, "frame beyond test script")
		}
		seq := uint64(i + 1)
		g := &pb.GestureResult{MediaEpoch: cfg.GetMediaEpoch(), RecognizerEpoch: "recognizer-1", ResponseId: "recognizer-1/" + strconv.FormatUint(seq, 10),
			FrameId: f.FrameId, RtpTimestamp: uint32(f.RtpTimestamp), ExtendedRtpTimestamp: f.ExtendedRtpTimestamp, TimestampMs: f.TimestampMs,
			OriginalWidth: uint32(f.OriginalWidth), OriginalHeight: uint32(f.OriginalHeight)}
		switch w.script[i] {
		case "ok":
			g.Status = "ok"
		case "error":
			g.Status = "error"
		case "error-other-frame":
			g.FrameId++
			g.Status = "error"
		case "error-other-rtp":
			g.RtpTimestamp++
			g.Status = "error"
		case "error-other-epoch":
			g.MediaEpoch += "-old"
			g.Status = "error"
		case "error-other-ext-rtp":
			g.ExtendedRtpTimestamp++
			g.Status = "error"
		case "error-other-time":
			g.TimestampMs++
			g.Status = "error"
		case "error-other-size":
			g.OriginalHeight++
			g.Status = "error"
		case "ok-too-many-hands": // more hands than the profile's MaxHands (2)
			g.Status = "ok"
			g.Hands = []*pb.Hand{{TrackId: 1}, {TrackId: 2}, {TrackId: 3}}
		case "no-status": // broken worker: frame echoed, status left at the proto default
		}
		w.handled.Add(1) // before sending; see segment
		if err := s.SendMsg(&pb.VideoResponse{SessionId: req.SessionId, StreamId: req.StreamId, AiService: "gesture_recognition", Seq: seq,
			Result: &pb.VideoResponse_Gesture{Gesture: g}}); err != nil {
			return err
		}
		w.replied <- struct{}{}
	}
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 8, 4)), nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func metricValue(e *Engine, name string) (uint64, bool) {
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if v, ok := strings.CutPrefix(line, name+" "); ok {
			n, err := strconv.ParseUint(v, 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

func equalIDs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// memListener serves gRPC over net.Pipe so the test needs no vendored bufconn
// and no permission to bind localhost ports (same approach as internal/ai tests).
type memListener struct {
	incoming chan net.Conn
	done     chan struct{}
	once     sync.Once
}

func newMemListener() *memListener {
	return &memListener{incoming: make(chan net.Conn), done: make(chan struct{})}
}

func (l *memListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.incoming:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *memListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *memListener) Addr() net.Addr { return memAddr("videoengine-test") }

func (l *memListener) dial(ctx context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.incoming <- server:
		return client, nil
	case <-ctx.Done():
		client.Close()
		server.Close()
		return nil, ctx.Err()
	case <-l.done:
		client.Close()
		server.Close()
		return nil, net.ErrClosed
	}
}

type memAddr string

func (a memAddr) Network() string { return "memory" }
func (a memAddr) String() string  { return string(a) }
