package cli

import (
	"context"
	"fmt"
	"strings"
	"time"

	"switch-monitor/internal/config"
	"switch-monitor/internal/runner"
)

// deviceSubcommands are the ikuai subcommands handled by runIkuaiDevices.
var deviceSubcommands = map[string]bool{
	"devices": true, "device": true, "device-block": true, "device-unblock": true,
	"device-rename": true, "device-blocked": true, "device-alert-test": true,
}

// isDeviceSubcommand reports whether sub is one of the LAN-device subcommands.
func isDeviceSubcommand(sub string) bool { return deviceSubcommands[sub] }

// runIkuaiDevices implements the device subcommands. Every failure returns a
// non-nil error so the process exits non-zero; multi-device matches print the
// candidates and fail.
func runIkuaiDevices(ctx context.Context, cfg *config.MonitorConfig, args []string) error {
	sub := args[1:]
	if !cfg.IkuaiDevicesEnabled() {
		return fmt.Errorf("ikuai.devices.enabled is false; turn it on in the config to manage LAN devices")
	}
	r := runner.New(cfg, "", false, false)
	rt, err := r.NewDeviceRouter()
	if err != nil {
		return fmt.Errorf("ikuai: %w", err)
	}
	now := time.Now()

	// resolve loads a snapshot and resolves target; it prints candidates on
	// an ambiguous match so the operator can pick one.
	resolve := func(target string) (*runner.DeviceView, error) {
		snap, err := r.LoadDeviceSnapshot(rt)
		if err != nil {
			return nil, err
		}
		v, cands, err := snap.ResolveTarget(target)
		if err != nil {
			return nil, err
		}
		if v == nil && len(cands) > 1 {
			return nil, fmt.Errorf("%q matches %d devices; use an IP or MAC:\n%s", target, len(cands), runner.PlainCandidates(cands))
		}
		if v == nil {
			return nil, fmt.Errorf("no device matches %q; use an IP or MAC", target)
		}
		return v, nil
	}

	switch args[0] {
	case "devices":
		snap, err := r.LoadDeviceSnapshot(rt)
		if err != nil {
			return err
		}
		fmt.Println(runner.DeviceListPlain(snap, strings.Join(sub, " "), now))
		return nil

	case "device":
		if len(sub) < 1 {
			return fmt.Errorf("device: usage: device <name|ip|mac>")
		}
		snap, err := r.LoadDeviceSnapshot(rt)
		if err != nil {
			return err
		}
		v, cands, err := snap.ResolveTarget(strings.Join(sub, " "))
		if err != nil {
			return err
		}
		if v == nil && len(cands) > 1 {
			return fmt.Errorf("%q matches %d devices; use an IP or MAC:\n%s", strings.Join(sub, " "), len(cands), runner.PlainCandidates(cands))
		}
		if v == nil {
			return fmt.Errorf("no device matches %q", strings.Join(sub, " "))
		}
		fmt.Println(runner.PlainDeviceCard(v, snap, now))
		return nil

	case "device-block":
		target, dur, timed, err := runner.SplitBlockArgs(sub, now, r.DeviceLocation())
		if err != nil {
			return fmt.Errorf("device-block: %w", err)
		}
		v, err := resolve(target)
		if err != nil {
			return fmt.Errorf("device-block: %w", err)
		}
		out, err := runner.BlockDevice(rt, v, dur, timed, now)
		if err != nil {
			return fmt.Errorf("device-block: %w", err)
		}
		fmt.Println(out.Text)
		return nil

	case "device-unblock":
		if len(sub) < 1 {
			return fmt.Errorf("device-unblock: usage: device-unblock <name|ip|mac>")
		}
		v, err := resolve(strings.Join(sub, " "))
		if err != nil {
			return fmt.Errorf("device-unblock: %w", err)
		}
		out, err := runner.UnblockDevice(rt, v, now)
		if err != nil {
			return fmt.Errorf("device-unblock: %w", err)
		}
		fmt.Println(out.Text)
		if out.StillBlocked {
			return fmt.Errorf("device-unblock: %s is still blocked by an iKuai rule with multiple MACs", v.DisplayName)
		}
		return nil

	case "device-rename":
		if len(sub) < 2 {
			return fmt.Errorf("device-rename: usage: device-rename <name|ip|mac> <new-name>")
		}
		v, err := resolve(sub[0])
		if err != nil {
			return fmt.Errorf("device-rename: %w", err)
		}
		clean, err := runner.RenameDevice(rt, v, strings.Join(sub[1:], " "))
		if err != nil {
			return fmt.Errorf("device-rename: %w", err)
		}
		fmt.Printf("Renamed %s to %q.\n", v.MAC, clean)
		return nil

	case "device-blocked":
		snap, err := r.LoadDeviceSnapshot(rt)
		if err != nil {
			return err
		}
		fmt.Println(runner.PlainBlockedList(snap))
		return nil

	case "device-alert-test":
		if len(sub) < 1 {
			return fmt.Errorf("device-alert-test: usage: device-alert-test <name|ip|mac>")
		}
		if err := r.SendDeviceAlertTest(strings.Join(sub, " ")); err != nil {
			return fmt.Errorf("device-alert-test: %w", err)
		}
		fmt.Println("Test push sent.")
		return nil

	default:
		return fmt.Errorf("unknown ikuai subcommand %q", args[0])
	}
}
