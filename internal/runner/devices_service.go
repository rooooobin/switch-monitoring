package runner

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/telegram"
)

// ─── Router abstraction ──────────────────────────────────────────────────────

// deviceRouter is the slice of the iKuai API the device service needs. The
// production implementation is *adapter.IkuaiClient; tests use fakeDeviceRouter.
type deviceRouter interface {
	ListLanDevices(loc *time.Location) ([]adapter.LanDevice, error)
	ListDHCPLeases() ([]adapter.DHCPLease, error)
	ListMacNames() ([]adapter.MacName, error)
	SetMacName(mac, name string) (int, error)
	ListMacACL() (*adapter.MacACL, error)
	AddMacACL(tagname, termname, mac, comment string) (int, error)
	UpdateMacACL(id int, comment string, enabled *bool) error
	SetMacACLEnabled(ids []int, enabled bool) error
	DeleteMacACL(ids ...int) error
}

// deviceBot is the slice of the Telegram client the device handlers need.
// It extends dnatSender with keyboards, edits and callbacks.
type deviceBot interface {
	dnatSender
	SendMessageKeyboard(ctx context.Context, chatID, text string, kb telegram.InlineKeyboard) (telegram.Message, error)
	EditMessageText(ctx context.Context, chatID string, messageID int, text string, kb telegram.InlineKeyboard) error
	AnswerCallbackQuery(ctx context.Context, callbackID, text string) error
	SendMessageForceReply(ctx context.Context, chatID, text string) (telegram.Message, error)
}

// ─── Snapshot: one consistent view of the router ─────────────────────────────

// deviceView is a LAN device with everything the UI needs, resolved once.
type deviceView struct {
	adapter.LanDevice
	// DisplayName is what the bot shows; NameSource explains where it came from.
	DisplayName string
	NameSource  string
	// DHCPHostname is only set when it differs from LanDevice.Hostname.
	DHCPHostname string
	// Block state.
	Blocked      bool
	BlockSource  string // "own-permanent", "own-timed", or the manual rule's name
	BlockUntil   time.Time
	BlockRuleIDs []int
	Protected    bool
}

type deviceSnapshot struct {
	devices  []deviceView
	byMAC    map[string]*deviceView
	acl      *adapter.MacACL
	aclErr   error
	names    []adapter.MacName
	loc      *time.Location
	hasToday bool // any device reported today_total
}

// IsOwnTimed reports whether the device is blocked by an own timed rule.
func (v deviceView) IsOwnTimed() bool { return v.BlockSource == "own-timed" }

// BlockStateText renders the 断网 line of the card (empty when not blocked).
func (v deviceView) BlockStateText(loc *time.Location) string {
	switch v.BlockSource {
	case "":
		return ""
	case "own-permanent":
		return "🚫 已断网（永久）"
	case "own-timed":
		return "🚫 已断网，至 " + v.BlockUntil.In(loc).Format("01-02 15:04") + " 自动恢复"
	default:
		return "🚫 被 iKuai 规则「" + v.BlockSource + "」拦截"
	}
}

