package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/config"
	"switch-monitor/internal/telegram"
)

// ─── Known-device state file ─────────────────────────────────────────────────

// knownDevice is one entry of the state file.
type knownDevice struct {
	MAC       string `json:"mac"`
	FirstSeen string `json:"first_seen"` // RFC3339
	IP        string `json:"ip,omitempty"`
	Name      string `json:"name,omitempty"`
}

// knownDevices is the on-disk shape: {"version":1,"devices":{mac:entry}}.
type knownDevices struct {
	Version int                    `json:"version"`
	Devices map[string]knownDevice `json:"devices"`
}

// loadKnownDevices reads the state file. ok=false means the file does not
// exist (caller seeds it). A corrupt file is renamed aside and ok=false is
// returned with the new path in movedTo.
func loadKnownDevices(path string) (kd knownDevices, ok bool, movedTo string, err error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return knownDevices{Version: 1, Devices: map[string]knownDevice{}}, false, "", nil
		}
		return kd, false, "", err
	}
	if err := json.Unmarshal(b, &kd); err != nil || kd.Devices == nil {
		movedTo = path + ".corrupt-" + time.Now().Format("20060102T150405")
		if rerr := os.Rename(path, movedTo); rerr != nil {
			slog.Error("已知设备文件损坏且无法重命名", "path", path, "err", rerr)
			movedTo = ""
		}
		slog.Error("已知设备文件损坏，已重建", "path", path, "moved_to", movedTo, "err", err)
		return knownDevices{Version: 1, Devices: map[string]knownDevice{}}, false, movedTo, nil
	}
	if kd.Version == 0 {
		kd.Version = 1
	}
	return kd, true, "", nil
}

