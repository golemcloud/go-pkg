//go:build wasip1

package async_test

// The tests run the task callback against the fake host in internal/testhost,
// which traps on misuse of a handle, such as a second drop. `just test` runs
// them.

import (
	"context"
	"runtime"
	"testing"
	"unsafe"

	witAsync "go.bytecodealliance.org/pkg/wit/async"
	witRuntime "go.bytecodealliance.org/pkg/wit/runtime"
	witTypes "go.bytecodealliance.org/pkg/wit/types"
)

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
