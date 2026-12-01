//go:build windows

package sleep

import (
	"runtime"
	"sync"
	"syscall"
	"unsafe"
)

var (
	kernel32                    = syscall.NewLazyDLL("kernel32.dll")
	procPowerCreateRequest      = kernel32.NewProc("PowerCreateRequest")
	procPowerSetRequest         = kernel32.NewProc("PowerSetRequest")
	procPowerClearRequest       = kernel32.NewProc("PowerClearRequest")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")
	procGetSystemPowerStatus    = kernel32.NewProc("GetSystemPowerStatus")
)

const (
	powerRequestContextVersion      = 0
	powerRequestContextSimpleString = 0x00000001

	// POWER_REQUEST_TYPE values (winnt.h):
	//   0 = PowerRequestDisplayRequired (omitted so display sleeps normally)
	//   1 = PowerRequestSystemRequired  (prevents automatic idle sleep)
	//   2 = PowerRequestAwayModeRequired (omitted so explicit sleep/lid close still work)
	//   3 = PowerRequestExecutionRequired (keeps background compute active on Modern Standby)
	powerRequestSystemRequired    = 1
	powerRequestExecutionRequired = 3

	esSystemRequired = 0x00000001
	esContinuous     = 0x80000000
)

// reasonContext matches Win32 REASON_CONTEXT (including union padding for Detailed).
type reasonContext struct {
	Version uint32
	Flags   uint32
	Reason  *uint16
	_       [3]uintptr
}

type systemPowerStatus struct {
	ACLineStatus        byte
	BatteryFlag         byte
	BatteryLifePercent  byte
	SystemStatusFlag    byte
	BatteryLifeTime     uint32
	BatteryFullLifeTime uint32
}

type windowsInhibitor struct{}

func newPlatformInhibitor() Inhibitor { return windowsInhibitor{} }

func (windowsInhibitor) Acquire() (Hold, error) {
	if h, err := acquirePowerRequest(); err == nil {
		return h, nil
	}
	return acquireThreadExecState()
}

type winPowerRequestHold struct {
	handle  syscall.Handle
	hasExec bool
	once    sync.Once
}

func acquirePowerRequest() (Hold, error) {
	if err := procPowerCreateRequest.Find(); err != nil {
		return nil, ErrUnsupported
	}
	if err := procPowerSetRequest.Find(); err != nil {
		return nil, ErrUnsupported
	}
	if err := procPowerClearRequest.Find(); err != nil {
		return nil, ErrUnsupported
	}
	reason, err := syscall.UTF16PtrFromString("Memcode active task")
	if err != nil {
		return nil, err
	}
	rc := reasonContext{
		Version: powerRequestContextVersion,
		Flags:   powerRequestContextSimpleString,
		Reason:  reason,
	}
	r1, _, callErr := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&rc)))
	runtime.KeepAlive(reason)
	runtime.KeepAlive(&rc)
	handle := syscall.Handle(r1)
	if handle == 0 || handle == syscall.InvalidHandle {
		if callErr != nil && callErr != syscall.Errno(0) {
			return nil, callErr
		}
		return nil, ErrUnsupported
	}

	okSys, _, sysErr := procPowerSetRequest.Call(uintptr(handle), powerRequestSystemRequired)
	if okSys == 0 {
		_ = syscall.CloseHandle(handle)
		if sysErr != nil && sysErr != syscall.Errno(0) {
			return nil, sysErr
		}
		return nil, ErrUnsupported
	}
	// Best-effort ExecutionRequired for Modern Standby (S0 Low Power Idle) devices.
	okExec, _, _ := procPowerSetRequest.Call(uintptr(handle), powerRequestExecutionRequired)
	return &winPowerRequestHold{
		handle:  handle,
		hasExec: okExec != 0,
	}, nil
}

func (h *winPowerRequestHold) Done() <-chan struct{} { return nil }

func (h *winPowerRequestHold) Release() error {
	h.once.Do(func() {
		if h.hasExec {
			_, _, _ = procPowerClearRequest.Call(uintptr(h.handle), powerRequestExecutionRequired)
		}
		_, _, _ = procPowerClearRequest.Call(uintptr(h.handle), powerRequestSystemRequired)
		_ = syscall.CloseHandle(h.handle)
	})
	return nil
}

type winThreadHold struct {
	stop chan struct{}
	done chan struct{}
	once sync.Once
}

// acquireThreadExecState pins a dedicated OS thread for SetThreadExecutionState,
// since Windows tracks ES_CONTINUOUS state per OS thread.
func acquireThreadExecState() (Hold, error) {
	if err := procSetThreadExecutionState.Find(); err != nil {
		return nil, ErrUnsupported
	}
	ready := make(chan error, 1)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(done)

		r1, _, _ := procSetThreadExecutionState.Call(esContinuous | esSystemRequired)
		if r1 == 0 {
			ready <- ErrUnsupported
			return
		}
		ready <- nil
		<-stop
		_, _, _ = procSetThreadExecutionState.Call(esContinuous)
	}()
	if err := <-ready; err != nil {
		return nil, err
	}
	return &winThreadHold{stop: stop, done: done}, nil
}

func (h *winThreadHold) Done() <-chan struct{} { return nil }

func (h *winThreadHold) Release() error {
	h.once.Do(func() {
		close(h.stop)
		<-h.done
	})
	return nil
}

func platformPowerSource() PowerSource {
	if err := procGetSystemPowerStatus.Find(); err != nil {
		return PowerUnknown
	}
	var st systemPowerStatus
	r1, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r1 == 0 {
		return PowerUnknown
	}
	// BatteryFlag bit 128 = no system battery (desktop/server mains).
	if st.ACLineStatus == 1 || st.BatteryFlag&128 != 0 {
		return PowerAC
	}
	if st.ACLineStatus == 0 {
		return PowerBattery
	}
	return PowerUnknown
}