// saveKnownDevices atomically writes the state file with 0600 permissions.
func saveKnownDevices(path string, kd knownDevices) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(kd, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ─── Poller ──────────────────────────────────────────────────────────────────

// devicePoller is the background loop's mutable state.
type devicePoller struct {
	mu           sync.Mutex
	rt           deviceRouter
	lastLoginTry time.Time
	loginKey     string // url|user → rebuild client when it changes
}

// runDeviceLoop is the background goroutine: expiry of timed blocks and
// new-device detection. It re-reads config every round so hot reload applies.
func (r *Runner) runDeviceLoop(ctx context.Context) {
	// Wait a moment so startup logs (menu registration etc.) come first.
	select {
	case <-ctx.Done():
		return
	case <-time.After(10 * time.Second):
	}
	var p devicePoller
	for {
		cfg := r.cfg
		if !cfg.IkuaiDevicesEnabled() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(30 * time.Second):
			}
			continue
		}
		r.runDeviceRound(ctx, &p, cfg)
		interval := cfg.IkuaiDevices().PollInterval()
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// runDeviceRound does one poll: expiry first (so a device is restored even if
// the new-device step fails), then new-device detection.
func (r *Runner) runDeviceRound(ctx context.Context, p *devicePoller, cfg *config.MonitorConfig) {
	dev := cfg.IkuaiDevices()
	if cfg.Ikuai == nil || !cfg.Ikuai.Enabled || dev == nil || !dev.Enabled {
		return
	}
	now := time.Now()
	rt, err := p.router(r, cfg, now)
	if err != nil {
		// Login throttling: do not fight the web UI for the session.
		slog.Warn("iKuai 后台登录失败，本轮跳过", "err", err)
		return
	}
	loc := dev.Location(r.xiaoduFallbackTZ())

	// 1. Timed-block expiry.
	if expired, err := expireOwnTimedRules(rt, now); err != nil {
		slog.Warn("检查定时断网到期失败", "err", err)
	} else {
		for _, e := range expired {
			slog.Info("定时断网到期提醒", "mac", strings.Join(e.MACs, ","), "name", e.Name)
			r.notifyDeviceExpiry(e, loc)
		}
	}

	// 2. New-device detection.
	if !dev.NewDeviceAlert {
		return
	}
	r.detectNewDevices(rt, dev, loc, now)
}

// router returns a logged-in client, reusing the session across rounds. On a
// session-expired error the caller's next round re-logins; a failed login is
// retried at most every 5 minutes.
func (p *devicePoller) router(r *Runner, cfg *config.MonitorConfig, now time.Time) (deviceRouter, error) {
	key := cfg.Ikuai.URL + "|" + cfg.Ikuai.Username
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rt != nil && p.loginKey == key {
		return p.rt, nil
	}
	if p.rt == nil && p.loginKey == key && now.Sub(p.lastLoginTry) < 5*time.Minute && !p.lastLoginTry.IsZero() {
		return nil, fmt.Errorf("登录失败后 5 分钟内不重试")
	}
	p.lastLoginTry = now
	// Go through the hook so tests can inject a fake router.
	rt, err := newDeviceRouterFor(r)
	if err != nil {
		p.loginKey = key
		return nil, err
	}
	p.rt = rt
	p.loginKey = key
	slog.Info("iKuai 后台会话已登录", "url", cfg.Ikuai.URL)
	return rt, nil
}

// resetRouter drops the cached session after an auth error so the next round
// logs in again.
func (p *devicePoller) resetRouter() {
	p.mu.Lock()
	p.rt = nil
	p.mu.Unlock()
}

// isSessionExpired reports whether err is the iKuai 1008 sentinel.
func isSessionExpired(err error) bool {
	return errors.Is(err, adapter.ErrIkuaiSessionExpired)
}

// detectNewDevices compares monitor_lanip against the state file and pushes
// one 🆕 message per unseen MAC. A missing file is seeded silently.
func (r *Runner) detectNewDevices(rt deviceRouter, dev *config.IkuaiDevicesConfig, loc *time.Location, now time.Time) {
	devs, err := rt.ListLanDevices(loc)
	if err != nil {
		if isSessionExpired(err) {
			slog.Warn("iKuai 会话过期，新设备检测本轮跳过，下一轮重新登录")
		} else {
			slog.Warn("读取终端列表失败，新设备检测本轮跳过", "err", err)
		}
		return
	}
	path := dev.StateFilePath(r.cfg.LogDir)
	kd, existed, _, err := loadKnownDevices(path)
	if err != nil {
		slog.Error("读取已知设备文件失败", "path", path, "err", err)
		return
	}
	if !existed {
		r.seedKnownDevices(rt, path, kd, devs, now)
		return
	}
	var names []adapter.MacName
	if n, err := rt.ListMacNames(); err == nil {
		names = n
	}
	var leases []adapter.DHCPLease
	if l, err := rt.ListDHCPLeases(); err == nil {
		leases = l
	}
	var fresh []deviceView
	for i := range devs {
		d := devs[i]
		if _, seen := kd.Devices[d.MAC]; seen {
			continue
		}
		v := deviceView{LanDevice: d}
		for _, n := range names {
			if n.MAC == d.MAC && n.Name != "" {
				v.DisplayName = n.Name
				v.NameSource = "终端名称管理"
			}
		}
		if v.DisplayName == "" {
			for _, l := range leases {
				if l.MAC == d.MAC && l.Hostname != "" && d.Hostname == "" {
					v.DHCPHostname = l.Hostname
				}
			}
		}
		resolveDisplayName(&v)
		kd.Devices[d.MAC] = knownDevice{MAC: d.MAC, FirstSeen: now.UTC().Format(time.RFC3339), IP: d.IP, Name: v.DisplayName}
		fresh = append(fresh, v)
	}
	if len(fresh) == 0 {
		return
	}
	// Persist first so a crash after pushing cannot re-push the same device.
	if err := saveKnownDevices(path, kd); err != nil {
		slog.Error("写入已知设备文件失败", "path", path, "err", err)
		return
	}
	sort.Slice(fresh, func(i, j int) bool { return ipv4Less(fresh[i].IP, fresh[j].IP) })
	if len(fresh) > 10 {
		r.notifyNewDeviceSummary(fresh, loc, now)
		return
	}
	for i := range fresh {
		r.notifyNewDevice(&fresh[i], loc, now, false)
	}
}

// seedKnownDevices records every MAC the router already knows about without
// pushing anything.
func (r *Runner) seedKnownDevices(rt deviceRouter, path string, kd knownDevices, devs []adapter.LanDevice, now time.Time) {
	seen := map[string]bool{}
	add := func(mac, ip, name string) {
		if mac == "" || seen[mac] {
			return
		}
		seen[mac] = true
		kd.Devices[mac] = knownDevice{MAC: mac, FirstSeen: now.UTC().Format(time.RFC3339), IP: ip, Name: name}
	}
	var names []adapter.MacName
	if n, err := rt.ListMacNames(); err == nil {
		names = n
	}
	nameOf := func(mac string) string {
		for _, n := range names {
			if n.MAC == mac {
				return n.Name
			}
		}
		return ""
	}
	for i := range devs {
		d := devs[i]
		add(d.MAC, d.IP, displayNameOf(d, names))
	}
	if leases, err := rt.ListDHCPLeases(); err == nil {
		for _, l := range leases {
			add(l.MAC, l.IP, nameOf(l.MAC))
		}
	}
	if acl, err := rt.ListMacACL(); err == nil {
		for _, rule := range acl.Rules {
			for _, m := range rule.MACs {
				n := nameOf(m)
				if n == "" {
					n = rule.TermName
				}
				add(m, "", n)
			}
		}
	}
	for _, n := range names {
		add(n.MAC, "", n.Name)
	}
	if err := saveKnownDevices(path, kd); err != nil {
		slog.Error("写入已知设备文件失败", "path", path, "err", err)
		return
	}
	slog.Info("已知设备已建档，不推送", "path", path, "count", len(kd.Devices))
}

func displayNameOf(d adapter.LanDevice, names []adapter.MacName) string {
	v := deviceView{LanDevice: d}
	for _, n := range names {
		if n.MAC == d.MAC && n.Name != "" {
			v.DisplayName = n.Name
		}
	}
	if v.DisplayName == "" {
		if d.TermName != "" {
			return d.TermName
		}
		return d.Hostname
	}
	return v.DisplayName
}

// ─── Push notifications ──────────────────────────────────────────────────────

// newTelegramClientFor is swapped by tests to route pushes to a fake Bot API.
var newTelegramClientFor = telegram.NewClient

// devicePushTarget is one recipient with the decision whether it may get buttons.
type devicePushTarget struct {
	rcpt    config.TelegramRecipient
	client  *telegram.Client
	buttons bool
}

// devicePushTargets builds the recipients for device pushes. Buttons go only
// to the bot that polls commands (first recipient) when listen_commands is on.
func (r *Runner) devicePushTargets() []devicePushTarget {
	tg := r.cfg.Telegram
	if tg == nil || !tg.Enabled || len(tg.Recipients) == 0 {
		return nil
	}
	poller := tg.Recipients[0].Token
	var out []devicePushTarget
	seen := map[string]bool{}
	for _, rcpt := range tg.Recipients {
		if rcpt.Token == "" || rcpt.ChatID == "" {
			continue
		}
		key := rcpt.Token + "|" + rcpt.ChatID
		if seen[key] {
			continue
		}
		seen[key] = true
		c, err := newTelegramClientFor(rcpt.Token, rcpt.Proxy)
		if err != nil {
			slog.Warn("Telegram 客户端初始化失败，跳过该收件人", "err", err)
			continue
		}
		out = append(out, devicePushTarget{
			rcpt:    rcpt,
			client:  c,
			buttons: tg.ListenCommands && rcpt.Token == poller,
		})
	}
	return out
}

// notifyNewDevice pushes the 🆕 message for one device.
func (r *Runner) notifyNewDevice(v *deviceView, loc *time.Location, now time.Time, test bool) {
	text := renderNewDevicePush(v, loc, now, test)
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	for _, t := range r.devicePushTargets() {
		msg := text
		var kb telegram.InlineKeyboard
		if t.buttons {
			kb = newDeviceKeyboard(v.MAC)
		} else {
			msg += "\n\n" + fallbackHint(v)
		}
		if _, err := t.client.SendMessageKeyboard(ctx, t.rcpt.ChatID, msg, kb); err != nil {
			slog.Error("新设备推送失败", "chat_id", t.rcpt.ChatID, "err", err)
		}
	}
	slog.Info("新设备接入已推送", "mac", v.MAC, "ip", v.IP, "name", v.DisplayName, "test", test)
}

// notifyNewDeviceSummary sends one summary for a burst (>10) of new MACs.
func (r *Runner) notifyNewDeviceSummary(fresh []deviceView, loc *time.Location, now time.Time) {
	var b strings.Builder
	fmt.Fprintf(&b, "🆕 <b>新设备接入</b>（本轮 %d 台）\n", len(fresh))
	for i := range fresh {
		if i >= 20 {
			fmt.Fprintf(&b, "…还有 %d 台\n", len(fresh)-20)
			break
		}
		d := &fresh[i]
		fmt.Fprintf(&b, "• %s <code>%s</code> <code>%s</code>\n", esc(trimDisplay(d.DisplayName, 24)), esc(d.IP), esc(d.MAC))
	}
	b.WriteString("用 /devices 查看完整列表。")
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	for _, t := range r.devicePushTargets() {
		if err := t.client.SendMessageHTML(ctx, t.rcpt.ChatID, b.String()); err != nil {
			slog.Error("新设备汇总推送失败", "chat_id", t.rcpt.ChatID, "err", err)
		}
	}
	slog.Info("新设备接入汇总已推送", "count", len(fresh))
}

// notifyDeviceExpiry pushes the ✅ expiry notice.
func (r *Runner) notifyDeviceExpiry(e expiredRule, loc *time.Location) {
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	for _, t := range r.devicePushTargets() {
		msg := renderExpiryPush(e.Name)
		var kb telegram.InlineKeyboard
		if t.buttons && len(e.MACs) == 1 {
			kb = telegram.InlineKeyboard{{detailButton(e.MACs[0])}}
		} else if !t.buttons {
			msg += "\n/device <名称|IP|MAC> 查看详情"
		}
		if _, err := t.client.SendMessageKeyboard(ctx, t.rcpt.ChatID, msg, kb); err != nil {
			slog.Error("到期提醒推送失败", "chat_id", t.rcpt.ChatID, "err", err)
		}
	}
}

// fallbackHint tells a button-less recipient which command to use instead.
func fallbackHint(v *deviceView) string {
	return fmt.Sprintf("/device %s 查看详情 · /device_block %s 断网 · /device_rename %s <名称> 改名", v.IP, v.IP, v.IP)
}

// SendDeviceAlertTest pushes a (test) new-device message for an online device;
// used by the CLI to validate buttons end-to-end.
func (r *Runner) SendDeviceAlertTest(target string) error {
	if !r.cfg.IkuaiDevicesEnabled() {
		return fmt.Errorf("设备管理未启用（ikuai.devices.enabled）")
	}
	rt, err := r.newDeviceRouter()
	if err != nil {
		return err
	}
	snap, err := r.loadDeviceSnapshot(rt)
	if err != nil {
		return err
	}
	v, cands, err := snap.resolveTarget(target)
	if err != nil {
		return err
	}
	if v == nil && len(cands) > 1 {
		return fmt.Errorf("「%s」匹配到 %d 台设备，请用 IP 或 MAC 指定：\n%s", target, len(cands), PlainCandidates(cands))
	}
	if v == nil {
		return fmt.Errorf("找不到设备「%s」，请用 IP 或 MAC 指定", target)
	}
	if len(r.devicePushTargets()) == 0 {
		return fmt.Errorf("Telegram 未启用或没有收件人")
	}
	r.notifyNewDevice(v, r.deviceLocation(), time.Now(), true)
	return nil
}

// PlainCandidates renders candidates without HTML for the CLI.
func PlainCandidates(cands []*deviceView) string {
	var b strings.Builder
	for i, d := range cands {
		if i >= maxCandidateButtons {
			fmt.Fprintf(&b, "…还有 %d 台\n", len(cands)-maxCandidateButtons)
			break
		}
		ip := d.IP
		if ip == "" {
			ip = "离线"
		}
		fmt.Fprintf(&b, "  %s  %s  %s\n", d.DisplayName, ip, d.MAC)
	}
	return b.String()
}

// ─── CLI rendering ───────────────────────────────────────────────────────────

// DeviceListPlain renders the CLI table for `ikuai devices`.
func DeviceListPlain(snap *deviceSnapshot, filter string, now time.Time) string {
	devs := snap.devices
	if filter != "" {
		devs = snap.filterDevices(filter)
	}
	label := snap.trafficLabel()
	type rowT struct{ name, ip, mac, traffic, down, up, online, state string }
	rows := make([]rowT, 0, len(devs))
	for i := range devs {
		d := &devs[i]
		online := "no"
		if d.IP != "" {
			online = "yes"
		}
		state := "-"
		switch {
		case d.Protected:
			state = "protected"
		case d.Blocked && d.BlockSource == "own-permanent":
			state = "blocked"
		case d.Blocked && d.BlockSource == "own-timed":
			state = "blocked until " + formatClock(d.BlockUntil, snap.loc)
		case d.Blocked:
			state = "blocked by " + d.BlockSource
		}
		rows = append(rows, rowT{
			name: truncateDisp(d.DisplayName, 24), ip: d.IP, mac: d.MAC,
			traffic: formatBytes(trafficOf(&devs[i], snap.hasToday)),
			down:    formatRate(d.RateDown), up: formatRate(d.RateUp),
			online: online, state: state,
		})
	}
	if len(rows) == 0 {
		return "(no devices)"
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d device(s) · %s total %s · blocked %d\n", len(rows), label, formatBytes(snap.TrafficTotal(devs)), snap.countBlocked(devs))
	cols := []struct {
		name string
		get  func(rowT) string
	}{
		{"Name", func(r rowT) string { return r.name }},
		{"IP", func(r rowT) string { return r.ip }},
		{"MAC", func(r rowT) string { return r.mac }},
		{label, func(r rowT) string { return r.traffic }},
		{"Down", func(r rowT) string { return r.down }},
		{"Up", func(r rowT) string { return r.up }},
		{"Online", func(r rowT) string { return r.online }},
		{"State", func(r rowT) string { return r.state }},
	}
	widths := make([]int, len(cols))
	for i, c := range cols {
		widths[i] = dispWidth(c.name)
	}
	for _, r := range rows {
		for i, c := range cols {
			if w := dispWidth(c.get(r)); w > widths[i] {
				widths[i] = w
			}
		}
	}
	sep := "+"
	for _, w := range widths {
		sep += strings.Repeat("-", w+2) + "+"
	}
	sb.WriteString(sep + "\n|")
	for i, c := range cols {
		sb.WriteString(" " + padDisp(c.name, widths[i]) + " |")
	}
	sb.WriteString("\n" + sep + "\n")
	for _, r := range rows {
		sb.WriteString("|")
		for i, c := range cols {
			sb.WriteString(" " + padDisp(c.get(r), widths[i]) + " |")
		}
		sb.WriteString("\n")
	}
	sb.WriteString(sep)
	if snap.aclErr != nil {
		sb.WriteString("\n(warning: block state unknown: " + snap.aclErr.Error() + ")")
	} else if snap.acl != nil && snap.acl.Mode == adapter.MACACLWhitelist {
		sb.WriteString("\n(warning: whitelist mode, block state not shown)")
	}
	return sb.String()
}

// PlainDeviceCard renders the CLI detail view.
func PlainDeviceCard(v *deviceView, snap *deviceSnapshot, now time.Time) string {
	var b strings.Builder
	name := v.DisplayName
	if v.Protected {
		name += " [protected]"
	}
	if v.Blocked {
		name += " [blocked]"
	}
	fmt.Fprintf(&b, "Name:     %s", name)
	if v.NameSource != "" {
		fmt.Fprintf(&b, " (%s)", v.NameSource)
	}
	b.WriteString("\n")
	if v.Hostname != "" {
		fmt.Fprintf(&b, "Hostname: %s\n", v.Hostname)
	}
	if v.DHCPHostname != "" {
		fmt.Fprintf(&b, "DHCP:     %s\n", v.DHCPHostname)
	}
	fmt.Fprintf(&b, "IP:       %s\n", orDash(v.IP))
	if len(v.ExtraIPs) > 0 {
		fmt.Fprintf(&b, "Extra IP: %s\n", strings.Join(v.ExtraIPs, ", "))
	}
	fmt.Fprintf(&b, "MAC:      %s%s\n", v.MAC, randomMACNote(v.MAC))
	if v.ClientVendor != "" || v.ClientModel != "" {
		fmt.Fprintf(&b, "Identified: %s (for reference only)\n", strings.TrimSpace(v.ClientVendor+" "+v.ClientModel))
	}
	if conn := connectionText(v); conn != "" {
		fmt.Fprintf(&b, "Connection: %s\n", conn)
	}
	if v.OnlineSince != nil {
		fmt.Fprintf(&b, "Online since: %s", formatClock(*v.OnlineSince, snap.loc))
		if d, ok := v.onlineDuration(now); ok {
			fmt.Fprintf(&b, " (%s)", formatDuration(d))
		}
		b.WriteString("\n")
	}
	if v.IP != "" {
		fmt.Fprintf(&b, "%s traffic: %s\n", snap.trafficLabel(), formatBytes(trafficOf(v, snap.hasToday)))
		fmt.Fprintf(&b, "Session:  down %s / up %s\n", formatBytes(v.TotalDown), formatBytes(v.TotalUp))
		fmt.Fprintf(&b, "Rate:     down %s / up %s / connections %d\n", formatRate(v.RateDown), formatRate(v.RateUp), v.ConnectNum)
	}
	if txt := v.BlockStateText(snap.loc); txt != "" {
		fmt.Fprintf(&b, "State:    %s\n", txt)
	}
	if snap.aclErr != nil {
		b.WriteString("State:    unknown (MAC access control unreadable)\n")
	}
	return b.String()
}

// PlainBlockedList renders /device_blocked for the CLI.
func PlainBlockedList(snap *deviceSnapshot) string {
	views := snap.blockedViews()
	if len(views) == 0 {
		return "(no blocked devices)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d blocked device(s)\n", len(views))
	for _, v := range views {
		state := v.BlockStateText(snap.loc)
		if v.IP == "" {
			state = "blocked"
		}
		fmt.Fprintf(&b, "  %s  %s  %s  %s\n", truncateDisp(v.DisplayName, 24), orDash(v.IP), v.MAC, state)
	}
	if snap.acl != nil && snap.acl.Mode == adapter.MACACLWhitelist {
		b.WriteString("(whitelist mode: these are allowed devices, not blocked)\n")
	}
	return b.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func randomMACNote(mac string) string {
	if adapter.IsRandomMAC(mac) {
		return " (random/private MAC)"
	}
	return ""
}
