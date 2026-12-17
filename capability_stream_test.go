package capnp

import (
	"context"
	"errors"
	"sync"
	"testing"
)

type manualStreamHook struct {
	mu       sync.Mutex
	promises []*Promise
}

func (h *manualStreamHook) Send(_ context.Context, s Send) (*Answer, ReleaseFunc) {
	p := NewPromise(s.Method, ErrorAnswer(s.Method, errors.New("unused")), nil)
	h.mu.Lock()
	h.promises = append(h.promises, p)
	h.mu.Unlock()
	return p.Answer(), p.ReleaseClients
}

func (h *manualStreamHook) Recv(_ context.Context, r Recv) PipelineCaller {
	r.Reject(errors.New("unused"))
	return nil
}

func (h *manualStreamHook) Brand() Brand { return Brand{} }
func (h *manualStreamHook) String() string { return "manualStreamHook" }
func (h *manualStreamHook) Shutdown()      {}

func TestSendStreamCallCompletesInAndOutOfOrder(t *testing.T) {
	t.Parallel()

	t.Run("in order", func(t *testing.T) {
		h := &manualStreamHook{}
		c := NewClient(h)
		defer c.Release()

		ctx := context.Background()
		for range 4 {
			if err := c.SendStreamCall(ctx, Send{}); err != nil {
				t.Fatalf("SendStreamCall: %v", err)
			}
		}
		for _, p := range h.promises {
			p.Fulfill(Ptr{})
		}
		if err := c.WaitStreaming(); err != nil {
			t.Fatalf("WaitStreaming: %v", err)
		}
	})

	t.Run("out of order preserves wait and first error", func(t *testing.T) {
		h := &manualStreamHook{}
		c := NewClient(h)
		defer c.Release()

		ctx := context.Background()
		for range 2 {
			if err := c.SendStreamCall(ctx, Send{}); err != nil {
				t.Fatalf("SendStreamCall: %v", err)
			}
		}
		wantErr := errors.New("first failed")
		h.promises[1].Fulfill(Ptr{})
		done := make(chan error, 1)
		go func() { done <- c.WaitStreaming() }()

		h.promises[0].Reject(wantErr)
		if err := <-done; !errors.Is(err, wantErr) {
			t.Fatalf("WaitStreaming = %v; want %v", err, wantErr)
		}
	})
}
