package runner

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/telegram"
)

// ─── callback_data codec ─────────────────────────────────────────────────────

// dv: scheme: "dv:<action>:<mac12>[:<arg>]". mac12 keeps it well under 64 bytes.
const (
	cbPrefix  = "dv:"
	cbOpen    = "o" // open card in a new message
	cbInfo    = "i" // refresh card in place
	cbBlock   = "b" // permanent block
	cbTimed   = "t" // timed block, arg = minutes
	cbUnblock = "u" // unblock
	cbUnlist  = "x" // unblock from the /device_blocked list
	cbRename  = "r" // start rename flow
	cbList    = "l" // list page, arg = page number
)

type dvCallback struct {
	Action string
	MAC    string // normalised colon form ("" for list actions)
	Arg    string
}

// encodeDV renders a callback payload. It panics on oversize only in tests;
// the production format is fixed-length and always fits.
func encodeDV(action, mac, arg string) string {
	if mac == "" {
		// List-style payloads have no MAC: "dv:l:<page>".
		return cbPrefix + action + ":" + arg
	}
	return cbPrefix + action + ":" + adapter.MAC12(mac) + optArg(arg)
}

func optArg(arg string) string {
	if arg == "" {
		return ""
	}
	return ":" + arg
}

// decodeDV parses a callback payload; ok is false for anything that is not
// a well-formed dv: payload.
func decodeDV(data string) (dvCallback, bool) {
	if !strings.HasPrefix(data, cbPrefix) {
		return dvCallback{}, false
	}
	parts := strings.Split(strings.TrimPrefix(data, cbPrefix), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return dvCallback{}, false
	}
	cb := dvCallback{Action: parts[0]}
	switch cb.Action {
	case cbOpen, cbInfo, cbBlock, cbUnblock, cbUnlist, cbRename:
		if len(parts) != 2 {
			return dvCallback{}, false
		}
		mac := adapter.NormalizeMAC(parts[1])
		if mac == "" {
			return dvCallback{}, false
		}
		cb.MAC = mac
	case cbTimed:
		if len(parts) != 3 {
			return dvCallback{}, false
		}
		mac := adapter.NormalizeMAC(parts[1])
		if mac == "" {
			return dvCallback{}, false
		}
		mins, err := strconv.Atoi(parts[2])
		if err != nil || mins <= 0 {
			return dvCallback{}, false
		}
		cb.MAC = mac
		cb.Arg = parts[2]
	case cbList:
		// Encoded as "dv:l:<page>" (no MAC); tolerate a stray empty MAC slot.
		pageStr := parts[len(parts)-1]
		page, err := strconv.Atoi(pageStr)
		if err != nil || page < 0 {
			return dvCallback{}, false
		}
		cb.Arg = pageStr
	default:
		return dvCallback{}, false
	}
	return cb, true
}

// ─── Keyboards ───────────────────────────────────────────────────────────────

// deviceKeyboard builds the card keyboard. Protected devices get no block buttons.
func deviceKeyboard(v *deviceView) telegram.InlineKeyboard {
	mac := v.MAC
	var rows telegram.InlineKeyboard
	switch {
	case v.Protected:
		rows = append(rows, kbRow(reloadButton(mac)))
	case v.Blocked:
		// Own or manual rule: 恢复 handles both (deletes own, disables manual).
		rows = append(rows,
			kbRow(
				telegram.InlineKeyboardButton{Text: "✅ 恢复联网", CallbackData: encodeDV(cbUnblock, mac, "")},
				reloadButton(mac),
			),
			kbRow(renameButton(mac)),
		)
	default:
		rows = append(rows,
			kbRow(
				telegram.InlineKeyboardButton{Text: "🚫 断网", CallbackData: encodeDV(cbBlock, mac, "")},
				telegram.InlineKeyboardButton{Text: "⏱ 30分钟", CallbackData: encodeDV(cbTimed, mac, "30")},
				telegram.InlineKeyboardButton{Text: "⏱ 1小时", CallbackData: encodeDV(cbTimed, mac, "60")},
				telegram.InlineKeyboardButton{Text: "⏱ 2小时", CallbackData: encodeDV(cbTimed, mac, "120")},
			),
			kbRow(renameButton(mac), reloadButton(mac)),
		)
	}
	return rows
}

