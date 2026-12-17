package capnp

import (
	"context"
	"errors"
	"runtime"
	"strconv"
	"sync"

	"capnproto.org/go/capnp/v3/exc"
	"capnproto.org/go/capnp/v3/exp/bufferpool"
	"capnproto.org/go/capnp/v3/flowcontrol"
	"capnproto.org/go/capnp/v3/internal/str"
	"capnproto.org/go/capnp/v3/util/deferred"
	"capnproto.org/go/capnp/v3/util/maybe"
	"capnproto.org/go/capnp/v3/util/rc"
	"capnproto.org/go/capnp/v3/util/sync/mutex"
)

func init() {
	close(closedSignal)
}

// An Interface is a reference to a client in a message's capability table.
type Interface struct {
	seg *Segment
	cap CapabilityID
}

// i.EncodeAsPtr is equivalent to i.ToPtr(); for implementing TypeParam.
// The segment argument is ignored.
func (i Interface) EncodeAsPtr(*Segment) Ptr { return i.ToPtr() }

// DecodeFromPtr(p) is equivalent to p.Interface(); for implementing TypeParam.
func (Interface) DecodeFromPtr(p Ptr) Interface { return p.Interface() }

var _ TypeParam[Interface] = Interface{}

// NewInterface creates a new interface pointer.
//
// No allocation is performed in the given segment: it is used purely
// to associate the interface pointer with a message.
func NewInterface(s *Segment, cap CapabilityID) Interface {
	return Interface{s, cap}
}

// ToPtr converts the interface to a generic pointer.
func (i Interface) ToPtr() Ptr {
	return Ptr{
		seg:      i.seg,
		lenOrCap: uint32(i.cap),
		flags:    interfacePtrFlag,
	}
}

// Message returns the message whose capability table the interface
// references or nil if the pointer is invalid.
func (i Interface) Message() *Message {
	if i.seg == nil {
		return nil
	}
	return i.seg.Message()
}

// IsValid returns whether the interface is valid.
func (i Interface) IsValid() bool {
	return i.seg != nil
}

// Capability returns the capability ID of the interface.
func (i Interface) Capability() CapabilityID {
	return i.cap
}

// value returns a raw interface pointer with the capability ID.
func (i Interface) value(paddr Address) rawPointer {
	if i.seg == nil {
		return 0
	}
	return rawInterfacePointer(i.cap)
}

// Client returns the client stored in the message's capability table
// or nil if the pointer is invalid.
func (i Interface) Client() (c Client) {
	if msg := i.Message(); msg != nil {
		c = msg.CapTable().Get(i)
	}

	return
}

// A CapabilityID is an index into a message's capability table.
type CapabilityID uint32

// String returns the ID in the format "capability X".
func (id CapabilityID) String() string {
	return "capability " + str.Utod(id)
}

// GoString returns the ID as a Go expression.
func (id CapabilityID) GoString() string {
	return "capnp.CapabilityID(" + str.Utod(id) + ")"
}

// A Client is a reference to a Cap'n Proto capability.
// The zero value is a null capability reference.
// It is safe to use from multiple goroutines.
type Client ClientKind

// The underlying type of Client. We expose this so that
// we can use ~ClientKind as a constraint in generics to
// capture any capability type.
type ClientKind = struct {
	*client
}

type client struct {
	state mutex.Mutex[clientState]
}

type clientState struct {
	limiter  flowcontrol.FlowLimiter
	flow     *clientFlow
	cursor   *rc.Ref[clientCursor] // never nil
	released bool

	// extraReleasers are called by Release() if any exist.
	extraReleasers []func()

	stream struct {
		err  error // First error from streaming calls.
		tail *streamTail
		done chan struct{}
	}
}

// clientFlow is deliberately separate from clientState: copying a Client shares
// it, while AddRef and snapshots receive independent call ordering.
type clientFlow struct {
	mu   sync.Mutex
	tail *flowTicket
	gen  *limiterGeneration
}

type limiterGeneration struct {
	limiter  flowcontrol.FlowLimiter
	leases   int
	retired  bool
	released bool
}

type flowTicket struct {
	prev       *flowTicket
	ready      chan struct{}
	wait       func(context.Context) error
	forwarding bool
	once       sync.Once
	done       sync.Once
	flow       *clientFlow
	gen        *limiterGeneration
}

// streamTail is a completion prefix: closing it means every stream call
// registered at or before it has completed.
type streamTail struct {
	prev *streamTail
	done chan struct{}
}

func newClientFlow(lim flowcontrol.FlowLimiter) *clientFlow {
	if lim == nil {
		lim = flowcontrol.NopLimiter
	}
	return &clientFlow{gen: &limiterGeneration{limiter: lim}}
}

func (f *clientFlow) ticket(lim flowcontrol.FlowLimiter) *flowTicket {
	var release flowcontrol.FlowLimiter
	f.mu.Lock()
	if f.gen == nil || f.gen.limiter != lim {
		old := f.gen
		f.gen = &limiterGeneration{limiter: lim}
		if old != nil {
			old.retired = true
			if old.leases == 0 && !old.released {
				release = old.limiter
				old.released = true
			}
		}
	}
	t := f.ticketLocked()
	f.mu.Unlock()
	if release != nil {
		release.Release()
	}
	return t
}

// ticketCurrent appends a ticket to the flow's current generation. It lets a
// promised-answer handoff retain FIFO ordering after its source Client has
// been released, without consulting that Client's state.
func (f *clientFlow) ticketCurrent() *flowTicket {
	f.mu.Lock()
	t := f.ticketLocked()
	f.mu.Unlock()
	return t
}

func (f *clientFlow) handoff(origin *flowTicket, lim flowcontrol.FlowLimiter) (ticket *flowTicket, release flowcontrol.FlowLimiter) {
	f.mu.Lock()
	if f.gen == nil || f.gen.limiter != lim {
		old := f.gen
		f.gen = &limiterGeneration{limiter: lim}
		if old != nil {
			old.retired = true
			if old.leases == 0 && !old.released {
				release = old.limiter
				old.released = true
			}
		}
	}
	if origin != nil && origin.flow == f && origin.gen == f.gen {
		ticket = origin
	} else {
		ticket = f.ticketLocked()
	}
	f.mu.Unlock()
	return ticket, release
}

// ticketLocked appends a ticket to f. The caller must hold f.mu.
func (f *clientFlow) ticketLocked() *flowTicket {
	g := f.gen
	g.leases++
	t := &flowTicket{prev: f.tail, ready: make(chan struct{}), flow: f, gen: g}
	f.tail = t
	return t
}

func (f *clientFlow) replace(lim flowcontrol.FlowLimiter) (release flowcontrol.FlowLimiter) {
	if lim == nil {
		lim = flowcontrol.NopLimiter
	}
	f.mu.Lock()
	if f.gen == nil || f.gen.limiter != lim {
		old := f.gen
		f.gen = &limiterGeneration{limiter: lim}
		if old != nil {
			old.retired = true
			if old.leases == 0 && !old.released {
				release = old.limiter
				old.released = true
			}
		}
	}
	f.mu.Unlock()
	return
}

