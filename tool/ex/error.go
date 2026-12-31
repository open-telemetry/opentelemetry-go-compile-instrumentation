// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0

package ex

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
)

// -----------------------------------------------------------------------------
// Extended Error Handling with Stack Traces
//
// These APIs provide an error handling framework that allows errors to carry
// stack trace information.
//
// The core usage pattern is to create an error with a stack trace at its origin
// This allows the error to be propagated up the call stack by simply returning
// it (return err), without needing to be re-wrapped at each level.
//
// While the simplest pattern is to return the error directly, you can also use
// Wrap or Wrapf at any point in the call chain to add more contextual information.
// This is useful when an intermediate function has valuable context that is not
// available at the error's origin.
//
// Create and wrap an error:
//
// 1. To wrap an existing error from a standard or third-party library, use Wrap
//    or Wrapf. This attaches a stack trace to the original error.
//
//    Example:
//    if err := some_lib.DoSomething(); err != nil {
//        return ex.Wrapf(err, "additional context for the error")
//    }
//    if err := some_lib.DoSomething(); err != nil {
//        return ex.Wrap(err)
//    }
//
// 2. To create a new error from scratch, use New or Newf. This generates a new
//    error with a stack trace at the point of creation.
//
//    Example:
//    if unexpected {
//        return ex.New("unexpected error")
//    }
//    if badValue {
//        return ex.Newf("bad value: %v", value)
//    }
//
// Terminate the program:
//
// Use Fatalf or Fatal to exit the program with an stackful error. It will print
// the error message and stack trace to the standard error output.

const (
	numSkipFrame = 4 // skip the {New,Newf,Wrap,Wrapf} caller
	modPrefix    = "go.opentelemetry.io/otelc/"
)

// stackfulError represents an error with stack trace information
type stackfulError struct {
	message string
	context bool
	frame   []string
	wrapped error
}

func (e *stackfulError) Error() string {
	if !e.context {
		return e.message
	}
	return strings.Join(e.messages(), "\n")
}

func (e *stackfulError) Unwrap() error { return e.wrapped }

// Collect only our own context layers, newest first. Stop at foreign
// wrappers so their text (including all branches of a join) stays intact.
func splitContext(err error) ([]string, error) {
	var messages []string
	for {
		e, ok := any(err).(*stackfulError)
		if !ok || !e.context {
			return messages, err
		}
		messages = append(messages, e.message)
		err = e.wrapped
	}
}

func (e *stackfulError) messages() []string {
	if !e.context {
		return []string{e.message}
	}
	messages, base := splitContext(e)
	messages = append(messages, base.Error())
	slices.Reverse(messages)
	return messages
}

func captureStack() []string {
	const initFrames = 30
	frameList := make([]string, 0)
	pcs := make([]uintptr, initFrames)
	n := runtime.Callers(numSkipFrame, pcs)
	if n == 0 {
		return frameList
	}
	pcs = pcs[:n]
	frames := runtime.CallersFrames(pcs)
	cnt := 0
	for {
		// more reports whether the *next* call returns a frame, not whether
		// this one did, so record before breaking or the last frame is lost.
		frame, more := frames.Next()
		fnName := strings.TrimPrefix(frame.Function, modPrefix)
		f := fmt.Sprintf("[%d] %s:%d %s", cnt, frame.File, frame.Line, fnName)
		frameList = append(frameList, f)
		cnt++
		if !more {
			break
		}
	}
	return frameList
}

// wrapOrCreate reuses the original stack without changing the input error.
func wrapOrCreate(previousErr error, format string, args ...any) error {
	if se, ok := errors.AsType[*stackfulError](previousErr); ok && se != nil {
		attach := fmt.Sprintf(format, args...)
		if attach == "" {
			return previousErr
		}
		return &stackfulError{
			message: attach,
			context: true,
			frame:   se.frame,
			wrapped: previousErr,
		}
	}
	// User defined error message + existing error message
	errMsg := fmt.Sprintf(format, args...)
	if previousErr != nil {
		errMsg = fmt.Sprintf("%s: %s", errMsg, previousErr.Error())
	}
	e := &stackfulError{
		message: errMsg,
		frame:   captureStack(),
		wrapped: previousErr,
	}
	return e
}

func Wrap(previousErr error) error {
	return wrapOrCreate(previousErr, "")
}

func Wrapf(previousErr error, format string, args ...any) error {
	return wrapOrCreate(previousErr, format, args...)
}

func New(message string) error {
	return wrapOrCreate(nil, "%s", message)
}

func Newf(format string, args ...any) error {
	return wrapOrCreate(nil, format, args...)
}

func Fatalf(format string, args ...any) {
	Fatal(Newf(format, args...))
}

// Join returns an error combining all non-nil errors in errs.
// It is a thin wrapper over errors.Join so callers need only import ex.
func Join(errs ...error) error {
	return errors.Join(errs...)
}

func printError(err error) {
	e := &stackfulError{}
	if errors.As(err, &e) {
		var sb strings.Builder
		for i, m := range e.messages() {
			_, _ = fmt.Fprintf(&sb, "[%d] %s\n", i, m)
		}
		_, _ = fmt.Fprintf(os.Stderr, "Error:\n%s\nStack:\n%s\n",
			sb.String(), strings.Join(e.frame, "\n"))
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "Error: %s\n", err.Error())
	}
}

// Report writes err to stderr in the same form Fatal uses, without exiting.
func Report(err error) {
	if err == nil {
		_, _ = fmt.Fprintln(os.Stderr, "Fatal error: unknown")
		return
	}

	type multiUnwrap interface {
		Unwrap() []error
	}
	messages, base := splitContext(err)
	if me, ok := base.(multiUnwrap); ok {
		// Context on a join applies to the whole group, not just its first error.
		for _, message := range slices.Backward(messages) {
			_, _ = fmt.Fprintln(os.Stderr, message)
		}
		for i, e := range me.Unwrap() {
			_, _ = fmt.Fprintf(os.Stderr, "--- error %d ---\n", i)
			printError(e)
		}
		return
	}

	printError(err)
}

func Fatal(err error) {
	Report(err)
	os.Exit(1)
}
