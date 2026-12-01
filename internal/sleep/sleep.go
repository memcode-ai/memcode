// Package sleep coordinates session-level idle system sleep prevention across
// macOS, Linux, and Windows.
//
// Design invariants:
//   - One shared OS assertion per session (never one subprocess per tool or subagent).
//   - Idle system sleep is inhibited while display sleep remains allowed.
//   - Explicit user sleep, lid closure, and shutdown are never overridden.
//   - Work is tracked as a tree of leases: an active leaf (no open child leases and
//     not waiting on user input) keeps the assertion held continuously across task
//     transitions, compaction, tool batches, subagents, and continuations.
//   - When all qualifying work finishes, is cancelled, or blocks solely on user
//     input, the assertion is released immediately.
package sleep

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ErrUnsupported indicates the host platform or environment cannot create an
// idle-sleep assertion (treated gracefully as a silent no-op).
var ErrUnsupported = errors.New("sleep prevention unsupported on this platform")

// Mode configures when idle system sleep prevention is permitted.
type Mode string

const (
	ModeAC     Mode = "ac"     // Default: inhibit idle sleep on AC / mains power only.
	ModeAlways Mode = "always" // Inhibit idle sleep on both AC and battery power.
	ModeOff    Mode = "off"    // Explicitly disabled: never inhibit sleep.
)

// ParseMode normalizes a configuration or environment string into a Mode.
// Empty defaults to ModeAC. Returns ok=false for unrecognized values (falling
// back to ModeAC so a config typo never prevents startup).
func ParseMode(raw string) (Mode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "ac", "ac-only", "ac_only", "plugged":
		return ModeAC, true
	case "always", "battery", "on", "true", "1", "both":
		return ModeAlways, true
	case "off", "never", "disabled", "disable", "false", "0", "none":
		return ModeOff, true
	default:
		return ModeAC, false
	}
}

// PowerSource describes the host's current power supply state.
type PowerSource int

const (
	PowerUnknown PowerSource = iota // Desktop / VM / host without battery telemetry (treated as mains).
	PowerAC                         // Running on AC / mains power.
	PowerBattery                    // Discharging from battery or UPS backup.
)

func (p PowerSource) String() string {
	switch p {
	case PowerAC:
		return "ac"
	case PowerBattery:
		return "battery"
	default:
		return "unknown"
	}
}

// Hold represents one acquired OS-level idle-sleep assertion.
type Hold interface {
	// Release drops the OS assertion and reaps any backing process/handle.
	Release() error
	// Done returns an optional channel closed if the assertion terminates unexpectedly.
	Done() <-chan struct{}
}

// Inhibitor acquires OS-level idle-sleep assertions.
type Inhibitor interface {
	Acquire() (Hold, error)
}

type noopInhibitor struct{}

func (noopInhibitor) Acquire() (Hold, error) { return nil, ErrUnsupported }

const defaultPowerPollInterval = 15 * time.Second

// Options configures a session-level Controller.
type Options struct {
	// Inhibitor overrides the OS backend (e.g. FakeInhibitor in unit tests).
	// When nil, production uses the native OS backend and `go test` uses a no-op
	// backend so unrelated test suites never spawn OS power helpers.
	Inhibitor Inhibitor
	// Power overrides host AC/battery detection. Defaults to platform detection.
	Power func() PowerSource
	// Mode sets the initial mode ("" defaults to ModeAC).
	Mode Mode
	// PollInterval controls how often AC/battery transitions are re-checked while
	// work is active in ModeAC. Zero uses 15s; negative disables polling.
	PollInterval time.Duration
	// OnChange is invoked (outside locks) whenever Active() transitions.
	OnChange func(active bool)
}

// NewPlatformInhibitor returns the current OS's native sleep inhibitor.
func NewPlatformInhibitor() Inhibitor { return newPlatformInhibitor() }

// DetectPowerSource queries the current OS's power supply state.
func DetectPowerSource() PowerSource { return platformPowerSource() }

type leaseKey struct{}

type lease struct {
	ctrl     *Controller
	id       uint64
	kind     string
	parent   *lease
	children int
	waiting  int
	closed   bool
}