func (f *clientFlow) close() (release flowcontrol.FlowLimiter) {
	f.mu.Lock()
	if f.gen != nil {
		f.gen.retired = true
		if f.gen.leases == 0 && !f.gen.released {
			release = f.gen.limiter
			f.gen.released = true
		}
	}
	f.mu.Unlock()
	return
}

func (t *flowTicket) publish(wait func(context.Context) error) {
	if wait == nil {
		wait = func(context.Context) error { return nil }
	}
	t.once.Do(func() { t.wait = wait; close(t.ready) })
}

// abandon publishes a forwarding ticket. A successor must walk through a
// forwarding ticket to preserve the abandoned call's FIFO position.
func (t *flowTicket) abandon() {
	t.once.Do(func() {
		t.forwarding = true
		close(t.ready)
	})
}

func (t *flowTicket) await(ctx context.Context) error {
	prev := t.prev
	for prev != nil {
		select {
		case <-prev.ready:
			// Abandoned tickets publish before their predecessors have cleared.
			// Walk through them so their transitive FIFO position is preserved.
			if prev.forwarding {
				prev = prev.prev
				continue
			}
			// A replacement generation still waits for the old ticket to
			// publish, preserving FIFO handoff order, but it must not call a
			// retired limiter's GateNext permission.
			if prev.gen != t.gen {
				t.prev = nil
				return nil
			}
			err := prev.wait(ctx)
			if err == nil {
				t.prev = nil
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	t.prev = nil
	return nil
}

func (t *flowTicket) finish() {
	t.done.Do(func() {
		var release flowcontrol.FlowLimiter
		t.flow.mu.Lock()
		t.gen.leases--
		if t.gen.retired && t.gen.leases == 0 && !t.gen.released {
			release = t.gen.limiter
			t.gen.released = true
		}
		t.flow.mu.Unlock()
		if release != nil {
			release.Release()
		}
	})
}

// clientCursor is an indirection pointing to a link in the resolution
// chain of clientHooks. Places that need to do path shortening should
// store one of these, rather than storing clientHook directly.
type clientCursor struct {
	hook mutex.Mutex[*rc.Ref[clientHook]] // nil if resolved to nil or released
}

func newClientCursor(hook clientHook) *rc.Ref[clientCursor] {
	hookRef := rc.NewRefInPlace(func(h *clientHook) func() {
		*h = hook
		return h.Release
	})
	return rc.NewRefInPlace(func(c *clientCursor) func() {
		*c = clientCursor{hook: mutex.New(hookRef)}
		return c.Release
	})
}

// compress advances the hook referred to by this cursor as far
// as possible without blocking on a resolution.
func (c *clientCursor) compress() {
	c.hook.With(func(hook **rc.Ref[clientHook]) {
		for {
			h := *hook
			if h == nil {
				return
			}
			res, ok := h.Value().resolution.Get()
			if !ok {
				return
			}
			l := res.Lock()
			if !l.Value().isResolved() {
				l.Unlock()
				return
			}
			r := l.Value().resolvedHook
			if r != nil {
				r = r.AddRef()
			}
			l.Unlock()
			h.Release()
			*hook = r
		}
	})
}

func (c *clientCursor) Release() {
	c.hook.With(func(hook **rc.Ref[clientHook]) {
		(*hook).Release()
	})
}

// clientHook is a reference-counted wrapper for a ClientHook.
// It is assumed that a clientHook's Address uniquely identifies a hook,
// since they are only created in NewClient and NewPromisedClient.
type clientHook struct {
	// ClientHook will never be nil and will not change for the lifetime of
	// a clientHook.
	ClientHook

	// Place for callers to attach arbitrary metadata to the client.
	metadata Metadata

	// State of the promise's resolution. If this is absent, then
	// this clientHook is not a promise.
	resolution maybe.Maybe[*mutex.Mutex[resolveState]]
}

func (h *clientHook) Release() {
	h.Shutdown()
	r, ok := h.resolution.Get()
	if ok {
		r.With(func(s *resolveState) {
			if s.isResolved() {
				s.resolvedHook.Release()
			}
		})
	}
}

type resolveState struct {
	// resolved is closed after resolvedHook is set
	resolved chan struct{}

	// Valid only if resolved is closed.
	resolvedHook *rc.Ref[clientHook]
}

// clientPromiseResolutionMu serializes updates to the graph formed by
// resolveState.resolvedHook.  Keeping the check and edge publication atomic
// prevents concurrent fulfillments from introducing a cycle.
var clientPromiseResolutionMu sync.Mutex

var errClientPromiseResolutionCycle = errors.New("client promise resolution cycle")

// clientPromiseResolutionReaches reports whether following the resolved
// promise chain from hook reaches target.  The caller must hold
// clientPromiseResolutionMu.
func clientPromiseResolutionReaches(hook *rc.Ref[clientHook], target *clientHook) bool {
	for hook != nil {
		if hook.Value() == target {
			return true
		}

		resolution, ok := hook.Value().resolution.Get()
		if !ok {
			return false
		}

		var next *rc.Ref[clientHook]
		resolved := mutex.With1(resolution, func(state *resolveState) bool {
			if !state.isResolved() {
				return false
			}
			next = state.resolvedHook
			return true
		})
		if !resolved {
			return false
		}
		hook = next
	}
	return false
}

// publishClientPromiseResolution publishes source's resolution, consuming
// target.  source remains owned by the caller.
func publishClientPromiseResolution(source, target *rc.Ref[clientHook]) {
	// Unless ownership is transferred to the source promise below, release
	// the target on every exit, including duplicate-settlement panics.
	defer func() {
		target.Release()
	}()
	// Releasing a client hook can invoke arbitrary Shutdown code.  Keep any
	// displaced target alive until after the resolution graph is unlocked.
	var displacedTarget *rc.Ref[clientHook]
	defer func() {
		displacedTarget.Release()
	}()

	func() {
		clientPromiseResolutionMu.Lock()
		defer clientPromiseResolutionMu.Unlock()

		if clientPromiseResolutionReaches(target, source.Value()) {
			displacedTarget = target
			rejected := ErrorClient(errClientPromiseResolutionCycle)
			target, _, _ = rejected.startCall()
			rejected.Release()
		}

		resolution, ok := source.Value().resolution.Get()
		if !ok {
			panic("BUG: clientPromise referred to a clientHook that was not a promise")
		}
		resolution.With(func(state *resolveState) {
			if state.isResolved() {
				panic("ClientPromise.Fulfill called more than once")
			}
			state.resolvedHook = target
			target = nil // resolveState now owns the target reference.
			close(state.resolved)
		})
	}()
}

// NewClient creates the first reference to a capability.
// If hook is nil, then NewClient returns nil.
//
// Typically the RPC system will create a client for the application.
// Most applications will not need to use this directly.
func NewClient(hook ClientHook) Client {
	if hook == nil {
		return Client{}
	}
	h := clientHook{
		ClientHook: hook,
		metadata:   *NewMetadata(),
	}
	cs := mutex.New(clientState{cursor: newClientCursor(h), flow: newClientFlow(flowcontrol.NopLimiter)})
	c := Client{client: &client{state: cs}}
	setupLeakReporting(c)
	return c
}

// NewPromisedClient creates the first reference to a capability that
// can resolve to a different capability.  The hook will be shut down
// when the promise is resolved or the client has no more references,
// whichever comes first.
//
// Typically the RPC system will create a client for the application.
// Most applications will not need to use this directly.
func NewPromisedClient(hook ClientHook) (Client, Resolver[Client]) {
	return newPromisedClient(hook)
}

// newPromisedClient is the same as NewPromisedClient, but the return
// value exposes the concrete type of the resolver.
func newPromisedClient(hook ClientHook) (Client, *clientPromise) {
	if hook == nil {
		panic("NewPromisedClient(nil)")
	}
	rs := mutex.New(resolveState{
		resolved: make(chan struct{}),
	})
	cursor := newClientCursor(clientHook{
		ClientHook: hook,
		metadata:   *NewMetadata(),
		resolution: maybe.New(&rs),
	})
	promiseHook := mutex.With1(&cursor.Value().hook, func(h **rc.Ref[clientHook]) *rc.WeakRef[clientHook] {
		return (*h).Weak()
	})
	cs := mutex.New(clientState{cursor: cursor, flow: newClientFlow(flowcontrol.NopLimiter)})
	c := Client{client: &client{state: cs}}
	setupLeakReporting(c)
	return c, &clientPromise{
		hook:   promiseHook,
		cursor: cursor.Weak(),
	}
}

// startCall holds onto a hook to prevent it from shutting down until
// finish is called.  It resolves the client's hook as much as possible
// first.  The caller must not be holding onto c.mu.
func (c Client) startCall() (hook *rc.Ref[clientHook], resolved, released bool) {
	if c.client == nil {
		return nil, true, false
	}
	return mutex.With3(&c.state, func(c *clientState) (hook *rc.Ref[clientHook], resolved, released bool) {
		if c.released || !c.cursor.IsValid() {
			return nil, true, c.released
		}
		c.cursor.Value().compress()
		hook, ok := mutex.With2(&c.cursor.Value().hook, func(h **rc.Ref[clientHook]) (*rc.Ref[clientHook], bool) {
			ret := *h
			if ret.IsValid() {
				return ret.AddRef(), true
			}
			return nil, false
		})
		if !ok {
			return nil, true, false
		}
		r, ok := hook.Value().resolution.Get()
		if !ok {
			return hook, true, false
		}
		resolved = mutex.With1(r, func(s *resolveState) bool {
			return s.isResolved()
		})
		return hook, resolved, false
	})
}

// Get the current flowcontrol.FlowLimiter used to manage flow control
// for this client.
func (c Client) GetFlowLimiter() flowcontrol.FlowLimiter {
	return mutex.With1(&c.state, func(c *clientState) flowcontrol.FlowLimiter {
		ret := c.limiter
		if ret == nil {
			ret = flowcontrol.NopLimiter
		}
		return ret
	})
}

func (c Client) newFlowTicket() *flowTicket {
	return mutex.With1(&c.state, func(s *clientState) *flowTicket {
		if s.released {
			return nil
		}
		lim := s.limiter
		if lim == nil {
			lim = flowcontrol.NopLimiter
		}
		if s.flow == nil {
			s.flow = newClientFlow(lim)
		}
		return s.flow.ticket(lim)
	})
}

// handoffFlowTicket acquires the resolved target's FIFO position before the
// origin position is published. When both positions are the same flow
// generation, the origin ticket itself is reused.
func (c Client) handoffFlowTicket(origin *flowTicket) *flowTicket {
	var (
		ticket  *flowTicket
		release flowcontrol.FlowLimiter
	)
	c.state.With(func(s *clientState) {
		if s.released {
			return
		}
		lim := s.limiter
		if lim == nil {
			lim = flowcontrol.NopLimiter
		}
		if s.flow == nil {
			s.flow = newClientFlow(lim)
		}
		ticket, release = s.flow.handoff(origin, lim)
	})
	if release != nil {
		release.Release()
	}
	return ticket
}

// Update the flowcontrol.FlowLimiter used to manage flow control for
// this client. This affects all future calls, but not calls already
// waiting to send. Passing nil sets the value to flowcontrol.NopLimiter,
// which is also the default.
//
// The client takes ownership of the limiter: replacing a limiter calls
// .Release() on the displaced limiter once its in-flight calls drain, and
// releasing the client calls .Release() on the current limiter under the
// same drain rule. Do not install a limiter that has already been displaced
// from this or any other client.
func (c Client) SetFlowLimiter(lim flowcontrol.FlowLimiter) {
	var release flowcontrol.FlowLimiter
	var rejected bool
	c.state.With(func(s *clientState) {
		if s.released {
			rejected = true
			return
		}
		s.limiter = lim
		if s.flow == nil {
			s.flow = newClientFlow(lim)
		} else {
			release = s.flow.replace(lim)
		}
	})
	if release != nil {
		release.Release()
	}
	if rejected && lim != nil {
		lim.Release()
	}
}

// SendCall allocates space for parameters, calls args.Place to fill out
// the parameters, then starts executing a method, returning an answer
// that will hold the result.  The caller must call the returned release
// function when it no longer needs the answer's data.
//
// This method respects the flow control policy configured with SetFlowLimiter;
// it may block if the sender is sending too fast.
//
// If the limiter reports flowcontrol.ErrMessageTooLarge for a hook that only
// learns the message size after enqueueing (the legacy path), the returned
// answer carries that error even though the call may already have been
// transmitted. Do not blindly retry such a call: a non-idempotent method may
// execute twice.
func (c Client) SendCall(ctx context.Context, s Send) (*Answer, ReleaseFunc) {
	ans, rel, err := c.sendCall(ctx, s)
	if err != nil {
		return ErrorAnswer(s.Method, err), func() {}
	}
	return ans, rel
}

// sendCall returns a synchronous error only for a prepared send that did not
// enqueue anything. The legacy hook path remains source-compatible.
func (c Client) sendCall(ctx context.Context, s Send) (*Answer, ReleaseFunc, error) {
	return c.sendCallWithTicket(ctx, s, nil)
}

// sendCallWithTicket is sendCall with an optional FIFO position acquired by a
// promised-answer handoff. It owns ticket on entry.
func (c Client) sendCallWithTicket(ctx context.Context, s Send, ticket *flowTicket) (*Answer, ReleaseFunc, error) {
	discardTicket := func() {
		if ticket != nil {
			ticket.abandon()
			ticket.finish()
		}
	}
	defer func() {
		if r := recover(); r != nil {
			discardTicket()
			panic(r)
		}
	}()

	h, _, released := c.startCall()
	defer h.Release()
	if released {
		discardTicket()
		return nil, nil, errors.New("call on released client")
	}
	if h == nil {
		discardTicket()
		return nil, nil, errors.New("call on null client")
	}

	err := mutex.With1(&c.state, func(c *clientState) error {
		return c.stream.err
	})

	if err != nil {
		discardTicket()
		return nil, nil, exc.WrapError("stream error", err)
	}
	if ticket == nil {
		ticket = c.newFlowTicket()
		if ticket == nil {
			return nil, nil, errors.New("call on released client")
		}
	}
	if err := ticket.await(ctx); err != nil {
		ticket.abandon()
		ticket.finish()
		return nil, nil, err
	}

	// Hooks that opt in can allocate and populate the message only after their
	// FIFO predecessor has granted permission. This is the path required for a
	// gate-next limiter to avoid work behind a closed gate.
	if p, ok := h.Value().ClientHook.(ClientHookPreparer); ok {
		prepared, err := p.PrepareSend(ctx, s)
		if err != nil {
			ticket.abandon()
			ticket.finish()
			return nil, nil, err
		}
		return admitPreparedSend(ctx, ticket, prepared)
	}

	limiter := ticket.gen.limiter

	// We need to call PlaceArgs before we will know the size of message for
	// flow control purposes, so wrap it in a function that measures after the
	// arguments have been placed:
	placeArgs := s.PlaceArgs
	var size uint64
	s.PlaceArgs = func(args Struct) error {
		var err error
		if placeArgs != nil {
			err = placeArgs(args)
			if err != nil {
				return err
			}
		}

		size, err = args.Segment().Message().TotalSize()
		return err
	}

	ans, rel := h.Value().Send(ctx, s)
	// FIXME: an earlier version of this code called StartMessage() from
	// within PlaceArgs -- but that can result in a deadlock, since it means
	// the client hook is holding a lock while we're waiting on the limiter.
	//
	// As a temporary workaround, we instead do StartMessage *after* the send.
	// This still has a bug, but a much less serious one: we may slightly
	// over-use our limit, but only by the size of a single message. This is
	// mostly a problem in that it contradicts the documentation and is
	// conceptually odd.
	//
	// Longer term, we should fix a more serious design problem: Send() is
	// holding a lock while calling into user code (PlaceArgs), so this
	// deadlock could also arise if the user code blocks. Once that is solved,
	// we can back out this hack.
	gotResponse, err := limiter.StartMessage(ctx, size)
	ticket.publish(nil)
	if err != nil {
		if errors.Is(err, flowcontrol.ErrMessageTooLarge) {
			// A legacy hook has already enqueued the call by the time its final
			// size is known. Do not hide the impossible reservation: report it
			// synchronously and arrange to release the answer no caller receives.
			go func() {
				<-ans.Done()
				rel()
				ticket.finish()
			}()
			return nil, nil, err
		}
		// HACK: An error here should only be a context cancellation. The
		// legacy hook has already enqueued the call, so surfacing the error
		// now would report failure for a message that actually went out.
		// Return the answer we already have; the caller will notice the
		// cancellation soon anyway. See comments above about a longer term
		// solution to this mess.
		gotResponse = func() {}
	}
	go func() { <-ans.Done(); ticket.finish() }()
	p := ans.f.promise
	l := p.state.Lock()
	if l.Value().isResolved() {
		// Wow, that was fast.
		l.Unlock()
		gotResponse()
	} else {
		l.Value().signals = append(l.Value().signals, gotResponse)
		l.Unlock()
	}

	return ans, rel, nil
}

// admitPreparedSend commits a prepared send after ticket has consumed its
// predecessor's permission. The ticket's successor is published only after
// enqueueing, or after the reservation has been retired on a local failure.
//
// This helper is shared by direct prepared sends and promised pipeline
// admission. It deliberately leaves legacy ClientHook.Send behavior in
// sendCall unchanged.
func admitPreparedSend(ctx context.Context, ticket *flowTicket, prepared PreparedSend) (ans *Answer, rel ReleaseFunc, err error) {
	const (
		preparedBeforeReservation = iota
		preparedCommitInProgress
		preparedCommitted
	)
	phase := preparedBeforeReservation
	var waitNext func(context.Context) error
	var terminal func(flowcontrol.MessageOutcomeKind, error)

	defer func() {
		if r := recover(); r != nil {
			switch phase {
			case preparedBeforeReservation:
				prepared.Abort()
				ticket.abandon()
				ticket.finish()
			case preparedCommitInProgress:
				// Commit may have enqueued before panicking, so the reservation
				// cannot be safely replayed.
				terminal(flowcontrol.MessageOutcomeFatal, errors.New("panic during prepared send commit"))
				ticket.publish(waitNext)
			case preparedCommitted:
				// The terminal callback owns the reservation after a successful
				// Commit. Only publish the already-created successor here.
				ticket.publish(waitNext)
			}
			panic(r)
		}
	}()

	lim := ticket.gen.limiter
	if rich, ok := lim.(flowcontrol.GateNextFlowLimiter); ok {
		var complete func(flowcontrol.MessageOutcomeKind, error)
		waitNext, complete = rich.GateNext().CommitMessage(prepared.Size())
		var terminalOnce sync.Once
		terminal = func(kind flowcontrol.MessageOutcomeKind, e error) {
			terminalOnce.Do(func() { complete(kind, e); ticket.finish() })
		}
		phase = preparedCommitInProgress
		ans, rel, err = prepared.Commit(terminal)
		if err != nil {
			prepared.Abort()
			terminal(flowcontrol.MessageOutcomeAbortedBeforeEnqueue, err)
			ticket.publish(waitNext)
			return nil, nil, err
		}
		phase = preparedCommitted
		installPipelineAdmission(ans, ticket.flow)
		ticket.publish(waitNext)
		return ans, rel, nil
	}

	got, err := lim.StartMessage(ctx, prepared.Size())
	if err != nil {
		prepared.Abort()
		ticket.abandon()
		ticket.finish()
		return nil, nil, err
	}
	var terminalOnce sync.Once
	terminal = func(flowcontrol.MessageOutcomeKind, error) {
		terminalOnce.Do(func() { got(); ticket.finish() })
	}
	phase = preparedCommitInProgress
	ans, rel, err = prepared.Commit(terminal)
	if err != nil {
		prepared.Abort()
		terminal(flowcontrol.MessageOutcomeAbortedBeforeEnqueue, err)
		ticket.publish(nil)
		return nil, nil, err
	}
	phase = preparedCommitted
	installPipelineAdmission(ans, ticket.flow)
	ticket.publish(nil)
	return ans, rel, nil
}

// admittedPipelineCaller waits for its origin flow's predecessor before it
// claims an unresolved Promise. It intentionally does not implement
// PipelineCallerPreparer: Answer must not bypass this admission path.
type admittedPipelineCaller struct {
	promise    *Promise
	flow       *clientFlow
	underlying PipelineCaller
	preparer   PipelineCallerPreparer
	token      pipelineAdmissionToken
}

func (c *admittedPipelineCaller) pipelineAdmissionToken() *pipelineAdmissionToken {
	return &c.token
}

func (c *admittedPipelineCaller) PipelineSend(ctx context.Context, transform []PipelineOp, s Send) (*Answer, ReleaseFunc) {
	return c.pipelineSendWithTicket(ctx, transform, s, c.pipelineTicket())
}

func (c *admittedPipelineCaller) pipelineTicket() *flowTicket {
	return c.flow.ticketCurrent()
}

func (c *admittedPipelineCaller) pipelineSendWithTicket(ctx context.Context, transform []PipelineOp, s Send, ticket *flowTicket) (*Answer, ReleaseFunc) {
	ans, rel, err := c.pipelineSend(ctx, transform, s, ticket)
	if err != nil {
		return ErrorAnswer(s.Method, err), func() {}
	}
	return ans, rel
}

func (c *admittedPipelineCaller) pipelineSend(ctx context.Context, transform []PipelineOp, s Send, ticket *flowTicket) (ans *Answer, rel ReleaseFunc, err error) {
	ownedTicket := ticket
	defer func() {
		if r := recover(); r != nil {
			if ownedTicket != nil {
				ownedTicket.abandon()
				ownedTicket.finish()
			}
			panic(r)
		}
	}()
	if err := ticket.await(ctx); err != nil {
		ticket.abandon()
		ticket.finish()
		ownedTicket = nil
		return nil, nil, err
	}

	claim, state := c.promise.claimPipelineCall(c)
	if claim != nil {
		defer claim.Done()
		prepared, err := c.preparer.PreparePipelineSend(ctx, transform, s)
		if err != nil {
			ticket.abandon()
			ticket.finish()
			ownedTicket = nil
			return nil, nil, err
		}
		ownedTicket = nil
		return admitPreparedSend(ctx, ticket, prepared)
	}

	if state == pipelinePendingResolution {
		select {
		case <-c.promise.resolved:
		case <-ctx.Done():
			ticket.abandon()
			ticket.finish()
			ownedTicket = nil
			return nil, nil, ctx.Err()
		}
	}
	l := c.promise.state.Lock()
	if !l.Value().isResolved() {
		l.Unlock()
		panic("pipeline admission handoff before resolution")
	}
	res := l.Value().resolution(c.promise.method)
	l.Unlock()
	target := res.client(transform)
	targetTicket := target.handoffFlowTicket(ticket)
	if targetTicket == nil {
		ticket.abandon()
		ticket.finish()
		ownedTicket = nil
		return nil, nil, errors.New("call on released client")
	}
	if targetTicket != ticket {
		ownedTicket = targetTicket
		ticket.abandon()
		ticket.finish()
	}
	ownedTicket = nil
	return target.sendCallWithTicket(ctx, s, targetTicket)
}

// PipelineRecv remains ungated because it may run on an RPC connection's
// receive goroutine; waiting there can deadlock the Return that opens a gate.
func (c *admittedPipelineCaller) PipelineRecv(ctx context.Context, transform []PipelineOp, r Recv) PipelineCaller {
	return c.underlying.PipelineRecv(ctx, transform, r)
}

func installPipelineAdmission(ans *Answer, flow *clientFlow) {
	if ans == nil || ans.f.promise == nil || flow == nil {
		return
	}
	p := ans.f.promise
	p.state.With(func(s *promiseState) {
		if !s.isUnresolved() {
			return
		}
		if _, ok := s.caller.(pipelineAdmissionController); ok {
			return
		}
		preparer, ok := s.caller.(PipelineCallerPreparer)
		if !ok {
			return
		}
		s.caller = &admittedPipelineCaller{
			promise:    p,
			flow:       flow,
			underlying: s.caller,
			preparer:   preparer,
		}
	})
}

var _ pipelineAdmissionController = (*admittedPipelineCaller)(nil)
var _ pipelineAdmissionSender = (*admittedPipelineCaller)(nil)

// SendStreamCall is like SendCall except that:
//
//  1. It does not return an answer for the eventual result.
//  2. If the call returns an error, all future calls on this
//     client will return the same error (without starting
//     the method or calling PlaceArgs).
func (c Client) SendStreamCall(ctx context.Context, s Send) error {
	var tail *streamTail
	streamError := mutex.With1(&c.state, func(c *clientState) error {
		err := c.stream.err
		if err == nil {
			tail = &streamTail{prev: c.stream.tail, done: make(chan struct{})}
			c.stream.tail = tail
		}
		return err
	})
	if streamError != nil {
		return streamError
	}
	ans, release, err := c.sendCall(ctx, s)
	if err != nil {
		// This call never committed. The caller already receives the error;
		// it must not permanently poison a stream that has no sent failure.
		c.finishStream(tail, nil)
		return err
	}
	if p := ans.f.promise; p != nil {
		l := p.state.Lock()
		if l.Value().isResolved() {
			err := l.Value().err
			l.Unlock()
			release()
			c.finishStream(tail, err)
			return nil
		}
		l.Value().signals = append(l.Value().signals, func() {
			_, err := ans.Future().Ptr()
			release()
			c.finishStream(tail, err)
		})
		l.Unlock()
		return nil
	}
	_, err = ans.Future().Ptr()
	release()
	c.finishStream(tail, err)
	return nil
}

func (c Client) finishStream(tail *streamTail, err error) {
	c.state.With(func(s *clientState) {
		if err != nil && s.stream.err == nil {
			s.stream.err = err
		}
	})
	if tail.prev == nil {
		close(tail.done)
		return
	}
	select {
	case <-tail.prev.done:
		tail.prev = nil
		close(tail.done)
		return
	default:
	}
	go func() {
		<-tail.prev.done
		// Drop the link so completed prefixes become collectible; only
		// this goroutine reads prev after registration.
		tail.prev = nil
		close(tail.done)
	}()
}

// WaitStreaming waits for all outstanding streaming calls (i.e. calls
// started with SendStreamCall) to complete, and then returns an error
// if any streaming call has failed.
func (c Client) WaitStreaming() error {
	tail, released := mutex.With2(&c.state, func(s *clientState) (*streamTail, <-chan struct{}) {
		if s.stream.done == nil {
			s.stream.done = make(chan struct{})
		}
		return s.stream.tail, s.stream.done
	})
	if tail != nil {
		select {
		case <-tail.done:
		case <-released:
			select {
			case <-tail.done:
			default:
				return errors.New("client released while streaming calls were outstanding")
			}
		}
	}
	return mutex.With1(&c.state, func(c *clientState) error {
		return c.stream.err
	})
}

// RecvCall starts executing a method with the referenced arguments
// and returns an answer that will hold the result.  The hook will call
// a.Release when it no longer needs to reference the parameters.  The
// caller must call the returned release function when it no longer
// needs the answer's data.
//
// Note that unlike SendCall, this method does *not* respect the flow
// control policy configured with SetFlowLimiter.
func (c Client) RecvCall(ctx context.Context, r Recv) PipelineCaller {
	h, _, released := c.startCall()
	defer h.Release()
	if released {
		r.Reject(errors.New("call on released client"))
		return nil
	}
	if h == nil {
		r.Reject(errors.New("call on null client"))
		return nil
	}
	return h.Value().Recv(ctx, r)
}

// IsValid reports whether c is a valid reference to a capability.
// A reference is invalid if it is nil, has resolved to null, or has
// been released.
func (c Client) IsValid() bool {
	h, _, released := c.startCall()
	defer h.Release()
	return !released && h != nil
}

// IsSame reports whether c and c2 refer to a capability created by the
// same call to NewClient.  This can return false negatives if c or c2
// are not fully resolved: use Resolve if this is an issue.  If either
// c or c2 are released, then IsSame panics.
func (c Client) IsSame(c2 Client) bool {
	h1, _, released := c.startCall()
	defer h1.Release()
	if released {
		panic("IsSame on released client")
	}
	h2, _, released := c2.startCall()
	defer h2.Release()
	if released {
		panic("IsSame on released client")
	}
	valid1 := h1.IsValid()
	valid2 := h2.IsValid()
	if !valid1 && !valid2 {
		return true
	}
	if !valid1 || !valid2 {
		return false
	}
	return h1.Value() == h2.Value()
}

// Resolve blocks until the capability is fully resolved or the Context is Done.
// Resolve only returns an error if the context is canceled; it returns nil even
// if the capability resolves to an error.
func (c Client) Resolve(ctx context.Context) error {
	h, resolved, released := c.startCall()
	defer h.Release()
	if released {
		return errors.New("cannot resolve released client")
	}
	if resolved {
		return nil
	}
	h, err := resolveClientHook(ctx, h)
	h.Release()
	return err
}

// AddRef creates a new Client that refers to the same capability as c.
// If c is nil or has resolved to null, then AddRef returns nil.
func (c Client) AddRef() Client {
	if c.client == nil {
		return Client{}
	}
	h, _, released := c.startCall()
	defer h.Release()
	if released {
		panic("AddRef on released client")
	}
	return mutex.With1(&c.state, func(c *clientState) Client {
		d := Client{client: &client{state: mutex.New(clientState{cursor: c.cursor.AddRef(), flow: newClientFlow(flowcontrol.NopLimiter)})}}
		setupLeakReporting(d)
		return d
	})
}

// WeakRef creates a new WeakClient that refers to the same capability
// as c.  If c is nil or has resolved to null, then WeakRef returns nil.
func (c Client) WeakRef() WeakClient {
	cursor := mutex.With1(&c.state, func(s *clientState) *rc.WeakRef[clientCursor] {
		if s.released {
			panic("WeakRef on released client")
		}
		return s.cursor.Weak()
	})
	return WeakClient{r: cursor}
}

// Snapshot reads the current state of the client.  It returns the zero
// ClientSnapshot if c is nil, has resolved to null, or has been released.
func (c Client) Snapshot() ClientSnapshot {
	h, _, _ := c.startCall()
	s := ClientSnapshot{hook: h}
	setupLeakReporting(s)
	return s
}

// AttachReleaser attaches an additional releaser func to be called when c.Release()
// is called. Returns false if the client has already been released.
//
// MUST NOT be called with the client state mutex held.
func (c Client) AttachReleaser(f func()) (released bool) {
	c.state.With(func(s *clientState) {
		if s.released {
			released = true
		} else {
			s.extraReleasers = append(s.extraReleasers, f)
		}
	})
	return
}

// A Brand is an opaque value used to identify a capability.
type Brand struct {
	Value any
}

// ClientSnapshot is a snapshot of a client's identity. If the Client
// is a promise, then the corresponding ClientSnapshot will *not*
// redirect to point at the resolution.
type ClientSnapshot struct {
	hook *rc.Ref[clientHook]
}

func (cs ClientSnapshot) String() string {
	if !cs.IsValid() {
		return "ClientSnapshot{}"
	}
	return "ClientSnapshot{" + cs.hook.Value().String() + "}"
}

func (cs ClientSnapshot) IsValid() bool {
	return cs.hook.IsValid()
}

// IsPromise returns true if the snapshot is a promise.
func (cs ClientSnapshot) IsPromise() bool {
	if cs.hook == nil {
		return false
	}
	_, ret := cs.hook.Value().resolution.Get()
	return ret
}

// IsResolved returns true if the snapshot has resolved to its final value.
// If IsPromise() returns false, then this will also return false. Otherwise,
// it returns false before resolution and true afterwards.
func (cs ClientSnapshot) IsResolved() bool {
	if cs.hook == nil {
		return false
	}
	res, ok := cs.hook.Value().resolution.Get()
	if !ok {
		return false
	}
	return mutex.With1(res, func(s *resolveState) bool {
		return s.isResolved()
	})
}

// Send implements ClientHook.Send
func (cs ClientSnapshot) Send(ctx context.Context, s Send) (*Answer, ReleaseFunc) {
	if cs.hook == nil {
		return ErrorAnswer(s.Method, errors.New("call on null client")), func() {}
	}
	return cs.hook.Value().Send(ctx, s)
}

// Recv implements ClientHook.Recv
func (cs ClientSnapshot) Recv(ctx context.Context, r Recv) PipelineCaller {
	if cs.hook == nil {
		r.Reject(errors.New("call on null client"))
		return nil
	}
	return cs.hook.Value().Recv(ctx, r)
}

// Client returns a client pointing at the most-resolved version of the snapshot.
func (cs ClientSnapshot) Client() Client {
	cursor := rc.NewRefInPlace(func(c *clientCursor) func() {
		*c = clientCursor{hook: mutex.New(cs.hook.AddRef())}
		c.compress()
		return c.Release
	})
	c := Client{client: &client{
		state: mutex.New(clientState{cursor: cursor, flow: newClientFlow(flowcontrol.NopLimiter)}),
	}}
	setupLeakReporting(c)
	return c
}

// Brand is the value returned from the ClientHook's Brand method.
// Returns the zero Brand if the receiver is the zero ClientSnapshot.
func (cs ClientSnapshot) Brand() Brand {
	if cs.hook == nil {
		return Brand{}
	}
	return cs.hook.Value().Brand()
}

// Return a the reference to the Metadata associated with this client hook.
// Callers may store whatever they need here.
func (cs ClientSnapshot) Metadata() *Metadata {
	return &cs.hook.Value().metadata
}

// Create a copy of the snapshot, with its own underlying reference.
func (cs ClientSnapshot) AddRef() ClientSnapshot {
	cs.hook = cs.hook.AddRef()
	setupLeakReporting(cs)
	return cs
}

// Release the reference to the hook. Release on a zero ClientSnapshot is a no-op.
func (cs *ClientSnapshot) Release() {
	if cs.hook == nil {
		return
	}

	cs.hook.Release()
}

// Shutdown is an alias for Release, to implement ClientHook.
func (cs *ClientSnapshot) Shutdown() {
	cs.Release()
}

func (cs *ClientSnapshot) Resolve1(ctx context.Context) error {
	var err error
	cs.hook, _, err = resolve1ClientHook(ctx, cs.hook)
	setupLeakReporting(*cs)
	return err
}

func (cs *ClientSnapshot) resolve1(ctx context.Context) (more bool, err error) {
	cs.hook, more, err = resolve1ClientHook(ctx, cs.hook)
	return
}

func (cs *ClientSnapshot) Resolve(ctx context.Context) error {
	var err error
	cs.hook, err = resolveClientHook(ctx, cs.hook)
	setupLeakReporting(*cs)
	return err
}

func resolveClientHook(ctx context.Context, h *rc.Ref[clientHook]) (_ *rc.Ref[clientHook], err error) {
	for {
		var more bool
		h, more, err = resolve1ClientHook(ctx, h)
		if !more || err != nil {
			return h, err
		}
	}
}

func resolve1ClientHook(ctx context.Context, h *rc.Ref[clientHook]) (_ *rc.Ref[clientHook], more bool, err error) {
	if !h.IsValid() {
		return h, false, nil
	}
	defer h.Release()

	r, ok := h.Value().resolution.Get()
	if !ok {
		return h.AddRef(), false, nil
	}

	resolvedCh := mutex.With1(r, func(s *resolveState) <-chan struct{} {
		return s.resolved
	})

	select {
	case <-resolvedCh:
		rh := mutex.With1(r, func(r *resolveState) *rc.Ref[clientHook] {
			return r.resolvedHook
		})
		if rh == nil {
			return nil, false, nil
		}
		return rh.AddRef(), true, nil
	case <-ctx.Done():
		return h.AddRef(), true, ctx.Err()
	}
}

// String returns a string that identifies this capability for debugging
// purposes.  Its format should not be depended on: in particular, it
// should not be used to compare clients.  Use IsSame to compare clients
// for equality.
func (c Client) String() string {
	if c.client == nil {
		return "<nil>"
	}
	h, resolved, released := c.startCall()
	defer h.Release()
	if released {
		return "<released client>"
	}
	if h == nil {
		return "<nil>"
	}
	var s string
	if resolved {
		s = "<client " + h.Value().ClientHook.String() + ">"
	} else {
		s = "<unresolved client " + h.Value().ClientHook.String() + ">"
	}
	return s
}

// Release releases a capability reference.  If this is the last
// reference to the capability, then the underlying resources associated
// with the capability will be released.
//
// Release has no effect if c has already been released, or if c is
// nil or resolved to null.
func (c Client) Release() {
	if c.client == nil {
		return
	}
	var limiter flowcontrol.FlowLimiter
	var releasers []func()
	var cursor *rc.Ref[clientCursor]
	var wake chan struct{}
	c.state.With(func(s *clientState) {
		if !s.released {
			s.released = true
			cursor = s.cursor
			if s.flow == nil {
				s.flow = newClientFlow(s.limiter)
			}
			limiter = s.flow.close()
			releasers = append(releasers, s.extraReleasers...)
			if s.stream.done == nil {
				s.stream.done = make(chan struct{})
			}
			wake = s.stream.done
		}
	})
	if cursor == nil {
		return
	}
	cursor.Release()
	if limiter != nil {
		limiter.Release()
	}
	close(wake)
	for _, f := range releasers {
		f()
	}
}

func (c Client) EncodeAsPtr(seg *Segment) Ptr {
	capId := seg.Message().CapTable().Add(c)
	return NewInterface(seg, capId).ToPtr()
}

func (Client) DecodeFromPtr(p Ptr) Client {
	return p.Interface().Client()
}

var _ TypeParam[Client] = Client{}

// isResolve reports whether the clientHook s belongs to is resolved.
func (s *resolveState) isResolved() bool {
	select {
	case <-s.resolved:
		return true
	default:
		return false
	}
}

var setupLeakReporting func(any) = func(any) {}

// SetClientLeakFunc sets a callback for reporting Clients that went
// out of scope without being released.  The callback is not guaranteed
// to be called and must be safe to call concurrently from multiple
// goroutines.  The exact format of the message is unspecified.
//
// SetClientLeakFunc must not be called after any calls to NewClient or
// NewPromisedClient.
func SetClientLeakFunc(clientLeakFunc func(msg string)) {
	setupLeakReporting = func(v any) {
		buf := bufferpool.Default.Get(1e6)
		n := runtime.Stack(buf, false)
		stack := string(buf[:n])
		bufferpool.Default.Put(buf)
		switch c := v.(type) {
		case Client:
			runtime.SetFinalizer(c.client, func(c *client) {
				released := mutex.With1(&c.state, func(c *clientState) bool {
					return c.released
				})
				if released {
					return
				}
				clientLeakFunc("leaked client created at:\n\n" + stack)
			})
		case ClientSnapshot:
			if !c.IsValid() {
				return
			}
			runtime.SetFinalizer(c.hook, func(c *rc.Ref[clientHook]) {
				if !c.IsValid() {
					return
				}
				clientLeakFunc("leaked client snapshot created at:\n\n" + stack)
			})
		default:
			panic("setupLeakReporting called on unrecognized type!")
		}
	}
}

// A ClientPromise resolves the identity of a client created by NewPromisedClient.
type clientPromise struct {
	// hook keeps settlement reachable while any client view remains live.
	// In particular, ClientSnapshot holds a clientHook without retaining
	// the original clientCursor.
	hook *rc.WeakRef[clientHook]

	// cursor is retained separately for best-effort path shortening.
	cursor *rc.WeakRef[clientCursor]
}

func (cp *clientPromise) Reject(err error) {
	cp.Fulfill(ErrorClient(err))
}

// Fulfill resolves the client promise to c.  After Fulfill returns,
// then all future calls to the client created by NewPromisedClient will
// be sent to c.  It is guaranteed that the hook passed to
// NewPromisedClient will be shut down after Fulfill returns, but the
// hook may have been shut down earlier if the client ran out of
// references.
func (cp *clientPromise) Fulfill(c Client) {
	dq := &deferred.Queue{}
	defer dq.Run()
	cp.fulfill(dq, c)
}

// fulfill is like Fulfill, except that it does not wait for outsanding calls
// to return answers or shut down the underlying hook; instead, it adds functions
// to do this to dq.
func (cp *clientPromise) fulfill(dq *deferred.Queue, c Client) {
	hook, ok := cp.hook.AddRef()
	if !ok {
		return
	}
	dq.Defer(hook.Release)

	// Obtain next client hook.
	var rh *rc.Ref[clientHook]
	if (c != Client{}) {
		h, _, released := c.startCall()
		if released {
			panic("ClientPromise.Fulfill with a released client")
		}
		rh = h
	}

	// Mark hook as resolved.  Edge publication is serialized with ancestry
	// checks so simultaneous fulfillments cannot each publish half of a cycle.
	publishClientPromiseResolution(hook, rh)

	if cursor, ok := cp.cursor.AddRef(); ok {
		dq.Defer(cursor.Release)
		cursor.Value().compress()
	}
}

// A WeakClient is a weak reference to a capability: it refers to a
// capability without preventing it from being shut down.  The zero
// value is a null reference.
type WeakClient struct {
	r *rc.WeakRef[clientCursor]
}

// AddRef creates a new Client that refers to the same capability as c
// as long as the capability hasn't already been shut down.
func (wc WeakClient) AddRef() (c Client, ok bool) {
	if wc.r == nil {
		return Client{}, true
	}
	cursor, ok := wc.r.AddRef()
	if !ok {
		return Client{}, false
	}
	c = Client{client: &client{state: mutex.New(clientState{cursor: cursor, flow: newClientFlow(flowcontrol.NopLimiter)})}}
	setupLeakReporting(c)
	return c, true
}

// A ClientHook represents a Cap'n Proto capability.  Application code
// should not pass around ClientHooks; applications should pass around
// Clients.  A ClientHook must be safe to use from multiple goroutines.
//
// Calls must be delivered to the capability in the order they are made.
// This guarantee is based on the concept of a capability acknowledging
// delivery of a call: this is specific to an implementation of ClientHook.
// A type that implements ClientHook must guarantee that if foo() then bar()
// is called on a client, then the capability acknowledging foo() happens
// before the capability observing bar().
//
// ClientHook is an internal interface.  Users generally SHOULD NOT supply
// their own implementations.
type ClientHook interface {
	// Send allocates space for parameters, calls s.PlaceArgs to fill out
	// the arguments, then starts executing a method, returning an answer
	// that will hold the result.  The hook must call s.PlaceArgs at most
	// once, and if it does call s.PlaceArgs, it must return before Send
	// returns.  The caller must call the returned release function when
	// it no longer needs the answer's data.
	//
	// Send is typically used when application code is making a call.
	Send(ctx context.Context, s Send) (*Answer, ReleaseFunc)

	// Recv starts executing a method with the referenced arguments
	// and places the result in a message controlled by the caller.
	// The hook will call r.ReleaseArgs when it no longer needs to
	// reference the parameters and use r.Returner to complete the method
	// call.  If Recv does not call r.Returner.Return before it returns,
	// then it must return a non-nil PipelineCaller.
	//
	// Recv is typically used when the RPC system has received a call.
	Recv(ctx context.Context, r Recv) PipelineCaller

	// Brand returns an implementation-specific value.  This can be used
	// to introspect and identify kinds of clients.
	Brand() Brand

	// Shutdown releases any resources associated with this capability.
	// The behavior of calling any methods on the receiver after calling
	// Shutdown is undefined. Shutdown must not interrupt any already
	// outstanding calls.
	Shutdown()

	// String formats the hook as a string (same as fmt.Stringer)
	String() string
}

// PreparedSend is the optional two-phase send extension used by Client's
// flow-control implementation. It is intended for internal hooks, not normal
// application implementations.
type PreparedSend interface {
	Size() uint64
	Commit(terminal func(flowcontrol.MessageOutcomeKind, error)) (*Answer, ReleaseFunc, error)
	Abort()
}

// ClientHookPreparer optionally prepares a send without enqueueing it.
type ClientHookPreparer interface {
	PrepareSend(context.Context, Send) (PreparedSend, error)
}

// PipelineCallerPreparer optionally prepares a pipelined send without enqueueing it.
type PipelineCallerPreparer interface {
	PreparePipelineSend(context.Context, []PipelineOp, Send) (PreparedSend, error)
}

// Send is the input to ClientHook.Send.
type Send struct {
	// Method must have InterfaceID and MethodID filled in.
	Method Method

	// PlaceArgs is a function that will be called at most once before Send
	// returns to populate the arguments for the RPC.  PlaceArgs may be nil.
	PlaceArgs func(Struct) error

	// ArgsSize specifies the size of the struct to pass to PlaceArgs.
	ArgsSize ObjectSize
}

// Recv is the input to ClientHook.Recv.
type Recv struct {
	// Method must have InterfaceID and MethodID filled in.
	Method Method

	// Args is the set of arguments for the RPC.
	Args Struct

	// ReleaseArgs is called after Args is no longer referenced.
	// Must not be nil. If called more than once, subsequent calls
	// must silently no-op.
	ReleaseArgs ReleaseFunc

	// Returner manages the results.
	Returner Returner
}

// AllocResults allocates a result struct.  It is the same as calling
// r.Returner.AllocResults(sz).
func (r Recv) AllocResults(sz ObjectSize) (Struct, error) {
	return r.Returner.AllocResults(sz)
}

// Return ends the method call successfully, releasing the arguments.
func (r Recv) Return() {
	r.ReleaseArgs()
	r.Returner.PrepareReturn(nil)
	r.Returner.Return()
}

// Reject ends the method call with an error, releasing the arguments.
func (r Recv) Reject(e error) {
	if e == nil {
		panic("Reject(nil)")
	}
	r.ReleaseArgs()
	r.Returner.PrepareReturn(e)
	r.Returner.Return()
}

// A Returner allocates and sends the results from a received
// capability method call.
type Returner interface {
	// AllocResults allocates the results struct that will be sent using
	// Return.  It can be called at most once, and only before calling
	// Return.  The struct returned by AllocResults must not be mutated
	// after Return is called, and may not be accessed after
	// ReleaseResults is called.
	AllocResults(sz ObjectSize) (Struct, error)

	// PrepareReturn finalizes the return message. The method call will
	// resolve successfully if e is nil, or otherwise it will return an
	// exception to the caller.
	//
	// PrepareReturn must be called once.
	//
	// After PrepareReturn is invoked, no goroutine may modify the message
	// containing the results.
	PrepareReturn(e error)

	// Return resolves the method call, using the results finalized in
	// PrepareReturn. Return must be called once.
	//
	// Return must wait for all ongoing pipelined calls to be delivered,
	// and after it returns, no new calls can be sent to the PipelineCaller
	// returned from Recv.
	Return()

	// ReleaseResults relinquishes the caller's access to the message
	// containing the results; once this is called the message may be
	// released or reused, and it is not safe to access.
	//
	// If AllocResults has not been called, then this is a no-op.
	ReleaseResults()
}

// A ReleaseFunc tells the RPC system that a parameter or result struct
// is no longer in use and may be reclaimed.  After the first call,
// subsequent calls to a ReleaseFunc do nothing.  A ReleaseFunc should
// not be called concurrently.
type ReleaseFunc func()

// A Method identifies a method along with an optional human-readable
// description of the method.
type Method struct {
	InterfaceID uint64
	MethodID    uint16

	// Canonical name of the interface.  May be empty.
	InterfaceName string
	// Method name as it appears in the schema.  May be empty.
	MethodName string
}

// String returns a formatted string containing the interface name or
// the method name if present, otherwise it uses the raw IDs.
// This is suitable for use in error messages and logs.
func (m *Method) String() string {
	buf := make([]byte, 0, 128)
	if m.InterfaceName == "" {
		buf = append(buf, '@', '0', 'x')
		buf = strconv.AppendUint(buf, m.InterfaceID, 16)
	} else {
		buf = append(buf, m.InterfaceName...)
	}
	buf = append(buf, '.')
	if m.MethodName == "" {
		buf = append(buf, '@')
		buf = strconv.AppendUint(buf, uint64(m.MethodID), 10)
	} else {
		buf = append(buf, m.MethodName...)
	}
	return string(buf)
}

type errorClient struct {
	e error
}

// ErrorClient returns a Client that always returns error e.
// An ErrorClient does not need to be released: it is a sentinel like a
// nil Client.
//
// The returned client's State() method returns a State with its
// Brand.Value set to e.
func ErrorClient(e error) Client {
	if e == nil {
		panic("ErrorClient(nil)")
	}

	// Avoid NewClient because it can set a finalizer.
	h := clientHook{
		ClientHook: errorClient{e},
		metadata:   *NewMetadata(),
	}
	cs := mutex.New(clientState{cursor: newClientCursor(h), flow: newClientFlow(flowcontrol.NopLimiter)})
	return Client{client: &client{state: cs}}
}

func (ec errorClient) Send(_ context.Context, s Send) (*Answer, ReleaseFunc) {
	return ErrorAnswer(s.Method, ec.e), func() {}
}

func (ec errorClient) Recv(_ context.Context, r Recv) PipelineCaller {
	r.Reject(ec.e)
	return nil
}

func (ec errorClient) Brand() Brand {
	return Brand{Value: ec.e}
}

func (ec errorClient) Shutdown() {
}

func (ec errorClient) String() string {
	return "errorClient{" + ec.e.Error() + "}"
}

var closedSignal = make(chan struct{})