// loadSnapshot fetches monitor_lanip (required) plus the optional sources.
func loadSnapshot(rt deviceRouter, cfg *snapshotConfig) (*deviceSnapshot, error) {
	devs, err := rt.ListLanDevices(cfg.loc)
	if err != nil {
		return nil, fmt.Errorf("读取终端列表失败: %w", err)
	}
	snap := &deviceSnapshot{loc: cfg.loc, byMAC: map[string]*deviceView{}}
	for i := range devs {
		snap.devices = append(snap.devices, deviceView{LanDevice: devs[i]})
		if devs[i].TodayTotal != nil {
			snap.hasToday = true
		}
	}
	// Names from 终端名称管理.
	if names, err := rt.ListMacNames(); err == nil {
		snap.names = names
		for i := range snap.devices {
			for _, n := range names {
				if n.MAC == snap.devices[i].MAC && n.Name != "" {
					snap.devices[i].DisplayName = n.Name
					snap.devices[i].NameSource = "终端名称管理"
					break
				}
			}
		}
	} else {
		slog.Warn("iKuai 终端名称管理读取失败", "err", err)
	}
	// DHCP hostnames.
	if leases, err := rt.ListDHCPLeases(); err == nil {
		for i := range snap.devices {
			for _, l := range leases {
				if l.MAC == snap.devices[i].MAC && l.Hostname != "" && l.Hostname != snap.devices[i].Hostname {
					snap.devices[i].DHCPHostname = l.Hostname
					break
				}
			}
		}
	} else {
		slog.Warn("iKuai DHCP 租约读取失败", "err", err)
	}
	// ACL state.
	snap.acl, snap.aclErr = rt.ListMacACL()
	if snap.aclErr != nil {
		slog.Warn("iKuai MAC 访问控制读取失败", "err", snap.aclErr)
	}
	// Resolve names + block state + protection. A nil isProtected hook means
	// "nothing is protected" (tests, and the poller's read-only passes).
	isProtected := cfg.isProtected
	if isProtected == nil {
		isProtected = func(string, string) bool { return false }
	}
	for i := range snap.devices {
		d := &snap.devices[i]
		resolveDisplayName(d)
		snap.applyBlockState(d)
		d.Protected = isProtected(d.MAC, d.IP)
	}
	// Sort first, then index: sort moves elements inside the backing array,
	// so pointers taken before it would end up pointing at other devices.
	snap.sortByTraffic()
	for i := range snap.devices {
		snap.byMAC[snap.devices[i].MAC] = &snap.devices[i]
	}
	return snap, nil
}

// snapshotConfig carries the inputs loadSnapshot needs besides the router.
type snapshotConfig struct {
	loc         *time.Location
	isProtected func(mac, ip string) bool
}

func resolveDisplayName(d *deviceView) {
	switch {
	case d.DisplayName != "":
	case d.TermName != "":
		d.DisplayName = d.TermName
		d.NameSource = "iKuai 终端名"
	case d.Hostname != "":
		d.DisplayName = d.Hostname
		d.NameSource = "主机名"
	case d.DHCPHostname != "":
		d.DisplayName = d.DHCPHostname
		d.NameSource = "DHCP 主机名"
	case isIdentifiedName(d.ClientModel):
		d.DisplayName = d.ClientModel
		d.NameSource = "iKuai 识别"
	case isIdentifiedName(d.ClientVendor):
		d.DisplayName = d.ClientVendor
		d.NameSource = "iKuai 识别"
	default:
		d.DisplayName = "未知设备"
		d.NameSource = ""
	}
}

// isIdentifiedName reports whether an iKuai vendor/model string carries real
// information. The router returns the literal "Unknown" (and similar
// placeholders) when its fingerprint library has no match; showing that as a
// device name would look like an identified device.
func isIdentifiedName(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "unknown", "--", "-", "n/a":
		return false
	}
	return true
}

// applyBlockState computes Blocked/BlockSource from the ACL (blacklist mode only).
func (s *deviceSnapshot) applyBlockState(d *deviceView) {
	if s.acl == nil || s.acl.Mode != adapter.MACACLBlacklist {
		return
	}
	for _, rule := range s.acl.Rules {
		if !rule.Enabled {
			continue
		}
		for _, m := range rule.MACs {
			if m != d.MAC {
				continue
			}
			d.Blocked = true
			d.BlockRuleIDs = append(d.BlockRuleIDs, rule.ID)
			if rule.IsOwnRule() {
				if until, ok := rule.OwnRuleUntil(); ok {
					if d.BlockSource == "" || d.BlockSource == "own-permanent" {
						d.BlockSource = "own-timed"
					}
					if d.BlockUntil.IsZero() || until.Before(d.BlockUntil) {
						d.BlockUntil = until
					}
				} else if d.BlockSource == "" {
					d.BlockSource = "own-permanent"
				}
			} else if !strings.HasPrefix(d.BlockSource, "own-") {
				if d.BlockSource == "" {
					d.BlockSource = rule.TagName
				} else {
					d.BlockSource += "、" + rule.TagName
				}
			}
			break
		}
	}
}

// sortByTraffic orders by today's traffic desc, then by IP asc. When today's
// data is absent for every device, session totals are used instead.
func (s *deviceSnapshot) sortByTraffic() {
	sort.SliceStable(s.devices, func(i, j int) bool {
		a, b := &s.devices[i], &s.devices[j]
		ta, tb := trafficOf(a, s.hasToday), trafficOf(b, s.hasToday)
		if ta != tb {
			return ta > tb
		}
		return ipv4Less(a.IP, b.IP)
	})
}

