package atomos

import (
	"encoding/json"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"weak"
)

// Cause preservation across kernel boundaries.
//
// *Error is a generated proto struct, so the original error a non-*Error
// value was converted from (by asError) cannot live in a struct field.
// Only setCause receives freshly allocated errors. Unwrap also receives static
// sentinels, which Go 1.24 cannot pass to weak.Make. Index by address, then
// verify the weak identity to guard against address reuse before cleanup.
type errorCause struct {
	owner weak.Pointer[Error]
	cause error
}

var errCauses sync.Map // uintptr -> *errorCause

func causeKey(err *Error) uintptr { return reflect.ValueOf(err).Pointer() }

func setCause(err *Error, cause error) *Error {
	if err == nil || cause == nil {
		return err
	}
	key := causeKey(err)
	entry := &errorCause{owner: weak.Make(err), cause: cause}
	errCauses.Store(key, entry)
	runtime.AddCleanup(err, func(old *errorCause) {
		errCauses.CompareAndDelete(key, old)
	}, entry)
	return err
}

func causeOf(err *Error) error {
	if err != nil {
		if v, ok := errCauses.Load(causeKey(err)); ok {
			entry := v.(*errorCause)
			if entry.owner.Value() == err {
				return entry.cause
			}
		}
	}
	return nil
}

// Unwrap returns the original error this *Error was converted from at a
// framework boundary (asError / WithStack), or nil for errors constructed
// inside the framework. It lets errors.Is / errors.As keep reaching the %w
// chains and sentinel targets of errors returned by handlers after they
// cross a framework call, e.g.:
//
//	_, err := atomID.SyncMessagingByName(caller, "Get", in)
//	if errors.Is(err, myapp.ErrNotFound) { ... }
//
// The association is process-local: it does not survive proto
// serialization (remote calls) or proto.Clone.
func (x *Error) Unwrap() error {
	return causeOf(x)
}

// WithStack converts err into a framework error when needed and records the
// caller as a hop in the error's trace, so the error reads like the ones
// the kernel produces itself. On the first hop it additionally captures the
// caller's Go stack (capped at 32 frames) as the creation-site trace;
// later hops record file:line only, like the kernel's AddStack calls.
//
// A non-*Error err keeps its identity as the unwrap cause, so errors.Is /
// errors.As against the caller's own sentinels keep working:
//
//	return atomos.WithStack(fmt.Errorf("load config: %w", errConfigGone), self)
//
// WithStack adds its hop to a fresh *Error and never mutates err itself, so
// package-level sentinels and errors shared with other owners remain unchanged.
func WithStack(err error, id SelfID, args ...any) error {
	e := asError(err)
	if e == nil {
		return nil
	}
	_, file, line, ok := runtime.Caller(1)
	if !ok {
		file, line = "???", 0
	}
	entry := &ErrorCallerInfo{
		Id:   SelfID2IDInfo(id),
		File: file,
		Line: uint32(line),
		Args: marshalCallArgs(args),
	}
	if len(e.CallStacks) == 0 {
		// First frame on this error: attach the full Go stack. Reuses the
		// PanicStack field (displayed as "GoStack" by Error when no panic
		// reason is set) to avoid a wire-format change.
		entry.PanicStack = renderGoStack(1, 32)
	}
	e.CallStacks = append(e.CallStacks, entry)
	return e
}

// marshalCallArgs JSON-encodes the non-nil pointer arguments AddStack-style
// callers attach to a hop. Shared by AddStack, AddPanicStack and WithStack.
func marshalCallArgs(args []any) []string {
	var argsBuf []string
	for _, arg := range args {
		if arg != nil && reflect.TypeOf(arg).Kind() == reflect.Pointer && !reflect.ValueOf(arg).IsNil() {
			buf, _ := json.Marshal(arg)
			argsBuf = append(argsBuf, string(buf))
		}
	}
	return argsBuf
}

// renderGoStack renders up to maxFrames stack frames starting skip levels
// above renderGoStack's caller (skip=1 starts at the caller of the function
// that called renderGoStack).
func renderGoStack(skip, maxFrames int) string {
	pcs := make([]uintptr, maxFrames)
	n := runtime.Callers(skip+2, pcs)
	if n == 0 {
		return ""
	}
	var builder strings.Builder
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if frame.File != "" {
			fmt.Fprintf(&builder, "%s\n\t%s:%d\n", frame.Function, frame.File, frame.Line)
		} else {
			fmt.Fprintf(&builder, "%s\n", frame.Function)
		}
		if !more {
			break
		}
	}
	return builder.String()
}
