//go:build !darwin && !linux && !windows

package sleep

type unsupportedInhibitor struct{}

func newPlatformInhibitor() Inhibitor { return unsupportedInhibitor{} }

func (unsupportedInhibitor) Acquire() (Hold, error) { return nil, ErrUnsupported }

func platformPowerSource() PowerSource { return PowerUnknown }
