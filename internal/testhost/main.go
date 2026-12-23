// Command testhost runs a wasip1 test binary of this repository in Wasmtime
// against a fake of the canonical ABI's async built-ins, as `go test -exec`.
//
// The fake keeps one handle table for one component instance and traps where
// the canonical ABI does on the built-ins' misuse. The tests create and
// complete the subtasks and futures through the "testhost" imports.
package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"github.com/bytecodealliance/wasmtime-go/v46"
)

const (
	eventSubtask    = 1
	eventFutureRead = 4

	statusStarting        = 0
	statusStarted         = 1
	statusReturned        = 2
	statusStartCancelled  = 3
	statusReturnCancelled = 4

	copyBlocked   = -1
	copyCompleted = 0
	copyCancelled = 2
)

type kind string

const (
	waitableSet kind = "waitable set"
	subtask     kind = "subtask"
	future      kind = "future"
)

type entry struct {
	kind kind
	// set is the waitable set a waitable has joined, or 0.
	set int32
	// resolved is set while the end of a subtask or a future read has not been
	// delivered to the guest.
	resolved bool

	// status is the status of the call that created a subtask.
	status int32
	// returns records that a subtask returns its result when it is cancelled.
	returns bool
	// due is the time a clock wait ends, or 0 for other subtasks.
	due int64
	// delivered records that the guest knows that the subtask ended.
	delivered bool

	// written records that a future has its value, reading that a read is
	// blocked.
	written, reading bool
}

type host struct {
	table   map[int32]*entry
	context int32
}

func trap(format string, args ...any) {
	panic("trap: " + fmt.Sprintf(format, args...))
}

func (h *host) add(e *entry) int32 {
	handle := int32(1)
	for h.table[handle] != nil {
		handle++
	}
	h.table[handle] = e
	return handle
}

func (h *host) get(handle int32, k kind) *entry {
	e := h.table[handle]
	if e == nil || e.kind != k {
		trap("handle %d is not a %s", handle, k)
	}
	return e
}

func (h *host) newSubtask(status, returns int32) int32 {
	return status | h.add(&entry{kind: subtask, status: status, returns: returns != 0})<<4
}

func (h *host) waitUntil(due int64) int32 {
	return statusStarted | h.add(&entry{kind: subtask, status: statusStarted, due: due})<<4
}

func (h *host) join(handle, set int32) {
	e := h.table[handle]
	if e == nil || e.kind == waitableSet {
		trap("handle %d is not a waitable", handle)
	}
	if set != 0 {
		h.get(set, waitableSet)
	}
	e.set = set
}

func (h *host) dropSet(set int32) {
	h.get(set, waitableSet)
	for handle, e := range h.table {
		if e.set == set {
			trap("waitable set %d dropped with member %d", set, handle)
		}
	}
	delete(h.table, set)
}

// poll delivers the event of the member with the lowest handle.
func (h *host) poll(c *wasmtime.Caller, set, payload int32) int32 {
	h.get(set, waitableSet)
	first := int32(0)
	for handle, e := range h.table {
		if e.set == set && e.resolved && (first == 0 || handle < first) {
			first = handle
		}
	}
	if first == 0 {
		return 0
	}
	e := h.table[first]
	e.resolved = false
	event, code := int32(eventFutureRead), uint32(copyCompleted)
	if e.kind == subtask {
		event, code = eventSubtask, statusReturned
		e.delivered = true
	} else {
		e.reading = false
	}
	memory := c.GetExport("memory").Memory().UnsafeData(c)[payload:]
	binary.LittleEndian.PutUint32(memory, uint32(first))
	binary.LittleEndian.PutUint32(memory[4:], code)
	return event
}

// wait is poll after it lets the earliest clock wait of the set end if no
// member has an event. It returns 0 if nothing can resume the task.
func (h *host) wait(c *wasmtime.Caller, set, payload int32) int32 {
	if event := h.poll(c, set, payload); event != 0 {
		return event
	}
	var next *entry
	for _, e := range h.table {
		if e.set == set && e.due != 0 && (next == nil || e.due < next.due) {
			next = e
		}
	}
	if next == nil {
		return 0
	}
	next.resolved = true
	return h.poll(c, set, payload)
}