// Controller manages one shared sleep assertion across concurrent work leases.
type Controller struct {
	opMu         sync.Mutex // serializes Acquire/Release/Power OS transitions
	mu           sync.Mutex // guards leases, mode, hold, pollStop, closed
	inhibitor    Inhibitor
	powerFn      func() PowerSource
	pollInterval time.Duration
	mode         Mode
	closed       bool
	nextID       uint64
	leases       map[uint64]*lease
	hold         Hold
	pollStop     chan struct{}
	onChange     func(active bool)
}

// NewController constructs a session-level sleep prevention controller.
func NewController(opts Options) *Controller {
	inh := opts.Inhibitor
	if inh == nil {
		if testing.Testing() {
			inh = noopInhibitor{}
		} else {
			inh = newPlatformInhibitor()
		}
	}
	pwr := opts.Power
	if pwr == nil {
		pwr = platformPowerSource
	}
	mode := opts.Mode
	if mode == "" {
		mode = ModeAC
	} else if parsed, ok := ParseMode(string(mode)); ok {
		mode = parsed
	} else {
		mode = ModeAC
	}
	poll := opts.PollInterval
	if poll == 0 {
		poll = defaultPowerPollInterval
	}
	return &Controller{
		inhibitor:    inh,
		powerFn:      pwr,
		pollInterval: poll,
		mode:         mode,
		leases:       make(map[uint64]*lease),
		onChange:     opts.OnChange,
	}
}

// Active reports whether an OS sleep assertion is currently held.
func (c *Controller) Active() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	active := c.hold != nil && !c.closed
	c.mu.Unlock()
	return active
}

// HasActiveWork reports whether qualifying work is currently running and not
// blocked solely on user input (regardless of OS support or AC/battery state).
func (c *Controller) HasActiveWork() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	w := c.hasActiveWorkLocked()
	c.mu.Unlock()
	return w
}

// Mode returns the controller's current sleep-prevention mode.
func (c *Controller) Mode() Mode {
	if c == nil {
		return ModeOff
	}
	c.mu.Lock()
	m := c.mode
	c.mu.Unlock()
	return m
}

// SetMode updates the sleep-prevention mode and immediately reconciles the OS assertion.
func (c *Controller) SetMode(mode Mode) {
	if c == nil {
		return
	}
	parsed, _ := ParseMode(string(mode))
	c.mu.Lock()
	changed := c.mode != parsed
	c.mode = parsed
	c.mu.Unlock()
	if changed {
		c.syncState(true)
	}
}

// SetOnChange registers or replaces the state-change observer callback.
func (c *Controller) SetOnChange(fn func(active bool)) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.onChange = fn
	c.mu.Unlock()
}

// Configure updates the controller's backend, power probe, mode, or poll interval
// in-place while preserving existing observers and open leases (releasing any
// prior hold before switching backends). Primarily used for deterministic tests.
func (c *Controller) Configure(opts Options) {
	if c == nil {
		return
	}
	c.opMu.Lock()
	c.mu.Lock()
	oldHold := c.hold
	c.hold = nil
	if opts.Inhibitor != nil {
		c.inhibitor = opts.Inhibitor
	}
	if opts.Power != nil {
		c.powerFn = opts.Power
	}
	if opts.Mode != "" {
		if parsed, ok := ParseMode(string(opts.Mode)); ok {
			c.mode = parsed
		}
	}
	if opts.PollInterval != 0 {
		c.pollInterval = opts.PollInterval
	}
	if opts.OnChange != nil {
		c.onChange = opts.OnChange
	}
	c.managePollLocked(false)
	c.mu.Unlock()
	if oldHold != nil {
		_ = oldHold.Release()
	}
	c.opMu.Unlock()

	c.syncState(true)
}

// RefreshPower re-evaluates AC/battery state immediately (used by tests and power hooks).
func (c *Controller) RefreshPower() {
	if c == nil {
		return
	}
	c.syncState(true)
}

// HasLease reports whether ctx carries an open lease belonging to c.
func (c *Controller) HasLease(ctx context.Context) bool {
	if c == nil || ctx == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.openLeaseFromCtxLocked(ctx) != nil
}

// BeginWork starts a work lease attached to any enclosing lease on ctx, returning
// a derived context carrying the new lease and an idempotent release function.
func (c *Controller) BeginWork(ctx context.Context, kind string) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return ctx, func() {}
	}
	return c.beginLease(ctx, kind, true)
}

