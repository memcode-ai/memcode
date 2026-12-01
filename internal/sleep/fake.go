package sleep

import "sync"

// FakeInhibitor is a deterministic, concurrency-safe Inhibitor for unit tests.
// It tracks acquire/release counts, active state, peak concurrency, and allows
// simulating unsupported platforms or unexpected helper termination.
type FakeInhibitor struct {
	mu            sync.Mutex
	active        int
	maxConcurrent int
	acquires      int
	releases      int
	acquireErr    error
	cur           *fakeHold
	history       []bool
}

// NewFakeInhibitor returns a ready-to-use FakeInhibitor.
func NewFakeInhibitor() *FakeInhibitor {
	return &FakeInhibitor{}
}

type fakeHold struct {
	parent *FakeInhibitor
	done   chan struct{}
	once   sync.Once
}

func (f *FakeInhibitor) Acquire() (Hold, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.acquireErr != nil {
		return nil, f.acquireErr
	}
	f.acquires++
	f.active++
	if f.active > f.maxConcurrent {
		f.maxConcurrent = f.active
	}
	f.history = append(f.history, true)
	h := &fakeHold{parent: f, done: make(chan struct{})}
	f.cur = h
	return h, nil
}

func (h *fakeHold) Release() error {
	h.once.Do(func() {
		h.parent.mu.Lock()
		h.parent.releases++
		if h.parent.active > 0 {
			h.parent.active--
		}
		if h.parent.cur == h {
			h.parent.cur = nil
		}
		h.parent.history = append(h.parent.history, false)
		h.parent.mu.Unlock()
		close(h.done)
	})
	return nil
}

func (h *fakeHold) Done() <-chan struct{} { return h.done }

// Active reports whether an assertion is currently held.
func (f *FakeInhibitor) Active() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.active > 0
}

// AcquireCount returns total successful Acquire calls.
func (f *FakeInhibitor) AcquireCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.acquires
}

// ReleaseCount returns total Release calls.
func (f *FakeInhibitor) ReleaseCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.releases
}

// MaxConcurrent returns the maximum number of simultaneously active holds.
func (f *FakeInhibitor) MaxConcurrent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxConcurrent
}

// History returns a copy of Acquire (true) and Release (false) transitions in order.
func (f *FakeInhibitor) History() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.history))
	copy(out, f.history)
	return out
}

// SetError configures Acquire to fail with err (pass nil to clear).
func (f *FakeInhibitor) SetError(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquireErr = err
}

// SimulateUnexpectedExit simulates the OS helper process crashing while held.
func (f *FakeInhibitor) SimulateUnexpectedExit() {
	f.mu.Lock()
	cur := f.cur
	f.mu.Unlock()
	if cur != nil {
		_ = cur.Release()
	}
}
