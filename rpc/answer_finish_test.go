package rpc

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"capnproto.org/go/capnp/v3"
	"capnproto.org/go/capnp/v3/rpc/transport"
	rpccp "capnproto.org/go/capnp/v3/std/capnp/rpc"
)

func newAnswerBootstrapMessage(t *testing.T, id answerID) *countingIncomingMessage {
	t.Helper()

	_, seg := capnp.NewSingleSegmentMessage(nil)
	message, err := rpccp.NewRootMessage(seg)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap, err := message.NewBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	bootstrap.SetQuestionId(uint32(id))
	return &countingIncomingMessage{message: message}
}

func TestFinishDestroysErrorAnswerWithoutReturnMessage(t *testing.T) {
	const id answerID = 11
	conn := new(Conn)
	if !conn.lk.answers.Create(id, errorAnswer(conn, id, errors.New("return allocation failed"))) {
		t.Fatal("answer ID already present")
	}

	_, seg := capnp.NewSingleSegmentMessage(nil)
	message, err := rpccp.NewRootMessage(seg)
	if err != nil {
		t.Fatal(err)
	}
	finish, err := message.NewFinish()
	if err != nil {
		t.Fatal(err)
	}
	finish.SetQuestionId(uint32(id))
	in := &countingIncomingMessage{message: message}

	if err := conn.handleFinish(context.Background(), in); err != nil {
		t.Fatal("handle Finish:", err)
	}
	if got := atomic.LoadInt32(&in.releases); got != 1 {
		t.Fatalf("incoming message releases = %d; want 1", got)
	}
	if _, ok := conn.lk.answers.Find(id); ok {
		t.Fatal("error answer remains live after Finish")
	}
}

func TestBootstrapReuseAfterReturnAllocationFailure(t *testing.T) {
	const id answerID = 12
	conn := &Conn{
		transport: newMessageErrorTransport{err: errors.New("return allocation failed")},
	}
	if !conn.lk.answers.Create(id, errorAnswer(conn, id, errors.New("existing answer"))) {
		t.Fatal("answer ID already present")
	}
	in := newAnswerBootstrapMessage(t, id)

	err := conn.handleBootstrap(in)
	if err == nil || !strings.Contains(err.Error(), "answer ID 12 reused") {
		t.Fatalf("handle Bootstrap error = %v; want answer reuse error", err)
	}
	if got := atomic.LoadInt32(&in.releases); got != 1 {
		t.Fatalf("incoming message releases = %d; want 1", got)
	}
	if _, ok := conn.lk.answers.Find(id); !ok {
		t.Fatal("existing answer removed after rejected Bootstrap")
	}
}

func TestBootstrapReuseReleasesUnsentReturn(t *testing.T) {
	const id answerID = 13
	transport := newFailingSendTransport(nil)
	conn := &Conn{transport: transport}
	if !conn.lk.answers.Create(id, errorAnswer(conn, id, errors.New("existing answer"))) {
		t.Fatal("answer ID already present")
	}
	in := newAnswerBootstrapMessage(t, id)

	err := conn.handleBootstrap(in)
	if err == nil || !strings.Contains(err.Error(), "answer ID 13 reused") {
		t.Fatalf("handle Bootstrap error = %v; want answer reuse error", err)
	}
	if got := atomic.LoadInt32(&in.releases); got != 1 {
		t.Fatalf("incoming message releases = %d; want 1", got)
	}
	select {
	case <-transport.firstRelease:
	case <-time.After(2 * time.Second):
		t.Fatal("unsent Bootstrap Return was not released")
	}
}

func TestEmptyReturnSetsNoFinishNeededAndRetiresAnswer(t *testing.T) {
	left, right := transport.NewPipe(16)
	server := NewConn(transport.New(left), &Options{
		BootstrapClient: capnp.NewClient(emptyReturnHook{}),
	})
	defer server.Close()

	peer := transport.New(right)
	defer peer.Close()

	out, err := peer.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	boot, err := out.Message().NewBootstrap()
	if err != nil {
		t.Fatal(err)
	}
	boot.SetQuestionId(0)
	if err := out.Send(); err != nil {
		t.Fatal(err)
	}
	out.Release()

	bootRet, err := peer.RecvMessage()
	if err != nil {
		t.Fatal(err)
	}
	bootRet.Release()

	callOut, err := peer.NewMessage()
	if err != nil {
		t.Fatal(err)
	}
	call, err := callOut.Message().NewCall()
	if err != nil {
		t.Fatal(err)
	}
	call.SetQuestionId(1)
	call.SetInterfaceId(0x1234)
	call.SetMethodId(0)
	tgt, err := call.NewTarget()
	if err != nil {
		t.Fatal(err)
	}
	tgt.SetImportedCap(0)
	if err := callOut.Send(); err != nil {
		t.Fatal(err)
	}
	callOut.Release()

	in, err := peer.RecvMessage()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Release()
	ret, err := in.Message().Return()
	if err != nil {
		t.Fatal(err)
	}
	if !ret.NoFinishNeeded() {
		t.Fatal("empty Return did not set noFinishNeeded")
	}

	server.withLocked(func(c *lockedConn) {
		if _, ok := c.lk.answers.Find(1); ok {
			t.Fatal("answer entry still present after noFinishNeeded Return")
		}
	})
}

type emptyReturnHook struct{}

func (emptyReturnHook) Send(context.Context, capnp.Send) (*capnp.Answer, capnp.ReleaseFunc) {
	return capnp.ErrorAnswer(capnp.Method{}, errors.New("unused")), func() {}
}

func (emptyReturnHook) Recv(_ context.Context, r capnp.Recv) capnp.PipelineCaller {
	r.Return()
	r.Returner.ReleaseResults()
	return nil
}

func (emptyReturnHook) Brand() capnp.Brand { return capnp.Brand{} }
func (emptyReturnHook) String() string     { return "emptyReturnHook" }
func (emptyReturnHook) Shutdown()          {}