// BeginRootWork starts an independent root lease (not attached to any parent lease
// on ctx), suitable for background monitors or schedulers whose lifetime is
// independent of the caller's stack frame.
func (c *Controller) BeginRootWork(ctx context.Context, kind string) (context.Context, func()) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c == nil {
		return ctx, func() {}
	}
	return c.beginLease(ctx, kind, false)
}

func (c *Controller) beginLease(ctx context.Context, kind string, inheritParent bool) (context.Context, func()) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ctx, func() {}
	}
	prevWant := c.hasActiveWorkLocked()
	var parent *lease
	if inheritParent {
		parent = c.openLeaseFromCtxLocked(ctx)
	}
	c.nextID++
	l := &lease{
		ctrl:   c,
		id:     c.nextID,
		kind:   kind,
		parent: parent,
	}
	if parent != nil {
		parent.children++
	}
	c.leases[l.id] = l
	nowWant := c.hasActiveWorkLocked()
	c.mu.Unlock()

	if prevWant != nowWant {
		c.syncState(false)
	}

	var once sync.Once
	end := func() {
		once.Do(func() { c.endLease(l) })
	}
	return context.WithValue(ctx, leaseKey{}, l), end
}

func (c *Controller) endLease(l *lease) {
	c.mu.Lock()
	if l.closed || c.closed {
		l.closed = true
		c.mu.Unlock()
		return
	}
	prevWant := c.hasActiveWorkLocked()
	l.closed = true
	delete(c.leases, l.id)
	// Maintain exact tree invariants even if a parent lease closes before a child:
	// reparent any still-open direct children to l.parent.
	if l.parent != nil && !l.parent.closed {
		l.parent.children--
	}
	for _, other := range c.leases {
		if other.parent == l {
			other.parent = l.parent
			if l.parent != nil && !l.parent.closed {
				l.parent.children++
			}
		}
	}
	nowWant := c.hasActiveWorkLocked()
	c.mu.Unlock()

	if prevWant != nowWant {
		c.syncState(false)
	}
}

// BeginUserWait marks the active lease on ctx as blocked waiting for user input.
// If no other non-waiting leaf lease exists (e.g. no concurrent tool, subagent, or
// monitor is running), sleep prevention releases immediately until the returned
// function is called.
func (c *Controller) BeginUserWait(ctx context.Context) func() {
	if c == nil || ctx == nil {
		return func() {}
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return func() {}
	}
	l := c.openLeaseFromCtxLocked(ctx)
	if l == nil {
		c.mu.Unlock()
		return func() {}
	}
	prevWant := c.hasActiveWorkLocked()
	l.waiting++
	nowWant := c.hasActiveWorkLocked()
	c.mu.Unlock()

	if prevWant != nowWant {
		c.syncState(false)
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if l.closed || c.closed {
				c.mu.Unlock()
				return
			}
			prev := c.hasActiveWorkLocked()
			if l.waiting > 0 {
				l.waiting--
			}
			now := c.hasActiveWorkLocked()
			c.mu.Unlock()
			if prev != now {
				c.syncState(false)
			}
		})
	}
}

// ReleaseAll drops all open leases (e.g. on session EndChat) while keeping the
// controller usable if a fresh session starts on the same instance (e.g. /clear).
func (c *Controller) ReleaseAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	for _, l := range c.leases {
		l.closed = true
	}
	clear(c.leases)
	c.managePollLocked(false)
	c.mu.Unlock()

	c.syncState(false)
}

// Close permanently shuts down the controller and synchronously releases any held
// OS assertion. Safe to call multiple times.
func (c *Controller) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	for _, l := range c.leases {
		l.closed = true
	}
	clear(c.leases)
	c.managePollLocked(false)
	c.mu.Unlock()

	c.syncState(false)
}

func (c *Controller) openLeaseFromCtxLocked(ctx context.Context) *lease {
	if ctx == nil {
		return nil
	}
	l, _ := ctx.Value(leaseKey{}).(*lease)
	for l != nil && (l.ctrl != c || l.closed) {
		if l.ctrl != c {
			return nil
		}
		l = l.parent
	}
	return l
}

func (c *Controller) hasActiveWorkLocked() bool {
	if c.closed {
		return false
	}
	for _, l := range c.leases {
		if l.children == 0 && l.waiting == 0 {
			return true
		}
	}
	return false
}

func (c *Controller) managePollLocked(enable bool) {
	if !enable || c.pollInterval <= 0 {
		if c.pollStop != nil {
			close(c.pollStop)
			c.pollStop = nil
		}
		return
	}
	if c.pollStop != nil {
		return
	}
	stop := make(chan struct{})
	c.pollStop = stop
	interval := c.pollInterval
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				c.syncState(true)
			}
		}
	}()
}

