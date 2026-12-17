package rpc

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"capnproto.org/go/capnp/v3/exp/spsc"
	"capnproto.org/go/capnp/v3/rpc/transport"
)

type spyWriteGroup struct {
	transport.Transport
	begins   atomic.Int32
	ends     atomic.Int32
	flushErr error
}

func (g *spyWriteGroup) BeginGroup() { g.begins.Add(1) }
func (g *spyWriteGroup) EndGroup() error {
	g.ends.Add(1)
	return g.flushErr
}

func TestSendGroupCoalescesQueuedMessagesAndPropagatesFlushError(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		q := spsc.New[asyncSend]()
		conn := Conn{sendRx: &q.Rx}
		var sends, releases, callbacks atomic.Int32
		makeItem := func() asyncSend {
			return asyncSend{
				ctx:     context.Background(),
				send:    func() error { sends.Add(1); return nil },
				release: func() { releases.Add(1) },
				onSent: func(out sendOutcome) {
					if out.err != nil || out.disposition != sendSucceeded {
						t.Errorf("unexpected outcome: %+v", out)
					}
					callbacks.Add(1)
				},
			}
		}
		q.Tx.Send(makeItem())
		var group spyWriteGroup
		if err := conn.sendGroup(&group, makeItem(), makeItem()); err != nil {
			t.Fatalf("sendGroup error: %v", err)
		}
		if group.begins.Load() != 1 || group.ends.Load() != 1 {
			t.Fatalf("groups = (%d, %d); want (1, 1)", group.begins.Load(), group.ends.Load())
		}
		if sends.Load() != 3 || releases.Load() != 3 || callbacks.Load() != 3 {
			t.Fatalf("counts = (%d, %d, %d); want (3, 3, 3)", sends.Load(), releases.Load(), callbacks.Load())
		}
	})

	t.Run("flush error", func(t *testing.T) {
		q := spsc.New[asyncSend]()
		conn := Conn{sendRx: &q.Rx}
		wantErr := errors.New("flush failed")
		var callbacks atomic.Int32
		makeItem := func() asyncSend {
			return asyncSend{
				ctx:     context.Background(),
				send:    func() error { return nil },
				release: func() {},
				onSent: func(out sendOutcome) {
					if !errors.Is(out.err, wantErr) || out.disposition != sendDeliveryAmbiguous || !out.fatal {
						t.Errorf("unexpected outcome: %+v", out)
					}
					callbacks.Add(1)
				},
			}
		}
		group := spyWriteGroup{flushErr: wantErr}
		if err := conn.sendGroup(&group, makeItem(), makeItem()); !errors.Is(err, wantErr) {
			t.Fatalf("sendGroup error = %v; want %v", err, wantErr)
		}
		if callbacks.Load() != 2 {
			t.Fatalf("callbacks = %d; want 2", callbacks.Load())
		}
	})
}