func trafficOf(d *deviceView, hasToday bool) int64 {
	if hasToday && d.TodayTotal != nil {
		return *d.TodayTotal
	}
	return d.TotalUp + d.TotalDown
}

// TrafficTotal sums the displayed traffic metric across the given devices.
func (s *deviceSnapshot) TrafficTotal(devs []deviceView) int64 {
	var sum int64
	for i := range devs {
		sum += trafficOf(&devs[i], s.hasToday)
	}
	return sum
}

func ipv4Less(a, b string) bool {
	x, y := ipv4Int(a), ipv4Int(b)
	if x != y {
		return x < y
	}
	return a < b
}

func ipv4Int(s string) uint32 {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return 0
	}
	var v uint32
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return 0
		}
		v = v<<8 | uint32(n)
	}
	return v
}

// trafficLabel returns the column header for the displayed traffic metric.
func (s *deviceSnapshot) trafficLabel() string {
	if s.hasToday {
		return "今日"
	}
	return "本次"
}

// ─── Target resolution ───────────────────────────────────────────────────────

// resolveTarget finds a device by MAC, IPv4, or name/hostname. It returns
// (match, nil) on a unique hit, (nil, candidates) when ambiguous, and
// (nil, nil) when nothing matched. Offline targets (MAC only) yield a
// placeholder view when the MAC is known from ACL rules.
func (s *deviceSnapshot) resolveTarget(target string) (*deviceView, []*deviceView, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return nil, nil, fmt.Errorf("请指定设备：名称、IP 或 MAC")
	}
	// 1. MAC (works even when offline).
	if mac := adapter.NormalizeMAC(target); mac != "" {
		if d, ok := s.byMAC[mac]; ok {
			return d, nil, nil
		}
		return s.offlineView(mac), nil, nil
	}
	// 2. IPv4 exact.
	if ipv4Int(target) != 0 || strings.Count(target, ".") == 3 {
		for i := range s.devices {
			d := &s.devices[i]
			if d.IP == target {
				return d, nil, nil
			}
			for _, extra := range d.ExtraIPs {
				if extra == target {
					return d, nil, nil
				}
			}
		}
		return nil, nil, nil
	}
	// 3. Name: exact (case-insensitive) then unique substring.
	lower := strings.ToLower(target)
	var exact, partial []*deviceView
	for i := range s.devices {
		d := &s.devices[i]
		for _, n := range d.nameCandidates() {
			nl := strings.ToLower(n)
			if nl == lower {
				exact = append(exact, d)
				break
			}
			if strings.Contains(nl, lower) {
				partial = append(partial, d)
				break
			}
		}
	}
	// Also search 终端名称管理 entries and ACL rules for MACs not online.
	for _, extra := range s.offlineNameMatches(lower) {
		if extra.DisplayName == target || strings.EqualFold(extra.DisplayName, target) {
			exact = appendIfMissing(exact, extra)
		} else {
			partial = appendIfMissing(partial, extra)
		}
	}
	switch {
	case len(exact) == 1:
		return exact[0], nil, nil
	case len(exact) > 1:
		return nil, exact, nil
	case len(partial) == 1:
		return partial[0], nil, nil
	case len(partial) > 1:
		return nil, partial, nil
	}
	return nil, nil, nil
}

func (d *deviceView) nameCandidates() []string {
	out := []string{d.DisplayName, d.TermName, d.Hostname, d.DHCPHostname}
	return out
}

func appendIfMissing(list []*deviceView, v *deviceView) []*deviceView {
	for _, e := range list {
		if e.MAC == v.MAC {
			return list
		}
	}
	return append(list, v)
}

