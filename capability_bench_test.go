package capnp

import (
	"context"
	"errors"
	"testing"
)

type benchStreamHook struct {
	pc       PipelineCaller
	promises []*Promise
}

func (h *benchStreamHook) Send(_ context.Context, s Send) (*Answer, ReleaseFunc) {
	p := NewPromise(s.Method, h.pc, nil)
	h.promises = append(h.promises, p)
	return p.Answer(), p.ReleaseClients
}

func (h *benchStreamHook) Recv(_ context.Context, r Recv) PipelineCaller {
	r.Reject(errors.New("unused"))
	return nil
}

func (h *benchStreamHook) Brand() Brand   { return Brand{} }
func (h *benchStreamHook) String() string { return "benchStreamHook" }
func (h *benchStreamHook) Shutdown()      {}

func BenchmarkSendStreamCall(b *testing.B) {
	const batchSize = 256
	h := &benchStreamHook{
		pc:       ErrorAnswer(Method{}, errors.New("unused")),
		promises: make([]*Promise, 0, batchSize),
	}
	c := NewClient(h)
	defer c.Release()

	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.promises = h.promises[:0]
		for j := 0; j < batchSize; j++ {
			if err := c.SendStreamCall(ctx, Send{}); err != nil {
				b.Fatalf("SendStreamCall: %v", err)
			}
		}
		for _, p := range h.promises {
			p.Fulfill(Ptr{})
		}
		if err := c.WaitStreaming(); err != nil {
			b.Fatalf("WaitStreaming: %v", err)
		}
	}
	b.StopTimer()
}
