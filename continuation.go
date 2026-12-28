package atomos

import (
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
)

// Then defers a handler's reply until a second actor responds. Return its two
// results directly from the handler. The continuation runs as a new turn on
// the original mailbox. Check any application invariants that may have changed
// between turns. Expiry and shutdown fail the reply without running resume.
// The target must be a framework ID (or the ID embedded in a generated client).
func Then[T, R proto.Message](target ID, method string, request proto.Message, timeout time.Duration, resume func(T, error) (R, error)) (R, error) {
	var zero R
	if target == nil || resume == nil || method == "" || timeout <= 0 {
		return zero, NewError(ErrCodeAtomosInvalidArguments, "Then requires a target, method, positive timeout and continuation")
	}
	return zero, &continuation{target: target, method: method, input: proto.Clone(request), timeout: timeout, resume: func(out proto.Message, err error) (proto.Message, error) {
		var value T
		if out != nil {
			v, ok := out.(T)
			if !ok {
				return nil, NewError(ErrCodeMessageReplyTypeInvalid, "unexpected continuation reply")
			}
			value = v
		}
		return resume(value, err)
	}}
}

// The generated handler signature already returns (typed reply,error).
// Intercept this internal marker before framework error conversion.
type continuation struct {
	target  ID
	method  string
	input   proto.Message
	timeout time.Duration
	resume  func(proto.Message, error) (proto.Message, error)
}

func (*continuation) Error() string {
	return "deferred reply must be returned directly from an actor handler"
}

// Use the existing callback registry for exactly one completion claim, including
// cancellation on halt. Capture only this send's registration, never a global ID.
const continuationBit uint64 = 1 << 63

type continuationCaller struct {
	ID
	owner        *BaseAtomos
	registration uint64
}

func (c *continuationCaller) asyncSet(cb func(proto.Message, error)) (uint64, uint64) {
	startup, id := c.owner.registerCallback(cb, continuationBit)
	c.registration = id
	return startup, id
}
func (c *continuationCaller) asyncPop(id uint64) func(proto.Message, error) {
	return c.owner.asyncPop(id)
}
func (c *continuationCaller) asyncCallback(from ID, name string, startup, id uint64, msg proto.Message, err error) {
	c.owner.PushAsyncMessageCallback(from, name, startup, id, msg, err)
}
func (c *continuationCaller) getGoID() uint64 { return c.owner.GetGoID() }

func (a *BaseAtomos) startContinuation(c *continuation, reply func(proto.Message, *Error)) {
	started := a.process.getClock().Now()
	caller := &continuationCaller{ID: a.impl, owner: a}
	var once sync.Once
	finish := func(out proto.Message, err error) { once.Do(func() { reply(proto.Clone(out), asError(err)) }) }
	// A target whose spawn aborts can deliver a failure during dispatch.
	var timerMu sync.Mutex
	var completed bool
	var timer Timer
	defer func() {
		if recover() != nil {
			a.asyncPop(caller.registration)
			finish(nil, NewError(ErrCodeFrameworkRecoverFromPanic, "continuation dispatch panicked"))
		}
	}()
	err := c.target.AsyncMessagingByName(caller, c.method, c.input, func(out proto.Message, err error) {
		timerMu.Lock()
		completed = true
		if timer != nil {
			timer.Stop()
		}
		timerMu.Unlock()
		if CodeOf(err) == ErrCodeAsyncCallbackCancelledByHalt || a.process.executing() != a {
			finish(nil, err)
			return
		}
		defer func() {
			if recover() != nil {
				finish(nil, NewError(ErrCodeFrameworkRecoverFromPanic, "continuation panicked"))
			}
		}()
		result, failure := c.resume(out, err)
		finish(result, failure)
	})
	if err != nil {
		finish(nil, err)
		return
	}
	if caller.registration == 0 {
		finish(nil, NewError(ErrCodeFrameworkIncorrectUsage, "continuation requires callback registration"))
		return
	}
	timerMu.Lock()
	defer timerMu.Unlock()
	if completed {
		return
	}
	timer = a.process.getClock().AfterFunc(c.timeout-a.process.getClock().Now().Sub(started), func() {
		if a.asyncPop(caller.registration) != nil {
			finish(nil, NewError(ErrCodeAtomosPushTimeoutHandling, "continuation deadline exceeded"))
		}
	})
}
