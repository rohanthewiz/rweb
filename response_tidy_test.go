package rweb

// R-08 item 5: writeResponse stops once the head could not be written, and
// sendSSE reports only the error that ended its stream.

import (
	"errors"
	"io"
	"testing"
	"time"
)

// failWriter fails every write, as a connection whose client has gone does.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

// failOnceWriter fails its first write and takes every later one.
type failOnceWriter struct{ failed bool }

func (w *failOnceWriter) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("client gone")
	}
	return len(p), nil
}

// A head that could not be written ends the response there: an event
// stream is not started (its cleanup runs, undoing a hub registration) and a
// pending body stream is released unread. writeResponse used to carry on
// into sendSSE and the body writers, relying on the closed conn to make them
// fail; with no conn (here) the stream waited on its channel for good.
func TestWriteResponseStopsWhenTheHeadFails(t *testing.T) {
	s := NewServer()

	ctx := s.newContext()
	ctx.request.method = "GET"
	cleaned := make(chan struct{})
	ctx.sseEventsChan = make(chan any) // never sent on, never closed
	ctx.sseCleanup = func() { close(cleaned) }
	done := make(chan struct{})
	go func() { s.writeResponse(ctx, failWriter{}); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("writeResponse went on to stream events after the head failed")
	}
	select {
	case <-cleaned:
	default:
		t.Error("the event stream's cleanup did not run")
	}

	ctx = s.newContext()
	ctx.request.method = "GET"
	pr, pw := io.Pipe()
	if err := Stream(ctx, pr, 5); err != nil {
		t.Fatal(err)
	}
	s.writeResponse(ctx, failWriter{})
	// A released stream fails its producer's write at once; one still
	// pending would block it, so the write is given a moment, not forever.
	werr := make(chan error, 1)
	go func() { _, err := pw.Write([]byte("hello")); werr <- err }()
	select {
	case err := <-werr:
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the pending stream's producer got %v, want io.ErrClosedPipe (released)", err)
		}
	case <-time.After(2 * time.Second):
		_ = pr.Close() // let the producer go
		t.Error("the pending stream was not released after the head failed")
	}
}

// A connected event that could not be written is logged and the stream
// carries on; it is not the error the stream ends with. A stream ended by its
// channel closing, or by SSEClose, used to return it, so the server logged
// "SSE stream ended on a write error" for a stream that ended normally.
func TestSSEConnectEventErrorDoesNotEndTheStream(t *testing.T) {
	s := NewServer(ServerOptions{SSECfg: SSECfg{SendConnectedEvent: true}})
	for _, end := range []string{"channel closed", "SSEClose"} {
		ctx := s.newContext()
		ch := make(chan any, 1)
		if end == "SSEClose" {
			ch <- SSEClose
		} else {
			close(ch)
		}
		ctx.sseEventsChan = ch
		if err := s.sendSSE(ctx, &failOnceWriter{}); err != nil {
			t.Errorf("%s: sendSSE = %v, want nil", end, err)
		}
	}
}