// offlineNameMatches returns placeholder views for MACs that are named in
// 终端名称管理 or in ACL rules but are not in monitor_lanip right now.
func (s *deviceSnapshot) offlineNameMatches(lower string) []*deviceView {
	var out []*deviceView
	if s.names != nil {
		for _, n := range s.names {
			if _, online := s.byMAC[n.MAC]; online {
				continue
			}
			if strings.Contains(strings.ToLower(n.Name), lower) {
				v := s.offlineView(n.MAC)
				v.DisplayName = n.Name
				v.NameSource = "终端名称管理"
				out = append(out, v)
			}
		}
	}
	if s.acl != nil {
		for _, rule := range s.acl.Rules {
			for _, m := range rule.MACs {
				if _, online := s.byMAC[m]; online {
					continue
				}
				name := rule.TermName
				if name == "" {
					name = rule.TagName
				}
				if strings.Contains(strings.ToLower(name), lower) {
					v := s.offlineView(m)
					if v.DisplayName == "未知设备" {
						v.DisplayName = name
						v.NameSource = "MAC 访问控制"
					}
					out = appendIfMissing(out, v)
				}
			}
		}
	}
	return out
}

// offlineView builds a placeholder for a MAC not in the terminal table.
func (s *deviceSnapshot) offlineView(mac string) *deviceView {
	v := &deviceView{LanDevice: adapter.LanDevice{MAC: mac}}
	v.DisplayName = "未知设备"
	v.NameSource = ""
	if s.names != nil {
		for _, n := range s.names {
			if n.MAC == mac && n.Name != "" {
				v.DisplayName = n.Name
				v.NameSource = "终端名称管理"
			}
		}
	}
	s.applyBlockState(v)
	return v
}

// ─── Duration parsing ────────────────────────────────────────────────────────

// MinBlockDuration / MaxBlockDuration bound timed blocks.
const (
	MinBlockDuration = time.Minute
	MaxBlockDuration = 7 * 24 * time.Hour
)

// parseBlockDuration accepts "30m", "2h", "1h30m", "1d", bare minutes, or
// "HH:MM" meaning "until the next occurrence of that wall-clock time" in loc.
func parseBlockDuration(s string, now time.Time, loc *time.Location) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("缺少时长")
	}
	// HH:MM → wall-clock deadline.
	if len(s) == 5 && s[2] == ':' {
		h, err1 := strconv.Atoi(s[:2])
		m, err2 := strconv.Atoi(s[3:])
		if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return 0, fmt.Errorf("时间格式 %q 无效（应为 HH:MM）", s)
		}
		deadline := time.Date(now.Year(), now.Month(), now.Day(), h, m, 0, 0, loc)
		if !deadline.After(now) {
			deadline = deadline.Add(24 * time.Hour)
		}
		return deadline.Sub(now), nil
	}
	// Compound "1h30m", "2d", "90" (minutes).
	var total time.Duration
	rest := s
	num := ""
	for _, r := range rest {
		if r >= '0' && r <= '9' {
			num += string(r)
			continue
		}
		if num == "" {
			return 0, fmt.Errorf("时长 %q 无效", s)
		}
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("时长 %q 无效", s)
		}
		switch r {
		case 'm', 'M':
			total += time.Duration(n) * time.Minute
		case 'h', 'H':
			total += time.Duration(n) * time.Hour
		case 'd', 'D':
			total += time.Duration(n) * 24 * time.Hour
		default:
			return 0, fmt.Errorf("时长 %q 无效（可用 30m、2h、1h30m、1d 或 HH:MM）", s)
		}
		num = ""
	}
	if num != "" {
		n, err := strconv.ParseInt(num, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("时长 %q 无效", s)
		}
		total += time.Duration(n) * time.Minute
	}
	if total < MinBlockDuration {
		return 0, fmt.Errorf("时长 %q 太短，至少 1 分钟", s)
	}
	if total > MaxBlockDuration {
		return 0, fmt.Errorf("时长 %q 超过 7 天，请改用永久断网", s)
	}
	return total, nil
}

// looksLikeDuration reports whether s parses as a valid duration (used to
// decide whether the trailing token of /device_block is the duration).
func looksLikeDuration(s string, now time.Time, loc *time.Location) bool {
	_, err := parseBlockDuration(s, now, loc)
	return err == nil
}

// durationShaped reports whether s has the *shape* of a duration or HH:MM
// time even if it is out of range ("8d", "10081m", "0"). Such a trailing token
// is almost never a device name, so a parse error should be shown to the user
// rather than silently treating it as part of the target.
func durationShaped(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) == 5 && s[2] == ':' {
		return true
	}
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r == 'm' || r == 'h' || r == 'd') {
			return false
		}
	}
	return strings.Trim(s, "0123456789") != ""
}

