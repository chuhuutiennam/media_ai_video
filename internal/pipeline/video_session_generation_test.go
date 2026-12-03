package pipeline

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Hold the worker until both cleanup and ID reuse are complete. This models a
// busy shard without relying on sleeps to make the old packet miss its owner.
func TestVideoWorkerPoolDropsJobsFromPreviousSessionGeneration(t *testing.T) {
	wp := NewVideoWorkerPool(VideoWorkerPoolConfig{Workers: 1, QueueSize: 8})
	oldCtx, oldCancel := context.WithCancel(t.Context())
	defer oldCancel()
	cfg := VideoSessionConfig{SessionID: "reused-tcore", Generation: 1}
	if err := wp.RegisterSession(oldCtx, cfg, make(chan VideoFrame, 1)); err != nil {
		t.Fatal(err)
	}
	oldJob := VideoJob{SessionID: cfg.SessionID, Generation: cfg.Generation,
		Packet: MediaPacket{Sequence: 100, Timestamp: 90000, Marker: true, Payload: []byte{0x09, 0xf0}}}
	if err := wp.Submit(oldCtx, oldJob); err != nil {
		t.Fatal(err)
	}
	oldCancel()
	if !wp.UnregisterSession(cfg.SessionID) {
		t.Fatal("old pipeline missing")
	}
	cfg.Generation = 2
	if err := wp.RegisterSession(t.Context(), cfg, make(chan VideoFrame, 1)); err != nil {
		t.Fatal(err)
	}
	defer wp.UnregisterSession(cfg.SessionID)
	current := wp.pipelines[cfg.SessionID]

	// A producer resuming after cleanup must retain its original generation.
	// Even if it uses a live context, it cannot inject packets into the new call.
	for _, generation := range []uint64{1, 0, cfg.Generation} {
		job := oldJob
		job.Generation = generation
		if err := wp.Submit(t.Context(), job); err != nil {
			t.Fatal(err)
		}
	}
	workerCtx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { wp.Run(workerCtx); close(done) }()
	defer func() { stop(); <-done }()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		st := wp.Stats()
		if st.Processed+st.Dropped == 4 {
			if st.Processed != 1 || st.Dropped != 3 || current.packetsIn.Load() != 1 {
				t.Fatalf("old packets reached new pipeline: processed=%d dropped=%d packets=%d",
					st.Processed, st.Dropped, current.packetsIn.Load())
			}
			return
		}
		select {
		case <-timeout.C:
			t.Fatalf("worker did not drain queue: %+v", st)
		case <-tick.C:
		}
	}
}

func TestVideoWorkerPoolRejectsMissingGeneration(t *testing.T) {
	wp := NewVideoWorkerPool(DefaultVideoWorkerPoolConfig())
	if err := wp.RegisterSession(t.Context(), VideoSessionConfig{SessionID: "missing-generation"}, make(chan VideoFrame, 1)); err == nil {
		t.Fatal("registered a session without an instance identity")
	}
}

func TestVideoWorkerPoolCancelledSubmitDoesNotQueue(t *testing.T) {
	wp := NewVideoWorkerPool(VideoWorkerPoolConfig{Workers: 1, QueueSize: 8})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := wp.Submit(ctx, VideoJob{SessionID: "closed", Generation: 1}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Submit = %v, want context.Canceled", err)
	}
	if wp.QueueLen() != 0 || wp.Stats().Dropped != 1 {
		t.Fatalf("cancelled packet was queued: queue=%d stats=%+v", wp.QueueLen(), wp.Stats())
	}
}
