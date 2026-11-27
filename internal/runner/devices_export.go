package runner

import (
	"time"

	"switch-monitor/internal/adapter"
)

// ─── Exported facade for the CLI ─────────────────────────────────────────────
//
// The device service is implemented with unexported types so the Telegram
// handlers and the poller can stay tight; the CLI needs a handful of entry
// points, exposed here as thin aliases/wrappers.

// DeviceRouter is the router interface the CLI uses (the adapter's
// *IkuaiClient implements it).
type DeviceRouter = deviceRouter

// DeviceView is one device with resolved names and block state.
type DeviceView = deviceView

// NewDeviceRouter logs in to iKuai and returns a DeviceRouter.
func (r *Runner) NewDeviceRouter() (DeviceRouter, error) { return newDeviceRouterFor(r) }

// LoadDeviceSnapshot fetches a consistent view with the runner's config.
func (r *Runner) LoadDeviceSnapshot(rt DeviceRouter) (*DeviceSnapshot, error) {
	return r.loadDeviceSnapshot(rt)
}

// DeviceLocation is the configured display timezone.
func (r *Runner) DeviceLocation() *time.Location { return r.deviceLocation() }

// DeviceSnapshot is the resolved view of all devices plus ACL state.
type DeviceSnapshot = deviceSnapshot

// ResolveTarget resolves a user-typed target to one device.
func (s *DeviceSnapshot) ResolveTarget(target string) (*DeviceView, []*DeviceView, error) {
	return s.resolveTarget(target)
}

// SplitBlockArgs parses "<target...> [duration]".
func SplitBlockArgs(args []string, now time.Time, loc *time.Location) (string, time.Duration, bool, error) {
	return splitBlockArgs(args, now, loc)
}

// BlockOutcome is the result of a block action.
type BlockOutcome = blockOutcome

// BlockDevice applies a (possibly timed) block.
func BlockDevice(rt DeviceRouter, v *DeviceView, dur time.Duration, timed bool, now time.Time) (BlockOutcome, error) {
	return blockDevice(rt, v, dur, timed, now)
}

// UnblockOutcome is the result of an unblock action.
type UnblockOutcome = unblockOutcome

// UnblockDevice restores network access.
func UnblockDevice(rt DeviceRouter, v *DeviceView, now time.Time) (UnblockOutcome, error) {
	return unblockDevice(rt, v, now)
}

// RenameDevice writes the new name into 终端名称管理.
func RenameDevice(rt DeviceRouter, v *DeviceView, name string) (string, error) {
	return renameDevice(rt, v, name)
}

// DeviceNameFormatter normalises a display name the way the device service does.
func DeviceNameFormatter(s string) string { return deviceNameFormatter(s) }

// compile-time guard: the adapter implements the router interface.
var _ DeviceRouter = (*adapter.IkuaiClient)(nil)