func (c *Controller) powerSource() PowerSource {
	if c.powerFn == nil {
		return PowerUnknown
	}
	return c.powerFn()
}

func (c *Controller) syncState(recheckPower bool) {
	c.opMu.Lock()
	defer c.opMu.Unlock()

	c.mu.Lock()
	want := c.hasActiveWorkLocked()
	mode := c.mode
	closed := c.closed
	curHold := c.hold
	c.managePollLocked(want && !closed && mode == ModeAC)
	c.mu.Unlock()

	onBattery := false
	if want && !closed && mode == ModeAC && (curHold == nil || recheckPower) {
		onBattery = c.powerSource() == PowerBattery
	}

	c.mu.Lock()
	want = c.hasActiveWorkLocked()
	mode = c.mode
	closed = c.closed
	curHold = c.hold
	c.managePollLocked(want && !closed && mode == ModeAC)
	shouldHold := want && !closed && mode != ModeOff && !(mode == ModeAC && onBattery)

	if !shouldHold {
		if curHold == nil {
			c.mu.Unlock()
			return
		}
		c.hold = nil
		onChange := c.onChange
		c.mu.Unlock()
		_ = curHold.Release()
		if onChange != nil {
			onChange(false)
		}
		return
	}

	if curHold != nil {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	h, err := c.inhibitor.Acquire()
	if err != nil || h == nil {
		return
	}

	c.mu.Lock()
	stillShould := c.hasActiveWorkLocked() && !c.closed && c.mode != ModeOff && !(c.mode == ModeAC && onBattery)
	if !stillShould || c.hold != nil {
		c.mu.Unlock()
		_ = h.Release()
		return
	}
	c.hold = h
	onChange := c.onChange
	c.mu.Unlock()

	c.watchHold(h)
	if onChange != nil {
		onChange(true)
	}
}

func (c *Controller) watchHold(h Hold) {
	done := h.Done()
	if done == nil {
		return
	}
	go func() {
		<-done
		c.mu.Lock()
		changed := false
		if c.hold == h {
			c.hold = nil
			changed = true
		}
		onChange := c.onChange
		c.mu.Unlock()
		if changed && onChange != nil {
			onChange(false)
		}
	}()
}

// parseDarwinPmset parses `pmset -g batt` output into a PowerSource.
func parseDarwinPmset(out string) PowerSource {
	switch {
	case strings.Contains(out, "'Battery Power'"), strings.Contains(out, "'UPS Power'"):
		return PowerBattery
	case strings.Contains(out, "'AC Power'"):
		return PowerAC
	default:
		return PowerUnknown
	}
}

// parseLinuxPowerSupply inspects Linux sysfs (/sys/class/power_supply) to determine
// whether the system is on mains power or discharging from battery.
func parseLinuxPowerSupply(sysfsRoot string) PowerSource {
	entries, err := os.ReadDir(sysfsRoot)
	if err != nil {
		return PowerUnknown
	}
	hasOnlineMains := false
	hasBattery := false
	for _, e := range entries {
		dir := filepath.Join(sysfsRoot, e.Name())
		typBytes, err := os.ReadFile(filepath.Join(dir, "type"))
		if err != nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(string(typBytes))) {
		case "mains", "usb":
			onlineBytes, err := os.ReadFile(filepath.Join(dir, "online"))
			if err == nil && strings.TrimSpace(string(onlineBytes)) == "1" {
				hasOnlineMains = true
			}
		case "battery", "ups":
			presentBytes, err := os.ReadFile(filepath.Join(dir, "present"))
			if err == nil && strings.TrimSpace(string(presentBytes)) == "0" {
				continue
			}
			// Ignore peripheral Bluetooth/HID batteries (scope=Device) so a wireless
			// mouse/keyboard never makes a plugged-in desktop look battery-powered.
			if scopeBytes, err := os.ReadFile(filepath.Join(dir, "scope")); err == nil {
				if strings.EqualFold(strings.TrimSpace(string(scopeBytes)), "device") {
					continue
				}
			}
			hasBattery = true
		}
	}
	if hasOnlineMains {
		return PowerAC
	}
	if hasBattery {
		return PowerBattery
	}
	return PowerAC
}