// row builds one keyboard row.
func kbRow(buttons ...telegram.InlineKeyboardButton) []telegram.InlineKeyboardButton {
	return buttons
}

func reloadButton(mac string) telegram.InlineKeyboardButton {
	return telegram.InlineKeyboardButton{Text: "🔄 刷新", CallbackData: encodeDV(cbInfo, mac, "")}
}

func renameButton(mac string) telegram.InlineKeyboardButton {
	return telegram.InlineKeyboardButton{Text: "✏️ 改名", CallbackData: encodeDV(cbRename, mac, "")}
}

func detailButton(mac string) telegram.InlineKeyboardButton {
	return telegram.InlineKeyboardButton{Text: "📋 详情", CallbackData: encodeDV(cbOpen, mac, "")}
}

// newDeviceKeyboard is attached to 新设备接入 pushes.
func newDeviceKeyboard(mac string) telegram.InlineKeyboard {
	return telegram.InlineKeyboard{
		{{Text: "🚫 断网", CallbackData: encodeDV(cbBlock, mac, "")}, {Text: "⏱ 1小时", CallbackData: encodeDV(cbTimed, mac, "60")}},
		{renameButton(mac), detailButton(mac)},
	}
}

// listKeyboard paginates /devices. page is 0-based.
func listKeyboard(page, totalPages int) telegram.InlineKeyboard {
	row := []telegram.InlineKeyboardButton{}
	if page > 0 {
		row = append(row, telegram.InlineKeyboardButton{Text: "◀ 上一页", CallbackData: encodeDV(cbList, "", strconv.Itoa(page-1))})
	}
	row = append(row, telegram.InlineKeyboardButton{Text: "🔄 刷新", CallbackData: encodeDV(cbList, "", strconv.Itoa(page))})
	if page+1 < totalPages {
		row = append(row, telegram.InlineKeyboardButton{Text: "下一页 ▶", CallbackData: encodeDV(cbList, "", strconv.Itoa(page+1))})
	}
	return telegram.InlineKeyboard{row}
}