// splitBlockArgs splits "<target...> [duration]" so that only a trailing token
// that parses as a duration is taken as the duration. A trailing token that is
// shaped like a duration but invalid (e.g. "8d") yields the duration error.
func splitBlockArgs(args []string, now time.Time, loc *time.Location) (target string, dur time.Duration, timed bool, err error) {
	if len(args) == 0 {
		return "", 0, false, fmt.Errorf("用法：/device_block <设备> [时长]")
	}
	if len(args) >= 2 {
		last := args[len(args)-1]
		if looksLikeDuration(last, now, loc) {
			dur, err = parseBlockDuration(last, now, loc)
			if err != nil {
				return "", 0, false, err
			}
			return strings.Join(args[:len(args)-1], " "), dur, true, nil
		}
		if durationShaped(last) {
			// Surface "超过 7 天" instead of "找不到设备「电视 8d」".
			if _, perr := parseBlockDuration(last, now, loc); perr != nil {
				return "", 0, false, perr
			}
		}
	}
	return strings.Join(args, " "), 0, false, nil
}

// ─── Formatting helpers ──────────────────────────────────────────────────────

// formatBytes renders bytes with 1024 steps and one decimal, e.g. 3.2GB.
func formatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// formatRate renders bytes/s like 1.2MB/s.
func formatRate(n int64) string {
	return formatBytes(n) + "/s"
}

// formatDuration renders Chinese durations: 5分, 3小时12分, 2天4小时.
func formatDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Minute)
	days := int64(d / (24 * time.Hour))
	d -= time.Duration(days) * 24 * time.Hour
	hours := int64(d / time.Hour)
	d -= time.Duration(hours) * time.Hour
	mins := int64(d / time.Minute)
	switch {
	case days > 0:
		if hours > 0 {
			return fmt.Sprintf("%d天%d小时", days, hours)
		}
		return fmt.Sprintf("%d天", days)
	case hours > 0:
		if mins > 0 {
			return fmt.Sprintf("%d小时%d分", hours, mins)
		}
		return fmt.Sprintf("%d小时", hours)
	default:
		return fmt.Sprintf("%d分", mins)
	}
}

// formatClock renders "11-28 21:30" in loc.
func formatClock(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("01-02 15:04")
}

// onlineDuration is how long the device has been online per its row.
func (d *deviceView) onlineDuration(now time.Time) (time.Duration, bool) {
	if d.OnlineSince != nil {
		return now.Sub(*d.OnlineSince), true
	}
	if d.OnlineSecs != nil {
		return time.Duration(*d.OnlineSecs) * time.Second, true
	}
	return 0, false
}

// trimDisplay shortens s to at most max display columns (wide runes = 2).
func trimDisplay(s string, max int) string {
	s = strings.TrimSpace(s)
	if dispWidth(s) <= max {
		return s
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := runeWidth(r)
		if w+rw > max-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + "…"
}

func runeWidth(r rune) int {
	if isWide(r) {
		return 2
	}
	return 1
}

// truncateHTML cuts a rendered message to Telegram's limit, keeping whole
// lines and appending a remainder note. Telegram counts UTF-16 code units
// (after entities); we stay under 4000 runes which is safely below 4096 for
// CJK-heavy text (each BMP rune is one unit).
func truncateHTML(s string, max int) (string, int) {
	if utf8.RuneCountInString(s) <= max {
		return s, 0
	}
	lines := strings.Split(s, "\n")
	var b strings.Builder
	n := 0
	for i, line := range lines {
		l := utf8.RuneCountInString(line) + 1
		if n+l > max-40 {
			rest := countRemainingDevices(lines[i:])
			return strings.TrimRight(b.String(), "\n") + fmt.Sprintf("\n…还有 %d 台，请用 /devices <关键词> 缩小范围", rest), rest
		}
		b.WriteString(line)
		b.WriteString("\n")
		n += l
	}
	return b.String(), 0
}

// countRemainingDevices counts device entries (lines starting with "•")
// from the given lines onward.
func countRemainingDevices(lines []string) int {
	n := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "•") {
			n++
		}
	}
	return n
}

// esc is a short alias for html.EscapeString.
func esc(s string) string { return html.EscapeString(s) }
