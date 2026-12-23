//go:build wasip1

package async_test

// The tests run the task callback against the fake host in internal/testhost,
// which traps on misuse of a handle, such as a second drop. `just test` runs
// them.

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
	"unsafe"

	witAsync "go.bytecodealliance.org/pkg/wit/async"
	witRuntime "go.bytecodealliance.org/pkg/wit/runtime"
	witTypes "go.bytecodealliance.org/pkg/wit/types"
)

// newSubtask returns the result of an async import call in status. If returns is
// set, the subtask returns its result when it is cancelled.
//
//go:wasmimport testhost new-subtask
func newSubtask(status uint32, returns bool) uint32

//go:wasmimport testhost resolve-subtask
func resolveSubtask(handle uint32)

//go:wasmimport testhost new-future
func newFuture() int32

//go:wasmimport testhost complete-future
func completeFuture(handle int32)

//go:wasmimport testhost future-read
func futureRead(handle int32, item unsafe.Pointer) uint32

//go:wasmimport testhost future-cancel-read
func futureCancelRead(handle int32) uint32

//go:wasmimport testhost future-drop-readable
func futureDropReadable(handle int32)

//go:wasmimport testhost wait
func hostWait(waitableSet uint32, eventPayload unsafe.Pointer) uint32

//go:wasmimport testhost live-handles
func liveHandles() uint32

var futureVtable = &witTypes.FutureVtable[witTypes.Unit]{
	Align:        1,
	Read:         futureRead,
	CancelRead:   futureCancelRead,
	DropReadable: futureDropReadable,
}

// resume does what the host does with a callback code that is not EXIT.
func resume(t *testing.T, code uint32) uint32 {
	t.Helper()
	if code == witAsync.CALLBACK_CODE_YIELD {
		return witAsync.Callback(witAsync.EVENT_NONE, 0, 0)
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	payload := witRuntime.Allocate(&pinner, 8, 4)
	event := hostWait(code>>4, payload)
	if event == witAsync.EVENT_NONE {
		t.Fatal("the task waits and nothing can resume it")
	}
	p := unsafe.Slice((*uint32)(payload), 2)
	return witAsync.Callback(event, p[0], p[1])
}

// finish resumes the task until it exits, and checks that it dropped every
// handle.
func finish(t *testing.T, code uint32) {
	t.Helper()
	for code != witAsync.CALLBACK_CODE_EXIT {
		code = resume(t, code)
	}
	if n := liveHandles(); n != 0 {
		t.Fatalf("%d handles left after the task exited", n)
	}
}

func TestWeakObservationReachesYieldingTask(t *testing.T) {
	for _, blocked := range []bool{true, false} {
		name := "read completes at once"
		if blocked {
			name = "read blocks"
		}
		t.Run(name, func(t *testing.T) {
			yields := 0
			finish(t, witAsync.Run(func() {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				future := newFuture()
				if !blocked {
					completeFuture(future)
				}
				witTypes.MakeFutureReader(futureVtable, future).ObserveWeak(func(witTypes.Unit) { cancel() })
				// The first yield has nothing to deliver.
				witAsync.Yield()
				if blocked {
					completeFuture(future)
				}
				for ctx.Err() == nil && yields < 100 {
					witAsync.Yield()
					yields++
				}
				if ctx.Err() == nil {
					t.Errorf("the completed future was not delivered in %d yields", yields)
				}
				witAsync.Yield()
			}))
		})
	}
}

func TestSubtaskReturnsBeforeCancellation(t *testing.T) {
	finish(t, witAsync.Run(func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		call := newSubtask(witAsync.STATUS_STARTED, false)
		go resolveSubtask(call >> 4)
		status, err := witAsync.SubtaskWaitContext(ctx, call)
		if status != witAsync.STATUS_RETURNED || err != nil {
			t.Errorf("got status %d, error %v", status, err)
		}
	}))
}

func checkCancelled(t *testing.T, status uint32, err error, wantStatus uint32, wantConsumed bool, wantCause error) {
	t.Helper()
	if status != wantStatus {
		t.Errorf("got status %d, want %d", status, wantStatus)
	}
	var cancelled *witAsync.CallCancelled
	if !errors.As(err, &cancelled) {
		t.Fatalf("got error %v, want a CallCancelled", err)
	}
	if cancelled.InputsConsumed != wantConsumed {
		t.Errorf("got InputsConsumed %v, want %v", cancelled.InputsConsumed, wantConsumed)
	}
	if cancelled.Cause != wantCause {
		t.Errorf("got cause %v, want %v", cancelled.Cause, wantCause)
	}
}

var terminals = []struct {
	name     string
	status   uint32
	returns  bool
	resolved bool
	terminal uint32
	consumed bool
}{
	{"START_CANCELLED", witAsync.STATUS_STARTING, false, false, witAsync.STATUS_START_CANCELLED, false},
	{"RETURN_CANCELLED", witAsync.STATUS_STARTED, false, false, witAsync.STATUS_RETURN_CANCELLED, true},
	{"RETURNED in answer to the cancel", witAsync.STATUS_STARTED, true, false, witAsync.STATUS_RETURNED, true},
	// The host has resolved the subtask but has not delivered its event.
	{"RETURNED before the cancel", witAsync.STATUS_STARTED, false, true, witAsync.STATUS_RETURNED, true},
}

