package controlplane

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"media-ai-gateway/internal/result"
	"media-ai-gateway/internal/session"
)

type delayedAnswerStarter struct {
	fakeStarter
	calls            atomic.Int32
	failAt           int32
	entered, release chan struct{}
}

func (f *delayedAnswerStarter) Start(*session.Session) (*result.HTTPCallbackSink, error) {
	if f.calls.Add(1) == f.failAt {
		close(f.entered)
		<-f.release
		return nil, errors.New("old session setup failed after cancellation")
	}
	return nil, nil
}

// Keep the old ANSWER in Start until DELETE and the replacement ANSWER finish.
// Its rollback must never cancel either leg of the replacement call.
func TestAnswerRollbackDoesNotCloseReusedSessionID(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int32
	}{{"tcore_start", 1}, {"taccess_start", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &delayedAnswerStarter{failAt: tc.failAt, entered: make(chan struct{}), release: make(chan struct{})}
			resume := sync.OnceFunc(func() { close(f.release) })
			defer resume()
			s := newTestServer(t, f)
			t.Cleanup(func() {
				s.sessionMgr.Close(testCallID + "-tcore")
				s.sessionMgr.Close(testCallID + "-taccess")
			})
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- postJSON(t, s, notifyPath(testCallID), validAnswerReq()) }()
			select {
			case <-f.entered:
			case <-time.After(time.Second):
				t.Fatal("old ANSWER did not reach Start")
			}
			assertStatus(t, deletePath(t, s, sessionPath(testCallID)), http.StatusNoContent)
			assertStatus(t, postJSON(t, s, notifyPath(testCallID), validAnswerReq()), http.StatusCreated)
			var replacements []*session.Session
			for _, leg := range []string{"-tcore", "-taccess"} {
				cur, ok := s.sessionMgr.Get(testCallID + leg)
				if !ok {
					t.Fatalf("replacement %s missing", leg)
				}
				replacements = append(replacements, cur)
			}
			resume()
			select {
			case response := <-done:
				assertStatus(t, response, http.StatusBadGateway)
			case <-time.After(time.Second):
				t.Fatal("old ANSWER did not complete rollback")
			}
			for _, cur := range replacements {
				got, ok := s.sessionMgr.Get(cur.ID)
				if !ok || got != cur || cur.Ctx.Err() != nil {
					t.Fatalf("old rollback closed replacement %s", cur.ID)
				}
			}
		})
	}
}