func (h *host) cancelSubtask(handle int32) int32 {
	e := h.get(handle, subtask)
	if e.delivered {
		trap("subtask %d cancelled after its end was delivered", handle)
	}
	if e.set != 0 {
		trap("subtask %d cancelled in a waitable set", handle)
	}
	e.delivered = true
	switch {
	case e.resolved || e.returns:
		e.resolved = false
		return statusReturned
	case e.status == statusStarting:
		return statusStartCancelled
	default:
		return statusReturnCancelled
	}
}

func (h *host) dropSubtask(handle int32) {
	if !h.get(handle, subtask).delivered {
		trap("subtask %d dropped before its end was delivered", handle)
	}
	delete(h.table, handle)
}

func (h *host) completeFuture(handle int32) {
	e := h.get(handle, future)
	e.written = true
	e.resolved = e.reading
}

func (h *host) readFuture(handle, _ int32) int32 {
	e := h.get(handle, future)
	if e.reading {
		trap("future %d read twice", handle)
	}
	if e.written {
		return copyCompleted
	}
	e.reading = true
	return copyBlocked
}

func (h *host) cancelRead(handle int32) int32 {
	e := h.get(handle, future)
	if !e.reading {
		trap("future %d has no read to cancel", handle)
	}
	if e.set != 0 {
		trap("future %d read cancelled in a waitable set", handle)
	}
	e.reading = false
	if e.resolved {
		e.resolved = false
		return copyCompleted
	}
	return copyCancelled
}

func (h *host) dropFuture(handle int32) {
	if h.get(handle, future).reading {
		trap("future %d dropped during a read", handle)
	}
	delete(h.table, handle)
}

func run(path string, args []string) error {
	h := &host{table: map[int32]*entry{}}
	engine := wasmtime.NewEngine()
	linker := wasmtime.NewLinker(engine)
	if err := linker.DefineWasi(); err != nil {
		return err
	}
	for _, f := range []struct {
		module, name string
		f            any
	}{
		{"wasi_snapshot_preview1", "adapter_monotonic_clock_set_paused", func(int32) {}},
		{"wasi:clocks/monotonic-clock@0.3.0", "[async-lower]wait-until", h.waitUntil},

		{"$root", "[waitable-set-new]", func() int32 { return h.add(&entry{kind: waitableSet}) }},
		{"$root", "[waitable-set-poll]", h.poll},
		{"$root", "[waitable-set-drop]", h.dropSet},
		{"$root", "[waitable-join]", h.join},
		{"$root", "[context-get-0]", func() int32 { return h.context }},
		{"$root", "[context-set-0]", func(v int32) { h.context = v }},
		{"$root", "[subtask-cancel]", h.cancelSubtask},
		{"$root", "[subtask-drop]", h.dropSubtask},

		{"testhost", "new-subtask", h.newSubtask},
		{"testhost", "resolve-subtask", func(handle int32) { h.get(handle, subtask).resolved = true }},
		{"testhost", "new-future", func() int32 { return h.add(&entry{kind: future}) }},
		{"testhost", "complete-future", h.completeFuture},
		{"testhost", "future-read", h.readFuture},
		{"testhost", "future-cancel-read", h.cancelRead},
		{"testhost", "future-drop-readable", h.dropFuture},
		{"testhost", "wait", h.wait},
		{"testhost", "live-handles", func() int32 { return int32(len(h.table)) }},
	} {
		if err := linker.FuncWrap(f.module, f.name, f.f); err != nil {
			return fmt.Errorf("%s %s: %w", f.module, f.name, err)
		}
	}

	wasi := wasmtime.NewWasiConfig()
	wasi.SetArgv(append([]string{path}, args...))
	wasi.InheritStdout()
	wasi.InheritStderr()
	store := wasmtime.NewStore(engine)
	store.SetWasi(wasi)
	module, err := wasmtime.NewModuleFromFile(engine, path)
	if err != nil {
		return err
	}
	instance, err := linker.Instantiate(store, module)
	if err != nil {
		return err
	}
	_, err = instance.GetFunc(store, "_start").Call(store)
	return err
}

func main() {
	err := run(os.Args[1], os.Args[2:])
	var exit *wasmtime.Error
	if errors.As(err, &exit) {
		if code, ok := exit.ExitStatus(); ok {
			os.Exit(int(code))
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