func TestCancellationDuringWait(t *testing.T) {
	for _, tt := range terminals {
		t.Run(tt.name, func(t *testing.T) {
			finish(t, witAsync.Run(func() {
				ctx, cancel := context.WithCancelCause(context.Background())
				call := newSubtask(tt.status, tt.returns)
				go func() {
					if tt.resolved {
						resolveSubtask(call >> 4)
					}
					cancel(errors.New("not reported"))
				}()
				status, err := witAsync.SubtaskWaitContext(ctx, call)
				checkCancelled(t, status, err, tt.terminal, tt.consumed, context.Canceled)
			}))
		})
	}
}

func TestCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tt := range terminals {
		t.Run(tt.name, func(t *testing.T) {
			finish(t, witAsync.Run(func() {
				call := newSubtask(tt.status, tt.returns)
				if tt.resolved {
					resolveSubtask(call >> 4)
				}
				status, err := witAsync.SubtaskWaitContext(ctx, call)
				checkCancelled(t, status, err, tt.terminal, tt.consumed, context.Canceled)
			}))
		})
	}
	t.Run("call that returned at once", func(t *testing.T) {
		finish(t, witAsync.Run(func() {
			status, err := witAsync.SubtaskWaitContext(ctx, witAsync.STATUS_RETURNED)
			if status != witAsync.STATUS_RETURNED || err != nil {
				t.Errorf("got status %d, error %v", status, err)
			}
		}))
	})
}

func TestDeadline(t *testing.T) {
	var ctx context.Context
	code := witAsync.Run(func() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		call := newSubtask(witAsync.STATUS_STARTED, false)
		status, err := witAsync.SubtaskWaitContext(ctx, call)
		checkCancelled(t, status, err, witAsync.STATUS_RETURN_CANCELLED, true, context.DeadlineExceeded)
	})
	if ctx.Err() != nil {
		t.Error("the context ended before the host reached the deadline")
	}
	finish(t, code)
}

func TestExitEndsPendingWeakRead(t *testing.T) {
	for _, completed := range []bool{false, true} {
		name := "future pending"
		if completed {
			name = "future completed but not delivered"
		}
		t.Run(name, func(t *testing.T) {
			notified := false
			code := witAsync.Run(func() {
				future := newFuture()
				witTypes.MakeFutureReader(futureVtable, future).ObserveWeak(func(witTypes.Unit) { notified = true })
				if completed {
					completeFuture(future)
				}
			})
			if code != witAsync.CALLBACK_CODE_EXIT {
				t.Errorf("got callback code %#x: the weak read kept the finished export alive", code)
			}
			finish(t, code)
			if notified {
				t.Error("the read that the exit cancelled was delivered")
			}
		})
	}
}

func TestAwaitedWeakReadKeepsUnfinishedExportAlive(t *testing.T) {
	future := newFuture()
	finished := false
	code := witAsync.Run(func() {
		ctx, cancel := context.WithCancel(context.Background())
		reader := witTypes.MakeFutureReader(futureVtable, future)
		reader.ObserveWeak(func(witTypes.Unit) { cancel() })
		reader.KeepAlive()
		<-ctx.Done()
		finished = true
	})
	if code&0xF != witAsync.CALLBACK_CODE_WAIT {
		t.Fatalf("got callback code %#x, want WAIT", code)
	}
	completeFuture(future)
	finish(t, code)
	if !finished {
		t.Error("the export exited before its closure returned")
	}
}

// A closure that blocks forever must exit without a result, which the host
// reports, unless something can wait for the weak read.
func TestWeakReadDoesNotHideDeadlock(t *testing.T) {
	code := witAsync.Run(func() {
		witTypes.MakeFutureReader(futureVtable, newFuture()).ObserveWeak(func(witTypes.Unit) {})
		<-make(chan struct{})
	})
	if code != witAsync.CALLBACK_CODE_EXIT {
		t.Fatalf("got callback code %#x, want EXIT", code)
	}
	finish(t, code)
}

// keepAliveContext keeps its export alive once something asks for Done.
type keepAliveContext struct {
	context.Context
	keepAlive func()
}

func (c keepAliveContext) Done() <-chan struct{} {
	c.keepAlive()
	return c.Context.Done()
}

func TestSubtaskWaitDoesNotKeepWeakReadAlive(t *testing.T) {
	var subtask uint32
	code := witAsync.Run(func() {
		ctx, cancel := context.WithCancel(context.Background())
		reader := witTypes.MakeFutureReader(futureVtable, newFuture())
		reader.ObserveWeak(func(witTypes.Unit) { cancel() })
		status := newSubtask(witAsync.STATUS_STARTED, false)
		subtask = status >> 4
		if _, err := witAsync.SubtaskWaitContext(keepAliveContext{ctx, reader.KeepAlive}, status); err != nil {
			t.Errorf("the subtask returned, but the wait failed: %v", err)
		}
		<-make(chan struct{})
	})
	if code&0xF != witAsync.CALLBACK_CODE_WAIT {
		t.Fatalf("got callback code %#x, want WAIT for the subtask", code)
	}
	resolveSubtask(subtask)
	code = resume(t, code)
	if code != witAsync.CALLBACK_CODE_EXIT {
		t.Fatalf("got callback code %#x: the finished subtask wait kept the export alive", code)
	}
	finish(t, code)
}