// blockedListKeyboard gives each blocked device a 恢复 button (max 20).
func blockedListKeyboard(devs []*deviceView) telegram.InlineKeyboard {
	var rows telegram.InlineKeyboard
	var row []telegram.InlineKeyboardButton
	for i, d := range devs {
		if i >= maxBlockedButtons {
			break
		}
		row = append(row, telegram.InlineKeyboardButton{
			Text:         "✅ 恢复 " + trimDisplay(d.DisplayName, 10),
			CallbackData: encodeDV(cbUnlist, d.MAC, ""),
		})
		if len(row) == 2 {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

const (
	devicesPerPage      = 15
	maxFilteredDevices  = 25
	maxBlockedButtons   = 20
	maxCandidateButtons = 10
	// maxMessageRunes is the soft cap; Telegram rejects > 4096 UTF-16 units.
	maxMessageRunes = 4000
)

// ─── Rendering ───────────────────────────────────────────────────────────────

// renderDeviceCard renders the HTML card. notice, when non-empty, is a leading
// result line (e.g. "🚫 X 已断网").
func (s *deviceSnapshot) renderDeviceCard(v *deviceView, notice string, now time.Time) string {
	var b strings.Builder
	if notice != "" {
		b.WriteString(notice + "\n\n")
	}
	title := esc(v.DisplayName)
	if v.Protected {
		title += " 🛡"
	}
	if v.Blocked {
		title += " 🚫"
	}
	b.WriteString("<b>" + title + "</b>")
	if v.NameSource != "" {
		b.WriteString(" <i>(" + esc(v.NameSource) + ")</i>")
	}
	b.WriteString("\n")
	if v.NameSource != "主机名" && v.Hostname != "" {
		b.WriteString("主机名: " + esc(v.Hostname) + "\n")
	}
	if v.DHCPHostname != "" && v.NameSource != "DHCP 主机名" {
		b.WriteString("DHCP: " + esc(v.DHCPHostname) + "\n")
	}
	if v.IP != "" {
		ip := esc(v.IP)
		if len(v.ExtraIPs) > 0 {
			ip += " (" + esc(strings.Join(v.ExtraIPs, ", ")) + ")"
		}
		b.WriteString("IP: <code>" + ip + "</code>\n")
	} else {
		b.WriteString("IP: <i>离线</i>\n")
	}
	mac := "<code>" + esc(v.MAC) + "</code>"
	if adapter.IsRandomMAC(v.MAC) {
		mac += " <i>随机 MAC</i>"
	}
	b.WriteString("MAC: " + mac + "\n")
	if v.ClientVendor != "" || v.ClientModel != "" {
		b.WriteString("识别: " + esc(strings.TrimSpace(v.ClientVendor+" "+v.ClientModel)) + " <i>(仅供参考)</i>\n")
	}
	if conn := connectionText(v); conn != "" {
		b.WriteString("连接: " + esc(conn) + "\n")
	}
	if v.OnlineSince != nil {
		b.WriteString("上线: " + esc(formatClock(*v.OnlineSince, s.loc)))
		if d, ok := v.onlineDuration(now); ok {
			b.WriteString("，在线 " + esc(formatDuration(d)))
		}
		b.WriteString("\n")
	} else if v.IP != "" {
		b.WriteString("上线: 未知\n")
	}
	if v.IP != "" {
		label := s.trafficLabel()
		if v.TodayTotal != nil {
			b.WriteString(fmt.Sprintf("%s流量: <b>%s</b>\n", label, formatBytes(*v.TodayTotal)))
		} else {
			b.WriteString(fmt.Sprintf("%s流量: <b>%s</b>\n", label, formatBytes(v.TotalUp+v.TotalDown)))
		}
		b.WriteString(fmt.Sprintf("本次 ↓%s / ↑%s\n", formatBytes(v.TotalDown), formatBytes(v.TotalUp)))
		b.WriteString(fmt.Sprintf("实时 ↓%s · ↑%s · 连接 %d\n", formatRate(v.RateDown), formatRate(v.RateUp), v.ConnectNum))
	}
	if v.Protected {
		b.WriteString("🛡 受保护设备（不可断网）\n")
	}
	if s.aclErr != nil {
		b.WriteString("⚠️ 断网状态未知（读取 MAC 访问控制失败）\n")
	} else if s.acl != nil && s.acl.Mode == adapter.MACACLWhitelist {
		b.WriteString("⚠️ 白名单模式，断网状态未知\n")
	} else if txt := v.BlockStateText(s.loc); txt != "" {
		b.WriteString(txt + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

func connectionText(v *deviceView) string {
	var parts []string
	if v.ConnectType != "" {
		parts = append(parts, v.ConnectType)
	}
	if v.UplinkDev != "" {
		up := v.UplinkDev
		if v.UplinkAddr != "" {
			up += " (" + v.UplinkAddr + ")"
		}
		parts = append(parts, "via "+up)
	}
	if v.Signal > 0 {
		parts = append(parts, fmt.Sprintf("信号 %d", v.Signal))
	}
	if v.Interface != "" {
		parts = append(parts, v.Interface)
	}
	return strings.Join(parts, " · ")
}

// renderDeviceList renders a page of the sorted list. filter is a substring
// filter (name/hostname/IP/MAC); when set, pagination is disabled.
func (s *deviceSnapshot) renderDeviceList(filter string, page int, now time.Time) (text string, totalPages int, shown int) {
	devs := s.devices
	if filter != "" {
		devs = s.filterDevices(filter)
	}
	label := s.trafficLabel()
	var header string
	if filter != "" {
		header = fmt.Sprintf("📱 <b>设备</b>（关键词 %s，%d 台）\n", esc(filter), len(devs))
	} else {
		totalPages := (len(devs) + devicesPerPage - 1) / devicesPerPage
		if totalPages == 0 {
			totalPages = 1
		}
		if page >= totalPages {
			page = totalPages - 1
		}
		if page < 0 {
			page = 0
		}
		header = fmt.Sprintf("📱 <b>在线设备</b> %d 台 · %s流量合计 %s · 已断网 %d 台 · 第 %d/%d 页\n",
			len(devs), label, formatBytes(s.TrafficTotal(devs)), s.countBlocked(devs), page+1, totalPages)
		devs = slicePage(devs, page, devicesPerPage)
		totalPages = maxInt(1, (len(s.devices)+devicesPerPage-1)/devicesPerPage)
		return header + s.renderDeviceLines(devs, now, filter == ""), totalPages, len(devs)
	}
	totalPages = 1
	if len(devs) > maxFilteredDevices {
		devs = devs[:maxFilteredDevices]
	}
	return header + s.renderDeviceLines(devs, now, false) + s.truncationNote(len(devs), len(s.filterDevices(filter))), totalPages, len(devs)
}

func (s *deviceSnapshot) truncationNote(shown, total int) string {
	if total > shown {
		return fmt.Sprintf("\n…还有 %d 台未显示，请用更精确的关键词", total-shown)
	}
	return ""
}

// renderDeviceLines renders two lines per device: name + IP, then traffic/rate/uptime.
func (s *deviceSnapshot) renderDeviceLines(devs []deviceView, now time.Time, offlineNote bool) string {
	var b strings.Builder
	for i := range devs {
		d := &devs[i]
		name := trimDisplay(d.DisplayName, 24)
		if d.Protected {
			name += " 🛡"
		}
		if d.Blocked {
			name += " 🚫"
		}
		ip := d.IP
		if ip == "" {
			ip = "离线"
		}
		b.WriteString(fmt.Sprintf("• <b>%s</b> <code>%s</code>\n", esc(name), esc(ip)))
		b.WriteString("   " + esc(s.trafficCell(d)) + " · " + esc(rateCell(d)))
		if dur, ok := d.onlineDuration(now); ok {
			b.WriteString(" · " + esc(formatDuration(dur)))
		}
		b.WriteString("\n")
	}
	out := strings.TrimRight(b.String(), "\n")
	if offlineNote {
		if n := s.countOfflineBlocked(); n > 0 {
			out += fmt.Sprintf("\n\n另有 %d 台已断网设备当前离线，见 /device_blocked", n)
		}
	}
	if s.aclErr != nil {
		out += "\n\n⚠️ 断网状态未知（读取 MAC 访问控制失败）"
	} else if s.acl != nil && s.acl.Mode == adapter.MACACLWhitelist {
		out += "\n\n⚠️ 白名单模式，未显示断网状态"
	}
	return out
}

func (s *deviceSnapshot) trafficCell(d *deviceView) string {
	t := trafficOf(d, s.hasToday)
	if !s.hasToday {
		return "本次 " + formatBytes(t)
	}
	return "今日 " + formatBytes(t)
}

func rateCell(d *deviceView) string {
	return "↓" + formatRate(d.RateDown) + " ↑" + formatRate(d.RateUp)
}

// filterDevices keeps devices whose name/hostname/IP/MAC contains the filter.
func (s *deviceSnapshot) filterDevices(filter string) []deviceView {
	lower := strings.ToLower(strings.TrimSpace(filter))
	var out []deviceView
	for i := range s.devices {
		d := &s.devices[i]
		hay := strings.ToLower(strings.Join([]string{d.DisplayName, d.TermName, d.Hostname, d.DHCPHostname, d.IP, d.MAC, strings.Join(d.ExtraIPs, " ")}, " "))
		if strings.Contains(hay, lower) {
			out = append(out, *d)
		}
	}
	return out
}

func (s *deviceSnapshot) countBlocked(devs []deviceView) int {
	n := 0
	for i := range devs {
		if devs[i].Blocked {
			n++
		}
	}
	return n
}

// countOfflineBlocked counts enabled rules whose MACs are not online.
func (s *deviceSnapshot) countOfflineBlocked() int {
	if s.acl == nil {
		return 0
	}
	n := 0
	for _, r := range s.acl.Rules {
		if !r.Enabled {
			continue
		}
		online := false
		for _, m := range r.MACs {
			if _, ok := s.byMAC[m]; ok {
				online = true
			}
		}
		if !online {
			n++
		}
	}
	return n
}

// blockedViews returns a view for every MAC covered by an enabled rule,
// including offline ones, sorted by name.
func (s *deviceSnapshot) blockedViews() []*deviceView {
	if s.acl == nil {
		return nil
	}
	var out []*deviceView
	seen := map[string]bool{}
	for _, r := range s.acl.Rules {
		if !r.Enabled {
			continue
		}
		for _, m := range r.MACs {
			if seen[m] {
				continue
			}
			seen[m] = true
			if d, ok := s.byMAC[m]; ok {
				out = append(out, d)
			} else {
				v := s.offlineView(m)
				if v.DisplayName == "未知设备" {
					if n := firstNonEmpty(r.TermName, r.TagName); n != "" {
						v.DisplayName = n
						v.NameSource = "MAC 访问控制"
					}
				}
				out = append(out, v)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].DisplayName < out[j].DisplayName })
	return out
}

// renderBlockedList renders /device_blocked.
func (s *deviceSnapshot) renderBlockedList(notice string, now time.Time) string {
	var b strings.Builder
	if notice != "" {
		b.WriteString(notice + "\n\n")
	}
	if s.aclErr != nil {
		return b.String() + "❌ 读取 MAC 访问控制失败：" + esc(s.aclErr.Error())
	}
	if s.acl == nil {
		return b.String() + "❌ 无法读取 MAC 访问控制"
	}
	views := s.blockedViews()
	b.WriteString(fmt.Sprintf("🚫 <b>已断网设备</b> %d 台\n", len(views)))
	if s.acl.Mode == adapter.MACACLWhitelist {
		b.WriteString("⚠️ 当前为白名单模式：以下为白名单内设备，并未被拦截\n")
	}
	if len(views) == 0 {
		b.WriteString("（无）")
		return b.String()
	}
	for _, v := range views {
		ip := v.IP
		if ip == "" {
			ip = "离线"
		}
		state := v.BlockStateText(s.loc)
		if v.IP == "" {
			// offlineView has no block state applied for names; derive from rule
			state = "🚫 已断网"
		}
		b.WriteString(fmt.Sprintf("• <b>%s</b> <code>%s</code> · <code>%s</code>\n   %s\n", esc(trimDisplay(v.DisplayName, 24)), esc(ip), esc(v.MAC), esc(state)))
	}
	return strings.TrimRight(b.String(), "\n")
}

func slicePage(v []deviceView, page, size int) []deviceView {
	start := page * size
	if start >= len(v) {
		return nil
	}
	end := start + size
	if end > len(v) {
		end = len(v)
	}
	return v[start:end]
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// listButtons builds one button per device (2 per row) for the current page.
func listButtons(devs []deviceView) telegram.InlineKeyboard {
	var rows telegram.InlineKeyboard
	var row []telegram.InlineKeyboardButton
	for i := range devs {
		d := &devs[i]
		last := d.IP
		if i := strings.LastIndex(last, "."); i >= 0 {
			last = last[i+1:]
		}
		label := trimDisplay(d.DisplayName, 12) + " ·" + last
		row = append(row, telegram.InlineKeyboardButton{Text: label, CallbackData: encodeDV(cbOpen, d.MAC, "")})
		if len(row) == 2 {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// candidateKeyboard renders up to maxCandidateButtons open-card buttons.
func candidateKeyboard(cands []*deviceView) telegram.InlineKeyboard {
	var rows telegram.InlineKeyboard
	var row []telegram.InlineKeyboardButton
	for i, d := range cands {
		if i >= maxCandidateButtons {
			break
		}
		label := trimDisplay(d.DisplayName, 12)
		if d.IP != "" {
			label += " ·" + lastIPOctet(d.IP)
		} else {
			label += " ·" + d.MAC[len(d.MAC)-5:]
		}
		row = append(row, telegram.InlineKeyboardButton{Text: label, CallbackData: encodeDV(cbOpen, d.MAC, "")})
		if len(row) == 2 {
			rows = append(rows, row)
			row = nil
		}
	}
	if len(row) > 0 {
		rows = append(rows, row)
	}
	return rows
}

// firstNonEmpty returns the first non-blank string.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func lastIPOctet(ip string) string {
	if i := strings.LastIndex(ip, "."); i >= 0 {
		return ip[i+1:]
	}
	return ip
}

// renderNewDevicePush is the 🆕 message for a first-seen MAC.
func renderNewDevicePush(v *deviceView, loc *time.Location, now time.Time, test bool) string {
	var b strings.Builder
	title := "🆕 <b>新设备接入</b>"
	if test {
		title = "🧪 <b>新设备接入（测试）</b>"
	}
	b.WriteString(title + "\n")
	b.WriteString("名称: " + esc(v.DisplayName) + "\n")
	if v.Hostname != "" && v.Hostname != v.DisplayName {
		b.WriteString("主机名: " + esc(v.Hostname) + "\n")
	}
	b.WriteString("IP: <code>" + esc(v.IP) + "</code>\n")
	b.WriteString("MAC: <code>" + esc(v.MAC) + "</code>")
	if adapter.IsRandomMAC(v.MAC) {
		b.WriteString("\n⚠️ 随机 MAC，可能是已知设备更换了私有地址")
	}
	b.WriteString("\n")
	if v.ClientVendor != "" || v.ClientModel != "" {
		b.WriteString("识别: " + esc(strings.TrimSpace(v.ClientVendor+" "+v.ClientModel)) + " <i>(仅供参考)</i>\n")
	}
	if conn := connectionText(v); conn != "" {
		b.WriteString("连接: " + esc(conn) + "\n")
	}
	b.WriteString("发现: " + esc(formatClock(now, loc)))
	return b.String()
}

// renderExpiryPush is the ✅ notice after a timed block expired.
func renderExpiryPush(name string) string {
	if name == "" {
		name = "设备"
	}
	return fmt.Sprintf("✅ %s 定时断网已到期，已恢复联网", esc(name))
}

// renderCandidates renders the ambiguous-target message.
func renderCandidates(target string, cands []*deviceView) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("⚠️ <b>%s</b> 匹配到 %d 台设备，请指定 IP 或 MAC：\n", esc(target), len(cands)))
	for i, d := range cands {
		if i >= maxCandidateButtons {
			b.WriteString(fmt.Sprintf("…还有 %d 台\n", len(cands)-maxCandidateButtons))
			break
		}
		ip := d.IP
		if ip == "" {
			ip = "离线"
		}
		b.WriteString(fmt.Sprintf("• %s <code>%s</code> <code>%s</code>\n", esc(trimDisplay(d.DisplayName, 24)), esc(ip), esc(d.MAC)))
	}
	return b.String()
}
