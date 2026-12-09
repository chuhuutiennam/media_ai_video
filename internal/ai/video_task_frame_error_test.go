package ai

import (
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"media-ai-gateway/internal/pipeline"
)

// The gesture worker answers a frame it could not process (bad JPEG, bad
// MediaPipe result) with status "error" and keeps the stream open. The direct
// client must hand that result on instead of failing the whole stream.
func TestGestureTaskErrorResultKeepsStream(t *testing.T) {
	client, stream := pendingGestureClient(t)
	for id := int64(1); id <= 3; id++ {
		if err := client.Send(pendingGestureFrame(id)); err != nil {
			t.Fatal(err)
		}
		<-stream.sent
	}
	for id := int64(1); id <= 3; id++ {
		reply := pendingGestureReply(id)
		if id == 2 {
			reply.GetGesture().Status = "error"
		}
		stream.replies <- reply
		r, err := client.Recv()
		if err != nil {
			t.Fatalf("frame %d: stream failed: %v", id, err)
		}
		g := r.GestureResult
		if g == nil || g.FrameID != id || !r.IsVideoGesture() {
			t.Fatalf("frame %d: got %+v", id, r)
		}
		if want := id != 2; g.Valid() != want {
			t.Fatalf("frame %d: status=%q valid=%v, want valid=%v", id, g.Status, g.Valid(), want)
		}
	}
	if len(client.pending) != 0 {
		t.Fatalf("pending metadata left behind: %v", client.pending)
	}
}

// Only an error for a frame actually waiting for its reply is part of the
// contract; anything else still ends the stream.
func TestGestureTaskErrorResultMustMatchPendingFrame(t *testing.T) {
	for _, tc := range []struct {
		name          string
		frame, rtpOff int64
		status        string
	}{
		{"unknown frame", 7, 0, "error"},
		{"wrong rtp timestamp", 1, 1, "error"},
		{"other status", 1, 0, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, stream := pendingGestureClient(t)
			if err := client.Send(pendingGestureFrame(1)); err != nil {
				t.Fatal(err)
			}
			<-stream.sent
			reply := pendingGestureReply(tc.frame)
			reply.GetGesture().Status = tc.status
			reply.GetGesture().RtpTimestamp += uint32(tc.rtpOff)
			stream.replies <- reply
			if r, err := client.Recv(); err == nil {
				t.Fatalf("accepted out-of-contract result %+v", r.GestureResult)
			}
		})
	}
}

// A gesture worker that keeps failing frames sends error results, then aborts
// with a retriable code once over its own limit. An error result is not proof
// the reopened stream works, so it must not give max_retry back: the stream
// still stops as retries_exhausted instead of reopening for the whole call.
func TestVideoReconnect_GestureErrorResultsDoNotResetRetries(t *testing.T) {
	logs := observeLogs(t)
	d := newFakeReconnectDialer()
	m, _, _ := openTestVideoStream(t, Config{MaxRetries: 1}, d)
	errorResult := pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: &pipeline.GestureFrameResult{
		MediaEpoch: "media", RecognizerEpoch: "task", ResponseID: "task/x", FrameID: 1, OriginalWidth: 4, OriginalHeight: 4, Status: "error"}}
	for incident := 0; incident < 2; incident++ {
		c := d.next(t)
		c.events <- fakeRecvEvent{r: errorResult}
		c.fail(codes.Internal)
	}
	if !waitUntil(2*time.Second, func() bool { return m.Count() == 0 }) {
		t.Fatalf("stream kept reopening on error results: dials=%d active=%d", d.dialCount(), m.Count())
	}
	if got := stopReasons(logs); len(got) != 1 || got[0] != videoStopRetriesExhausted || d.dialCount() != 2 {
		t.Fatalf("reasons=%v dials=%d, want [%s] after 2 dials", got, d.dialCount(), videoStopRetriesExhausted)
	}
}

// runRecv must not pass a gesture error result to the coordinator (it would
// reach result sinks); it counts it as a result error and keeps the stream.
func TestVideoRecvDropsGestureErrorResult(t *testing.T) {
	d := newFakeReconnectDialer()
	m, out, _ := openTestVideoStream(t, Config{MaxRetries: 1}, d)
	c := d.next(t)
	gesture := func(id int64, status string) pipeline.RecognitionResult {
		return pipeline.RecognitionResult{Kind: "video_gesture", GestureResult: &pipeline.GestureFrameResult{
			MediaEpoch: "media", RecognizerEpoch: "task", ResponseID: "task/x", FrameID: id,
			OriginalWidth: 4, OriginalHeight: 4, Status: status}}
	}
	c.events <- fakeRecvEvent{r: gesture(1, "error")}
	c.events <- fakeRecvEvent{r: gesture(2, "ok")}
	select {
	case r := <-out:
		if r.GestureResult == nil || r.GestureResult.FrameID != 2 || !r.GestureResult.Valid() {
			t.Fatalf("forwarded %+v, want only the ok result of frame 2", r.GestureResult)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ok result not forwarded")
	}
	select {
	case r := <-out:
		t.Fatalf("unexpected extra result %+v", r.GestureResult)
	case <-time.After(50 * time.Millisecond):
	}
	if st := m.Stats(); st.ResultErrors != 1 || st.ResultsReceived != 2 || m.Count() != 1 {
		t.Fatalf("stats=%+v active=%d, want 1 result error out of 2 and the stream still open", st, m.Count())
	}
}
