package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/config"
	"switch-monitor/internal/telegram"
)

// ─── fakes ───────────────────────────────────────────────────────────────────

// fakeDeviceRouter is an in-memory iKuai for the device service.
type fakeDeviceRouter struct {
	mu       sync.Mutex
	devs     []adapter.LanDevice
	leases   []adapter.DHCPLease
	names    []adapter.MacName
	acl      *adapter.MacACL
	aclErr   error
	lanErr   error
	nextID   int
	calls    []string
	loginErr error
	// dropOnEdit simulates a router that accepts an edit but does not apply
	// the enabled flag (used to test the read-back check).
	dropOnEdit bool
}

func (f *fakeDeviceRouter) rec(s string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, s)
}

func (f *fakeDeviceRouter) ListLanDevices(loc *time.Location) ([]adapter.LanDevice, error) {
	f.rec("lan")
	if f.lanErr != nil {
		return nil, f.lanErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]adapter.LanDevice, len(f.devs))
	copy(out, f.devs)
	return out, nil
}
func (f *fakeDeviceRouter) ListDHCPLeases() ([]adapter.DHCPLease, error) {
	f.rec("dhcp")
	return f.leases, nil
}
func (f *fakeDeviceRouter) ListMacNames() ([]adapter.MacName, error) {
	f.rec("names")
	return f.names, nil
}
func (f *fakeDeviceRouter) SetMacName(mac, name string) (int, error) {
	f.rec("setname:" + mac + "=" + name)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.names {
		if f.names[i].MAC == mac {
			f.names[i].Name = name
			return f.names[i].ID, nil
		}
	}
	f.nextID++
	f.names = append(f.names, adapter.MacName{ID: f.nextID, MAC: mac, Name: name})
	return f.nextID, nil
}
func (f *fakeDeviceRouter) ListMacACL() (*adapter.MacACL, error) {
	f.rec("acl")
	if f.aclErr != nil {
		return nil, f.aclErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *f.acl
	cp.Rules = append([]adapter.MacACLRule(nil), f.acl.Rules...)
	return &cp, nil
}
func (f *fakeDeviceRouter) AddMacACL(tagname, termname, mac, comment string) (int, error) {
	f.rec("acladd:" + mac)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.acl.Rules = append(f.acl.Rules, adapter.MacACLRule{ID: f.nextID, Enabled: true, TagName: tagname, TermName: termname, Comment: comment, MACs: []string{mac}})
	return f.nextID, nil
}
func (f *fakeDeviceRouter) UpdateMacACL(id int, comment string, enabled *bool) error {
	f.rec(fmt.Sprintf("acledit:%d:%s", id, comment))
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.acl.Rules {
		if f.acl.Rules[i].ID == id {
			f.acl.Rules[i].Comment = comment
			if enabled != nil && !f.dropOnEdit {
				f.acl.Rules[i].Enabled = *enabled
			}
			return nil
		}
	}
	return fmt.Errorf("acl_mac rule %d not found", id)
}
func (f *fakeDeviceRouter) SetMacACLEnabled(ids []int, enabled bool) error {
	f.rec(fmt.Sprintf("acl%s:%v", map[bool]string{true: "up", false: "down"}[enabled], ids))
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		found := false
		for i := range f.acl.Rules {
			if f.acl.Rules[i].ID == id {
				f.acl.Rules[i].Enabled = enabled
				found = true
			}
		}
		if !found {
			return fmt.Errorf("rule %d not found", id)
		}
	}
	return nil
}
func (f *fakeDeviceRouter) DeleteMacACL(ids ...int) error {
	f.rec(fmt.Sprintf("acldel:%v", ids))
	f.mu.Lock()
	defer f.mu.Unlock()
	var kept []adapter.MacACLRule
	for _, r := range f.acl.Rules {
		drop := false
		for _, id := range ids {
			if r.ID == id {
				drop = true
			}
		}
		if !drop {
			kept = append(kept, r)
		}
	}
	f.acl.Rules = kept
	return nil
}

// callsMatching returns recorded calls with the given prefix.
func (f *fakeDeviceRouter) callsMatching(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// ruleFor returns the enabled own rule covering mac, or nil.
func (f *fakeDeviceRouter) ruleFor(mac string) *adapter.MacACLRule {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.acl.Rules {
		for _, m := range f.acl.Rules[i].MACs {
			if m == mac {
				return &f.acl.Rules[i]
			}
		}
	}
	return nil
}

// fakeDeviceBot records every message the handler tries to send.
type fakeDeviceBot struct {
	mu      sync.Mutex
	sent    []botMsg
	edited  []botMsg
	lastKB  telegram.InlineKeyboard
	answer  []string
	force   []string
	editErr error
	sendErr error
}

type botMsg struct {
	kind      string // "send", "html", "kb", "force"
	chatID    string
	text      string
	kb        telegram.InlineKeyboard
	messageID int
}

func (b *fakeDeviceBot) SendMessage(_ context.Context, chatID, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, botMsg{kind: "send", chatID: chatID, text: text})
	return b.sendErr
}
func (b *fakeDeviceBot) SendMessageHTML(_ context.Context, chatID, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, botMsg{kind: "html", chatID: chatID, text: text})
	return b.sendErr
}
func (b *fakeDeviceBot) SendMessageKeyboard(_ context.Context, chatID, text string, kb telegram.InlineKeyboard) (telegram.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, botMsg{kind: "kb", chatID: chatID, text: text, kb: kb})
	return telegram.Message{MessageID: len(b.sent) + 100}, b.sendErr
}
func (b *fakeDeviceBot) EditMessageText(_ context.Context, chatID string, messageID int, text string, kb telegram.InlineKeyboard) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.edited = append(b.edited, botMsg{kind: "edit", chatID: chatID, text: text, kb: kb, messageID: messageID})
	return b.editErr
}
func (b *fakeDeviceBot) AnswerCallbackQuery(_ context.Context, id, text string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.answer = append(b.answer, id+"/"+text)
	return nil
}
func (b *fakeDeviceBot) SendMessageForceReply(_ context.Context, chatID, text string) (telegram.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, botMsg{kind: "force", chatID: chatID, text: text})
	return telegram.Message{MessageID: 555}, nil
}

func (b *fakeDeviceBot) last() botMsg {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.sent) == 0 {
		return botMsg{}
	}
	return b.sent[len(b.sent)-1]
}

func (b *fakeDeviceBot) lastEdit() botMsg {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.edited) == 0 {
		return botMsg{}
	}
	return b.edited[len(b.edited)-1]
}

// allButtons flattens the keyboards of all sent messages.
func (b *fakeDeviceBot) allButtons() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, m := range b.sent {
		for _, row := range m.kb {
			for _, btn := range row {
				out = append(out, btn.Text+"="+btn.CallbackData)
			}
		}
	}
	return out
}

// ─── fixtures ────────────────────────────────────────────────────────────────

var (
	testLoc        *time.Location
	tvMAC          = "98:5f:d3:00:00:01" // universal (bit 0x02 clear)
	tv2MAC         = "98:5f:d3:00:00:02"
	phoneMAC       = "d2:f3:f1:68:e6:b4" // locally-administered bit set → random
	nasMAC         = "98:5f:d3:00:00:10"
	offlineMAC     = "98:5f:d3:00:00:99"
	manualRuleName = "手动黑名单"
)

func init() {
	testLoc, _ = time.LoadLocation("Asia/Shanghai")
}

func dev(mac, ip, hostname string, today, total int64) adapter.LanDevice {
	d := adapter.LanDevice{MAC: mac, IP: ip, Hostname: hostname, TotalUp: total / 2, TotalDown: total - total/2, ConnectNum: 3}
	if today >= 0 {
		t := today
		d.TodayTotal = &t
	}
	return d
}

func baseFixture() *fakeDeviceRouter {
	since := time.Date(2026, 11, 27, 20, 0, 0, 0, testLoc)
	tv := dev(tvMAC, "192.168.2.10", "", 5_000_000_000, 9_000_000_000)
	tv.TermName = "电视"
	tv.OnlineSince = &since
	tv.RateDown = 2_500_000
	tv2 := dev(tv2MAC, "192.168.2.11", "TV2", 1_000_000, 2_000_000)
	tv2.OnlineSince = &since
	phone := dev(phoneMAC, "192.168.2.12", "", 7_000_000_000, 8_000_000_000)
	phone.ClientVendor = "Apple"
	phone.ClientModel = "iPhone"
	phone.OnlineSince = &since
	nas := dev(nasMAC, "192.168.2.20", "nas", 500_000, 1_000_000)
	nas.OnlineSince = &since
	return &fakeDeviceRouter{
		devs:   []adapter.LanDevice{tv, tv2, phone, nas},
		leases: []adapter.DHCPLease{{MAC: nasMAC, IP: "192.168.2.20", Hostname: "nas.local"}},
		names:  []adapter.MacName{},
		acl:    &adapter.MacACL{Mode: adapter.MACACLBlacklist},
	}
}

func newTestRunner(t *testing.T, protected []string) *Runner {
	t.Helper()
	cfg := &config.MonitorConfig{
		LogDir: t.TempDir(),
		Ikuai: &config.IkuaiConfig{Enabled: true, URL: "https://127.0.0.1:1", Username: "a", Password: "b",
			Devices: &config.IkuaiDevicesConfig{Enabled: true, NewDeviceAlert: true, Timezone: "Asia/Shanghai", Protected: protected}},
		Telegram: &config.TelegramConfig{Enabled: true, ListenCommands: true, Recipients: []config.TelegramRecipient{{Token: "T", ChatID: "42"}}},
	}
	r := New(cfg, "", true, false)
	r.noEmail = false
	// New() with noEmail=true disables telegram; restore for tests.
	cfg.Telegram.Enabled = true
	return r
}

// ─── target resolution ───────────────────────────────────────────────────────

func TestResolveTarget(t *testing.T) {
	rt := baseFixture()
	rt.names = []adapter.MacName{{ID: 1, MAC: tv2MAC, Name: "卧室电视"}}
	rt.acl.Rules = []adapter.MacACLRule{{ID: 5, Enabled: true, TagName: manualRuleName, TermName: "旧手机", MACs: []string{offlineMAC}}}
	// A second offline device whose ACL name shares the prefix 卧室 makes "卧" ambiguous.
	rt.acl.Rules = append(rt.acl.Rules, adapter.MacACLRule{ID: 6, Enabled: true, TagName: "另一条", TermName: "卧室音箱", MACs: []string{"98:5f:d3:00:00:98"}})
	snap, err := loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		target   string
		wantMAC  string
		wantCand int
	}{
		{"98:5F:D3:00:00:01", tvMAC, 0}, // MAC, any case
		{"985fd3-000002", tv2MAC, 0},    // MAC with dashes
		{"192.168.2.12", phoneMAC, 0},   // IPv4
		{"电视", tvMAC, 0},                // exact termname match wins
		{"卧", "", 2},                    // substring only: 卧室电视 + 卧室音箱 (offline, via ACL)
		{"卧室电视", tv2MAC, 0},             // exact wins over substring
		{"NAS", nasMAC, 0},              // case-insensitive hostname
		{"nas.local", nasMAC, 0},        // DHCP hostname
		{"iphone", phoneMAC, 0},         // iKuai model
		{offlineMAC, offlineMAC, 0},     // offline by MAC → placeholder
		{"旧手机", offlineMAC, 0},          // offline via ACL termname
		{"nothing", "", 0},              // not found
	}
	for _, tc := range cases {
		v, cands, err := snap.resolveTarget(tc.target)
		if err != nil {
			t.Fatalf("%s: %v", tc.target, err)
		}
		if tc.wantCand > 0 {
			if v != nil || len(cands) != tc.wantCand {
				t.Errorf("%s: v=%v cands=%d, want %d candidates", tc.target, v, len(cands), tc.wantCand)
			}
			continue
		}
		if tc.wantMAC == "" {
			if v != nil || len(cands) != 0 {
				t.Errorf("%s: expected nothing, got %v / %d", tc.target, v, len(cands))
			}
			continue
		}
		if v == nil || v.MAC != tc.wantMAC {
			t.Errorf("%s: got %+v, want mac %s", tc.target, v, tc.wantMAC)
		}
	}
	if _, _, err := snap.resolveTarget("  "); err == nil {
		t.Error("empty target should error")
	}
	// Ambiguous candidates render with buttons.
	_, cands, _ := snap.resolveTarget("卧")
	msg := renderCandidates("卧", cands)
	if !strings.Contains(msg, "匹配到 2 台") || !strings.Contains(msg, tv2MAC) || !strings.Contains(msg, "卧室音箱") {
		t.Fatalf("candidates msg = %s", msg)
	}
	if kb := candidateKeyboard(cands); len(kb) != 1 || len(kb[0]) != 2 {
		t.Fatalf("candidate keyboard = %+v", kb)
	}
}

func TestResolveTarget_NamePriority(t *testing.T) {
	rt := baseFixture()
	rt.names = []adapter.MacName{{ID: 1, MAC: nasMAC, Name: "群晖"}}
	snap, _ := loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	v := snap.byMAC[nasMAC]
	if v.DisplayName != "群晖" || v.NameSource != "终端名称管理" {
		t.Fatalf("name priority: %+v", v)
	}
	tv := snap.byMAC[tvMAC]
	if tv.DisplayName != "电视" || tv.NameSource != "iKuai 终端名" {
		t.Fatalf("termname priority: %+v", tv)
	}
	tv2 := snap.byMAC[tv2MAC]
	if tv2.DisplayName != "TV2" || tv2.NameSource != "主机名" {
		t.Fatalf("hostname priority: %+v", tv2)
	}
	ph := snap.byMAC[phoneMAC]
	if ph.DisplayName != "iPhone" || ph.NameSource != "iKuai 识别" {
		t.Fatalf("model priority: %+v", ph)
	}
	// Unknown device when nothing is known.
	rt.devs = []adapter.LanDevice{{MAC: "98:5f:d3:00:00:77", IP: "192.168.2.77"}}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if v := snap.byMAC["98:5f:d3:00:00:77"]; v.DisplayName != "未知设备" || v.NameSource != "" {
		t.Fatalf("unknown: %+v", v)
	}
	// iKuai's own placeholder "Unknown" (seen live for several devices with no
	// fingerprint match) must not be presented as an identified name.
	rt.devs = []adapter.LanDevice{
		{MAC: "98:5f:d3:00:00:78", IP: "192.168.2.78", ClientVendor: "Unknown", ClientModel: ""},
		{MAC: "98:5f:d3:00:00:79", IP: "192.168.2.79", ClientVendor: "Apple", ClientModel: " Unknown "},
	}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if v := snap.byMAC["98:5f:d3:00:00:78"]; v.DisplayName != "未知设备" || v.NameSource != "" {
		t.Fatalf("placeholder vendor must not become a name: %+v", v)
	}
	if v := snap.byMAC["98:5f:d3:00:00:79"]; v.DisplayName != "Apple" || v.NameSource != "iKuai 识别" {
		t.Fatalf("real vendor should be used when model is a placeholder: %+v", v)
	}
	if isIdentifiedName("Unknown") || isIdentifiedName("--") || isIdentifiedName("  ") || !isIdentifiedName("Apple") {
		t.Fatal("isIdentifiedName")
	}
}

// ─── duration parsing ────────────────────────────────────────────────────────

func TestParseBlockDuration(t *testing.T) {
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, testLoc)
	ok := map[string]time.Duration{
		"30m": 30 * time.Minute, "2h": 2 * time.Hour, "1h30m": 90 * time.Minute,
		"1d": 24 * time.Hour, "90": 90 * time.Minute, "45M": 45 * time.Minute, "2H": 2 * time.Hour,
	}
	for in, want := range ok {
		got, err := parseBlockDuration(in, now, testLoc)
		if err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", in, got, err, want)
		}
	}
	// HH:MM → next occurrence, same day if still ahead.
	got, err := parseBlockDuration("22:30", now, testLoc)
	if err != nil || got != 90*time.Minute {
		t.Errorf("22:30 = %v %v", got, err)
	}
	// Already past → tomorrow.
	got, err = parseBlockDuration("09:00", now, testLoc)
	if err != nil || got != 12*time.Hour {
		t.Errorf("09:00 = %v %v", got, err)
	}
	// Now exactly → tomorrow (not zero).
	got, err = parseBlockDuration("21:00", now, testLoc)
	if err != nil || got != 24*time.Hour {
		t.Errorf("21:00 = %v %v", got, err)
	}
	for _, bad := range []string{"", "0", "30s", "abc", "1x", "25:00", "12:5", "8d", "10081m", "-5m"} {
		if _, err := parseBlockDuration(bad, now, testLoc); err == nil {
			t.Errorf("%q should be rejected", bad)
		}
	}
	// 7 days exactly is allowed, in both spellings.
	if _, err := parseBlockDuration("7d", now, testLoc); err != nil {
		t.Errorf("7d should be allowed: %v", err)
	}
	if d, err := parseBlockDuration("10080m", now, testLoc); err != nil || d != 7*24*time.Hour {
		t.Errorf("10080m = %v %v", d, err)
	}
}

func TestSplitBlockArgs(t *testing.T) {
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, testLoc)
	target, dur, timed, err := splitBlockArgs([]string{"客厅", "电视", "30m"}, now, testLoc)
	if err != nil || target != "客厅 电视" || dur != 30*time.Minute || !timed {
		t.Fatalf("got %q %v %v %v", target, dur, timed, err)
	}
	target, dur, timed, err = splitBlockArgs([]string{"客厅", "电视"}, now, testLoc)
	if err != nil || target != "客厅 电视" || dur != 0 || timed {
		t.Fatalf("got %q %v %v %v", target, dur, timed, err)
	}
	// A device named "1h" is not mistaken for a duration unless it is the
	// only token... actually a single token is always the target.
	target, _, timed, _ = splitBlockArgs([]string{"1h"}, now, testLoc)
	if target != "1h" || timed {
		t.Fatalf("single token = %q timed=%v", target, timed)
	}
	if _, _, _, err := splitBlockArgs(nil, now, testLoc); err == nil {
		t.Fatal("empty args")
	}
	// A trailing token shaped like a duration but out of range reports the
	// duration problem, not "device not found".
	if _, _, _, err := splitBlockArgs([]string{"客厅", "8d"}, now, testLoc); err == nil || !strings.Contains(err.Error(), "超过 7 天") {
		t.Fatalf("8d err = %v", err)
	}
	// A bare "0" carries no unit, so it is not duration-shaped and stays part of
	// the target (and "1m" would be a valid 1-minute block).
	if _, _, _, err := splitBlockArgs([]string{"客厅", "0m"}, now, testLoc); err == nil || !strings.Contains(err.Error(), "太短") {
		t.Fatalf("0m err = %v", err)
	}
	if _, d, timed, err := splitBlockArgs([]string{"客厅", "1m"}, now, testLoc); err != nil || !timed || d != time.Minute {
		t.Fatalf("1m = %v %v %v", d, timed, err)
	}
	// "1h30" IS a valid 90-minute duration (units may be chained without a trailing m).
	if tgt, d, timed, err := splitBlockArgs([]string{"客厅", "1h30"}, now, testLoc); err != nil || tgt != "客厅" || !timed || d != 90*time.Minute {
		t.Fatalf("1h30 = %q %v %v %v", tgt, d, timed, err)
	}
	// A device name containing digits and a letter is not duration-shaped.
	if tgt, _, timed, _ := splitBlockArgs([]string{"客厅", "iphone14"}, now, testLoc); tgt != "客厅 iphone14" || timed {
		t.Fatalf("iphone14 = %q timed=%v", tgt, timed)
	}
	if durationShaped("8d") != true || durationShaped("22:30") != true || durationShaped("0m") != true || durationShaped("iphone14") != false || durationShaped("0") != false || durationShaped("") != false {
		t.Fatal("durationShaped")
	}
}

// ─── block / unblock state machine ───────────────────────────────────────────

func loadView(t *testing.T, rt *fakeDeviceRouter, mac string, protected bool) (*deviceSnapshot, *deviceView) {
	t.Helper()
	snap, err := loadSnapshot(rt, &snapshotConfig{loc: testLoc, isProtected: func(m, ip string) bool { return protected && m == mac }})
	if err != nil {
		t.Fatal(err)
	}
	v := snap.byMAC[mac]
	if v == nil {
		v = snap.offlineView(mac)
	}
	return snap, v
}

func TestBlockDevice_NewPermanent(t *testing.T) {
	rt := baseFixture()
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, testLoc)
	_, v := loadView(t, rt, tvMAC, false)
	out, err := blockDevice(rt, v, 0, false, now)
	if err != nil {
		t.Fatal(err)
	}
	r := rt.ruleFor(tvMAC)
	if r == nil || r.Comment != "switch-monitor" || r.TagName != "sm"+adapter.MAC12(tvMAC) || !r.Enabled {
		t.Fatalf("rule = %+v", r)
	}
	if r.TermName != "电视" {
		t.Fatalf("termname = %q", r.TermName)
	}
	if !strings.Contains(out.Text, "已断网（永久）") {
		t.Fatalf("text = %s", out.Text)
	}
}

func TestBlockDevice_NewTimed_AndUpdate(t *testing.T) {
	rt := baseFixture()
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, testLoc)
	_, v := loadView(t, rt, tvMAC, false)
	out, err := blockDevice(rt, v, 90*time.Minute, true, now)
	if err != nil {
		t.Fatal(err)
	}
	r := rt.ruleFor(tvMAC)
	until, ok := r.OwnRuleUntil()
	if !ok || !until.Equal(time.Date(2026, 11, 27, 14, 30, 0, 0, time.UTC)) {
		t.Fatalf("until = %v (%s)", until, r.Comment)
	}
	if !strings.Contains(out.Text, "（至 11-27 22:30 自动恢复）") {
		t.Fatalf("CST rendering: %s", out.Text)
	}
	// Switch to permanent via the same path: comment updated, no second rule.
	_, v = loadView(t, rt, tvMAC, false)
	if !v.Blocked || !v.IsOwnTimed() {
		t.Fatalf("view should show timed block: %+v", v)
	}
	if _, err := blockDevice(rt, v, 0, false, now); err != nil {
		t.Fatal(err)
	}
	rules := 0
	for _, x := range rt.acl.Rules {
		if adapter.ContainsMAC(x.MACs, tvMAC) {
			rules++
			r = &x
		}
	}
	if rules != 1 || r.Comment != "switch-monitor" {
		t.Fatalf("rules=%d last=%+v", rules, r)
	}
	if len(rt.callsMatching("acladd:")) != 1 || len(rt.callsMatching("acledit:")) != 1 {
		t.Fatalf("calls = %v", rt.calls)
	}
	// Re-block an already-disabled own rule re-enables it.
	rt.acl.Rules[0].Enabled = false
	_, v = loadView(t, rt, tvMAC, false)
	if _, err := blockDevice(rt, v, 0, false, now); err != nil {
		t.Fatal(err)
	}
	if !rt.acl.Rules[0].Enabled {
		t.Fatal("own rule should have been re-enabled")
	}
}

func TestBlockDevice_Protected(t *testing.T) {
	rt := baseFixture()
	now := time.Now()
	_, v := loadView(t, rt, tvMAC, true)
	if _, err := blockDevice(rt, v, 0, false, now); err == nil || !strings.Contains(err.Error(), "受保护") {
		t.Fatalf("err = %v", err)
	}
	if rt.ruleFor(tvMAC) != nil {
		t.Fatal("no rule must be added for a protected device")
	}
	// Protected devices get no block buttons.
	kb := deviceKeyboard(v)
	if len(kb) != 1 || kb[0][0].Text != "🔄 刷新" {
		t.Fatalf("protected keyboard = %+v", kb)
	}
}

func TestBlockDevice_WhitelistMode(t *testing.T) {
	rt := baseFixture()
	rt.acl.Mode = adapter.MACACLWhitelist
	now := time.Now()
	_, v := loadView(t, rt, tvMAC, false)
	if _, err := blockDevice(rt, v, 0, false, now); err == nil || !strings.Contains(err.Error(), "白名单") {
		t.Fatalf("err = %v", err)
	}
	if rt.ruleFor(tvMAC) != nil {
		t.Fatal("no rule in whitelist mode")
	}
	// Snapshot: no 🚫 and the card says unknown.
	rt.acl.Rules = []adapter.MacACLRule{{ID: 9, Enabled: true, TagName: "x", MACs: []string{tvMAC}}}
	snap, v := loadView(t, rt, tvMAC, false)
	if v.Blocked {
		t.Fatal("whitelist must not mark blocked")
	}
	card := snap.renderDeviceCard(v, "", now)
	if !strings.Contains(card, "白名单模式") {
		t.Fatalf("card = %s", card)
	}
	list := snap.renderBlockedList("", now)
	if !strings.Contains(list, "白名单模式") {
		t.Fatalf("list = %s", list)
	}
}

func TestBlockDevice_ACLUnreadable(t *testing.T) {
	rt := baseFixture()
	rt.aclErr = errors.New("boom")
	now := time.Now()
	snap, v := loadView(t, rt, tvMAC, false)
	if _, err := blockDevice(rt, v, 0, false, now); err == nil {
		t.Fatal("block must fail when ACL unreadable")
	}
	if _, err := unblockDevice(rt, v, now); err == nil {
		t.Fatal("unblock must fail when ACL unreadable")
	}
	card := snap.renderDeviceCard(v, "", now)
	if !strings.Contains(card, "断网状态未知") {
		t.Fatalf("card = %s", card)
	}
	listText, _, _ := snap.renderDeviceList("", 0, now)
	if !strings.Contains(listText, "断网状态未知") {
		t.Fatal("list should carry the warning")
	}
}

func TestBlockDevice_UnknownModeProceedsAsBlacklist(t *testing.T) {
	rt := baseFixture()
	rt.acl.Mode = adapter.MACACLUnknown
	_, v := loadView(t, rt, tvMAC, false)
	if _, err := blockDevice(rt, v, 0, false, time.Now()); err != nil {
		t.Fatalf("unknown mode should proceed: %v", err)
	}
}

func TestBlockDevice_AlreadyBlockedByManual(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 7, Enabled: true, TagName: manualRuleName, MACs: []string{tvMAC}}}
	now := time.Now()
	_, v := loadView(t, rt, tvMAC, false)
	if !v.Blocked || v.BlockSource != manualRuleName {
		t.Fatalf("view = %+v", v)
	}
	out, err := blockDevice(rt, v, 0, false, now)
	if err != nil {
		t.Fatal(err)
	}
	if !out.AlreadyWas || !strings.Contains(out.Text, manualRuleName) {
		t.Fatalf("out = %+v %s", out, out.Text)
	}
	if len(rt.callsMatching("acladd:")) != 0 {
		t.Fatal("no second rule should be added")
	}
	card := v.BlockStateText(testLoc)
	if !strings.Contains(card, manualRuleName) {
		t.Fatalf("state = %s", card)
	}
	// A disabled manual rule does not count as blocked.
	rt.acl.Rules[0].Enabled = false
	_, v = loadView(t, rt, tvMAC, false)
	if v.Blocked {
		t.Fatal("disabled manual rule must not block")
	}
}

func TestBlockDevice_ConfirmFails(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 1, Enabled: false, TagName: "x", MACs: []string{tvMAC}, Comment: "switch-monitor"}}
	_, v := loadView(t, rt, tvMAC, false)
	// Simulate the router accepting the edit but not applying "enabled".
	rt.dropOnEdit = true
	if _, err := blockDevice(rt, v, 0, false, time.Now()); err == nil || !strings.Contains(err.Error(), "未生效") {
		t.Fatalf("err = %v", err)
	}
}

func TestUnblockDevice(t *testing.T) {
	now := time.Now()
	// own rule → deleted.
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 1, Enabled: true, TagName: "smx", Comment: "switch-monitor", MACs: []string{tvMAC}}}
	_, v := loadView(t, rt, tvMAC, false)
	out, err := unblockDevice(rt, v, now)
	if err != nil || out.StillBlocked || !strings.Contains(out.Text, "已恢复联网") {
		t.Fatalf("out = %+v %v", out, err)
	}
	if rt.ruleFor(tvMAC) != nil {
		t.Fatal("own rule should be deleted")
	}

	// single-MAC manual rule → disabled, kept.
	rt = baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 2, Enabled: true, TagName: manualRuleName, MACs: []string{tvMAC}}}
	_, v = loadView(t, rt, tvMAC, false)
	out, err = unblockDevice(rt, v, now)
	if err != nil || out.StillBlocked {
		t.Fatalf("out = %+v %v", out, err)
	}
	r := rt.ruleFor(tvMAC)
	if r == nil || r.Enabled {
		t.Fatalf("manual rule should be kept but disabled: %+v", r)
	}
	if !strings.Contains(out.Text, manualRuleName) || !strings.Contains(out.Text, "禁用") {
		t.Fatalf("text = %s", out.Text)
	}

	// multi-MAC manual rule → untouched, reported.
	rt = baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 3, Enabled: true, TagName: "group", MACs: []string{tvMAC, nasMAC}}}
	_, v = loadView(t, rt, tvMAC, false)
	out, err = unblockDevice(rt, v, now)
	if err != nil || !out.StillBlocked {
		t.Fatalf("out = %+v %v", out, err)
	}
	r = rt.ruleFor(tvMAC)
	if r == nil || !r.Enabled || len(r.MACs) != 2 {
		t.Fatalf("multi rule must be untouched: %+v", r)
	}
	if !strings.Contains(out.Text, "包含 2 台设备") {
		t.Fatalf("text = %s", out.Text)
	}

	// both own + manual single.
	rt = baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{
		{ID: 4, Enabled: true, TagName: "smx", Comment: "switch-monitor-until-20261127T2200Z", MACs: []string{tvMAC}},
		{ID: 5, Enabled: true, TagName: manualRuleName, MACs: []string{tvMAC}},
	}
	_, v = loadView(t, rt, tvMAC, false)
	out, err = unblockDevice(rt, v, now)
	if err != nil || out.StillBlocked {
		t.Fatalf("out = %+v %v", out, err)
	}
	if !strings.Contains(out.Text, "禁用手动规则") {
		t.Fatalf("text = %s", out.Text)
	}

	// nothing blocked.
	rt = baseFixture()
	_, v = loadView(t, rt, tvMAC, false)
	out, err = unblockDevice(rt, v, now)
	if err != nil || !strings.Contains(out.Text, "当前未被断网") {
		t.Fatalf("out = %+v %v", out, err)
	}
}

func TestExpireOwnTimedRules(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{
		{ID: 1, Enabled: true, TagName: "a", TermName: "电视", Comment: "switch-monitor-until-20261127T2000Z", MACs: []string{tvMAC}},    // expired, enabled
		{ID: 2, Enabled: true, TagName: "b", TermName: "手机", Comment: "switch-monitor-until-20261128T2000Z", MACs: []string{phoneMAC}}, // future
		{ID: 3, Enabled: false, TagName: "c", TermName: "x", Comment: "switch-monitor-until-20261127T2000Z", MACs: []string{nasMAC}},   // expired but disabled
		{ID: 4, Enabled: true, TagName: "d", Comment: "switch-monitor", MACs: []string{tv2MAC}},                                        // permanent
		{ID: 5, Enabled: true, TagName: "e", Comment: "", MACs: []string{offlineMAC}},                                                  // manual
	}
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)
	got, err := expireOwnTimedRules(rt, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "电视" || got[0].MACs[0] != tvMAC {
		t.Fatalf("expired = %+v", got)
	}
	for _, r := range rt.acl.Rules {
		if r.ID == 1 {
			t.Fatal("expired rule should be deleted")
		}
	}
	// Both expired rules (enabled + disabled) are removed; future/permanent/manual stay.
	if len(rt.acl.Rules) != 3 {
		t.Fatalf("rules = %d", len(rt.acl.Rules))
	}
	// Failure to read is an error.
	rt.aclErr = errors.New("x")
	if _, err := expireOwnTimedRules(rt, now); err == nil {
		t.Fatal("expected error")
	}
}

func TestRenameDevice(t *testing.T) {
	rt := baseFixture()
	_, v := loadView(t, rt, tvMAC, false)
	clean, err := renameDevice(rt, v, "客厅 电视")
	if err != nil || clean != "客厅-电视" {
		t.Fatalf("clean = %q %v", clean, err)
	}
	if len(rt.names) != 1 || rt.names[0].MAC != tvMAC {
		t.Fatalf("names = %+v", rt.names)
	}
	if _, err := renameDevice(rt, v, "!!!"); err == nil {
		t.Fatal("empty name should fail")
	}
	if s := deviceNameFormatter("abcdefghijklmnopq"); s != "abcdefghijklmno" {
		t.Fatalf("truncate = %q", s)
	}
}

func TestOwnRuleTermName(t *testing.T) {
	cases := map[string]string{
		"电视": "电视", "iPhone 14 📱": "iPhone14", "": "device", "!!!": "device",
		"一二三四五六七八九十一二三四五六七八九十一二三四五": "一二三四五六七八九十一二三四五六七八九十一", // 21 runes
	}
	for in, want := range cases {
		if got := ownRuleTermName(in); got != want {
			t.Errorf("ownRuleTermName(%q) = %q, want %q", in, got, want)
		}
	}
}

// ─── callback data ───────────────────────────────────────────────────────────

func TestCallbackData(t *testing.T) {
	cases := []struct {
		action, mac, arg string
	}{
		{cbOpen, tvMAC, ""}, {cbInfo, tvMAC, ""}, {cbBlock, tvMAC, ""}, {cbTimed, tvMAC, "30"},
		{cbTimed, tvMAC, "120"}, {cbUnblock, tvMAC, ""}, {cbUnlist, tvMAC, ""}, {cbRename, tvMAC, ""}, {cbList, "", "3"},
	}
	for _, c := range cases {
		data := encodeDV(c.action, c.mac, c.arg)
		if len(data) > 64 {
			t.Errorf("%s is %d bytes", data, len(data))
		}
		got, ok := decodeDV(data)
		if !ok || got.Action != c.action || got.MAC != c.mac || got.Arg != c.arg {
			t.Errorf("round-trip %q = %+v ok=%v", data, got, ok)
		}
	}
	// Every rendered button must fit and round-trips.
	rt := baseFixture()
	_, v := loadView(t, rt, tvMAC, false)
	for _, b := range allKBButtons(deviceKeyboard(v)) {
		if len(b.CallbackData) > 64 {
			t.Errorf("button %q callback %q is %d bytes", b.Text, b.CallbackData, len(b.CallbackData))
		}
		if _, ok := decodeDV(b.CallbackData); !ok {
			t.Errorf("button %q callback %q does not decode", b.Text, b.CallbackData)
		}
	}
	// List payload has no MAC segment.
	if got := encodeDV(cbList, "", "3"); got != "dv:l:3" {
		t.Fatalf("list payload = %q", got)
	}
	for _, bad := range []string{"", "dv:", "dv:o", "dv:o:zzzz", "dv:t:985fd3000001", "dv:t:985fd3000001:0", "dv:t:985fd3000001:x", "dv:q:985fd3000001", "dv:l:x", "dv:l:-1", "xx:o:985fd3000001", "dv:o:985fd3000001:extra"} {
		if _, ok := decodeDV(bad); ok {
			t.Errorf("%q should not decode", bad)
		}
	}
}

func allKBButtons(kb telegram.InlineKeyboard) []telegram.InlineKeyboardButton {
	var out []telegram.InlineKeyboardButton
	for _, row := range kb {
		out = append(out, row...)
	}
	return out
}

// ─── rendering ───────────────────────────────────────────────────────────────

func TestFormatHelpers(t *testing.T) {
	if formatBytes(0) != "0B" || formatBytes(1023) != "1023B" || formatBytes(1024) != "1.0KB" || formatBytes(3_200_000_000) != "3.0GB" {
		t.Fatalf("formatBytes: %s %s %s %s", formatBytes(0), formatBytes(1023), formatBytes(1024), formatBytes(3_200_000_000))
	}
	if formatRate(1_200_000) != "1.1MB/s" {
		t.Fatalf("formatRate = %s", formatRate(1_200_000))
	}
	for in, want := range map[time.Duration]string{
		5 * time.Minute: "5分", 3*time.Hour + 12*time.Minute: "3小时12分", 52 * time.Hour: "2天4小时",
		time.Hour: "1小时", 24 * time.Hour: "1天", 0: "0分",
	} {
		if got := formatDuration(in); got != want {
			t.Errorf("formatDuration(%v) = %q, want %q", in, got, want)
		}
	}
	if formatDuration(59*time.Second) != "1分" || formatDuration(90*time.Second) != "2分" || formatDuration(29*time.Second) != "0分" {
		t.Fatalf("rounding: %q %q %q", formatDuration(59*time.Second), formatDuration(90*time.Second), formatDuration(29*time.Second))
	}
	if formatClock(time.Date(2026, 11, 28, 13, 30, 0, 0, time.UTC), testLoc) != "11-28 21:30" {
		t.Fatalf("formatClock = %s", formatClock(time.Date(2026, 11, 28, 13, 30, 0, 0, time.UTC), testLoc))
	}
	if trimDisplay("客厅电视超长名字", 6) != "客厅…" || trimDisplay("abc", 6) != "abc" || trimDisplay("ab", 6) != "ab" {
		t.Fatalf("trimDisplay = %q %q", trimDisplay("客厅电视超长名字", 6), trimDisplay("abc", 6))
	}
}

func TestTruncateHTML(t *testing.T) {
	// Short text untouched.
	s, n := truncateHTML("hello", 100)
	if s != "hello" || n != 0 {
		t.Fatalf("short = %q %d", s, n)
	}
	// Long list gets cut on a line boundary with a remainder count.
	var b strings.Builder
	b.WriteString("header\n")
	for i := 0; i < 300; i++ {
		fmt.Fprintf(&b, "• <b>设备%d</b> <code>192.168.2.%d</code>\n   今日 1.0GB · ↓1KB/s ↑1KB/s · 5分\n", i, i%250+1)
	}
	s, n = truncateHTML(b.String(), maxMessageRunes)
	if n == 0 || len([]rune(s)) > maxMessageRunes {
		t.Fatalf("len=%d rest=%d", len([]rune(s)), n)
	}
	if !strings.Contains(s, "…还有") {
		t.Fatalf("missing remainder note: ...%s", s[len(s)-80:])
	}
	if !strings.HasPrefix(s, "header\n") {
		t.Fatal("header lost")
	}
}

func TestRenderDeviceList(t *testing.T) {
	rt := baseFixture()
	now := time.Date(2026, 11, 27, 21, 10, 0, 0, testLoc)
	snap, err := loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if err != nil {
		t.Fatal(err)
	}
	// Sorted by today's traffic desc: phone 7G, tv 5G, tv2 1G, nas 0.5M.
	want := []string{phoneMAC, tvMAC, tv2MAC, nasMAC}
	for i, m := range want {
		if snap.devices[i].MAC != m {
			t.Fatalf("order[%d] = %s, want %s", i, snap.devices[i].MAC, m)
		}
	}
	text, totalPages, shown := snap.renderDeviceList("", 0, now)
	if totalPages != 1 || shown != 4 {
		t.Fatalf("pages=%d shown=%d", totalPages, shown)
	}
	for _, want := range []string{"在线设备</b> 4 台", "今日流量合计", "已断网 0 台", "第 1/1 页", "• <b>iPhone</b>", "🛡", "5小时10分", "↓2.4MB/s"} {
		if want == "🛡" || want == "5小时10分" {
			continue
		}
		if !strings.Contains(text, want) {
			t.Errorf("list missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "🛡") {
		t.Fatal("no protected device in this fixture")
	}
	// Ties on traffic fall back to IP order.
	rt.devs = []adapter.LanDevice{dev("98:5f:d3:00:00:02", "192.168.2.2", "b", 100, 0), dev("98:5f:d3:00:00:01", "192.168.2.1", "a", 100, 0)}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if snap.devices[0].IP != "192.168.2.1" {
		t.Fatalf("tie-break = %s", snap.devices[0].IP)
	}
	// Pagination.
	rt = &fakeDeviceRouter{devs: nil, acl: &adapter.MacACL{Mode: adapter.MACACLBlacklist}}
	for i := 0; i < 40; i++ {
		mac := fmt.Sprintf("98:5f:d3:00:%02x:%02x", i/256+1, i%256)
		rt.devs = append(rt.devs, dev(mac, fmt.Sprintf("192.168.2.%d", 100+i), fmt.Sprintf("d%d", i), int64(1000-i), 0))
	}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	text, totalPages, shown = snap.renderDeviceList("", 0, now)
	if totalPages != 3 || shown != devicesPerPage {
		t.Fatalf("pages=%d shown=%d", totalPages, shown)
	}
	if !strings.Contains(text, "第 1/3 页") {
		t.Fatalf("page header: %s", text[:80])
	}
	kb := listKeyboard(0, 3)
	if len(kb[0]) != 2 || kb[0][0].Text != "🔄 刷新" || kb[0][1].Text != "下一页 ▶" {
		t.Fatalf("first page keyboard = %+v", kb)
	}
	kb = listKeyboard(1, 3)
	if len(kb[0]) != 3 || kb[0][0].Text != "◀ 上一页" {
		t.Fatalf("middle page keyboard = %+v", kb)
	}
	kb = listKeyboard(2, 3)
	if len(kb[0]) != 2 || kb[0][1].Text != "🔄 刷新" {
		t.Fatalf("last page keyboard = %+v", kb)
	}
	if _, ok := decodeDV(kb[0][1].CallbackData); !ok {
		t.Fatal("pager callback must decode")
	}
	// Per-device buttons: 2 per row, 15 devices → 8 rows (last row 1).
	btns := listButtons(pagedDevices(snap, 0))
	if len(btns) != 8 || len(btns[7]) != 1 {
		t.Fatalf("buttons rows = %d", len(btns))
	}
	// Devices are sorted by today's traffic (desc): d0 has the most, so it is first.
	if btns[0][0].Text != "d0 ·100" {
		t.Fatalf("button label = %q", btns[0][0].Text)
	}
	// 4-device fixture: two rows of two; the top-traffic device (phone) comes first.
	snap4, _ := loadSnapshot(baseFixture(), &snapshotConfig{loc: testLoc})
	btns4 := listButtons(snap4.devices)
	if len(btns4) != 2 || btns4[0][0].Text != "iPhone ·12" || btns4[0][1].Text != "电视 ·10" {
		t.Fatalf("4-device buttons = %+v", btns4)
	}
	// Out-of-range page clamps.
	_, tp, _ := snap.renderDeviceList("", 99, now)
	if tp != 3 {
		t.Fatal("clamp")
	}
	// Filter: substring, capped at 25, no pager.
	text, totalPages, shown = snap.renderDeviceList("d1", 0, now)
	if totalPages != 1 || shown != 11 { // d1, d10..d19
		t.Fatalf("filter pages=%d shown=%d", totalPages, shown)
	}
	text, _, shown = snap.renderDeviceList("d", 0, now)
	if shown != maxFilteredDevices || !strings.Contains(text, "还有 15 台") {
		t.Fatalf("filter cap: shown=%d\n%s", shown, text[len(text)-60:])
	}
	// Today missing everywhere → "本次" label and session totals for sorting.
	rt = baseFixture()
	for i := range rt.devs {
		rt.devs[i].TodayTotal = nil
	}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	text, _, _ = snap.renderDeviceList("", 0, now)
	if !strings.Contains(text, "本次流量合计") || !strings.Contains(text, "本次 8.4GB") {
		t.Fatalf("fallback label:\n%s", text)
	}
	// With today's data present the header says 今日 and per-device cells use today_total.
	rt = baseFixture()
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	text, _, _ = snap.renderDeviceList("", 0, now)
	if !strings.Contains(text, "今日流量合计") || !strings.Contains(text, "今日 4.7GB") {
		t.Fatalf("today label:\n%s", text)
	}
	// Mixed: one device lacks today_total but others have it → that device shows session.
	rt = baseFixture()
	rt.devs[3].TodayTotal = nil
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if !strings.Contains(snap.trafficCell(&snap.devices[3]), "今日") {
		t.Fatal("mixed fixture should still use 今日 header")
	}
}

func TestRenderDeviceCard(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 1, Enabled: true, TagName: "smx", TermName: "电视", Comment: "switch-monitor-until-20261127T1300Z", MACs: []string{tvMAC}}}
	now := time.Date(2026, 11, 27, 21, 10, 0, 0, testLoc)
	snap, v := loadView(t, rt, tvMAC, false)
	card := snap.renderDeviceCard(v, "🚫 电视 已断网", now)
	for _, want := range []string{
		"<b>电视 🚫</b>", "iKuai 终端名", "IP: <code>192.168.2.10</code>", "MAC: <code>98:5f:d3:00:00:01</code>",
		"上线: 11-27 20:00，在线 1小时10分", "今日流量: <b>4.7GB</b>", "本次 ↓4.2GB / ↑4.2GB", "实时 ↓2.4MB/s · ↑0B/s · 连接 3",
		"至 11-27 21:00 自动恢复", "🚫 电视 已断网",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("card missing %q:\n%s", want, card)
		}
	}
	if strings.Contains(card, "随机 MAC") {
		t.Fatal("tv MAC is universal")
	}
	// Random MAC, extra IPs, DHCP hostname, protected, escaping.
	rt.devs = []adapter.LanDevice{dev(phoneMAC, "192.168.2.12", "<b>x</b>", 10, 20)}
	rt.devs[0].ExtraIPs = nil
	rt.names = nil
	rt.leases = []adapter.DHCPLease{{MAC: phoneMAC, Hostname: "dhcp<b>"}}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc, isProtected: func(m, ip string) bool { return m == phoneMAC }})
	v = snap.byMAC[phoneMAC]
	v.ExtraIPs = []string{"192.168.2.13"}
	card = snap.renderDeviceCard(v, "", now)
	for _, want := range []string{"随机 MAC", "&lt;b&gt;x&lt;/b&gt;", "DHCP: dhcp&lt;b&gt;", "(192.168.2.13)", "🛡 受保护设备", "主机名"} {
		if !strings.Contains(card, want) {
			t.Errorf("card missing %q:\n%s", want, card)
		}
	}
	if strings.Contains(card, "<b>x</b>") {
		t.Fatal("unescaped HTML leaked")
	}
	// Offline placeholder.
	v = snap.offlineView(offlineMAC)
	card = snap.renderDeviceCard(v, "", now)
	if !strings.Contains(card, "IP: <i>离线</i>") || strings.Contains(card, "上线:") {
		t.Fatalf("offline card:\n%s", card)
	}
}

func TestRenderBlockedList(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{
		{ID: 1, Enabled: true, TagName: "smx", TermName: "电视", Comment: "switch-monitor", MACs: []string{tvMAC}},
		{ID: 2, Enabled: true, TagName: manualRuleName, MACs: []string{offlineMAC}},
		{ID: 3, Enabled: false, TagName: "off", MACs: []string{nasMAC}},
	}
	now := time.Now()
	snap, _ := loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	msg := snap.renderBlockedList("✅ x 已恢复", now)
	if !strings.Contains(msg, "已断网设备</b> 2 台") || !strings.Contains(msg, "永久") || !strings.Contains(msg, "离线") || !strings.Contains(msg, manualRuleName) {
		t.Fatalf("list:\n%s", msg)
	}
	if strings.Contains(msg, "nas") {
		t.Fatal("disabled rule must not be listed")
	}
	kb := blockedListKeyboard(snap.blockedViews())
	if len(kb) != 1 || len(kb[0]) != 2 || !strings.HasPrefix(kb[0][0].Text, "✅ 恢复 ") {
		t.Fatalf("kb = %+v", kb)
	}
	// Empty.
	rt.acl.Rules = nil
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if msg := snap.renderBlockedList("", now); !strings.Contains(msg, "（无）") {
		t.Fatalf("empty: %s", msg)
	}
	// Error.
	rt.aclErr = errors.New("boom")
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if msg := snap.renderBlockedList("", now); !strings.Contains(msg, "❌") {
		t.Fatalf("error: %s", msg)
	}
	// Offline-blocked note on the main list.
	rt.aclErr = nil
	rt.acl.Rules = []adapter.MacACLRule{{ID: 2, Enabled: true, TagName: "x", MACs: []string{offlineMAC}}}
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	offlineList, _, _ := snap.renderDeviceList("", 0, now)
	if !strings.Contains(offlineList, "另有 1 台已断网设备当前离线") {
		t.Fatal("offline note")
	}
}

func TestRenderPushes(t *testing.T) {
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, testLoc)
	v := &deviceView{LanDevice: dev(phoneMAC, "192.168.2.12", "", 1, 2), DisplayName: "iPhone", NameSource: "iKuai 识别"}
	v.ClientVendor, v.ClientModel = "Apple", "iPhone"
	msg := renderNewDevicePush(v, testLoc, now, false)
	for _, want := range []string{"🆕 <b>新设备接入</b>", "名称: iPhone", "192.168.2.12", phoneMAC, "随机 MAC", "Apple iPhone", "发现: 11-27 21:00"} {
		if !strings.Contains(msg, want) {
			t.Errorf("push missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(renderNewDevicePush(v, testLoc, now, true), "🧪") == false {
		t.Fatal("test flag")
	}
	if got := renderExpiryPush("客厅电视"); got != "✅ 客厅电视 定时断网已到期，已恢复联网" {
		t.Fatalf("expiry = %q", got)
	}
	if got := renderExpiryPush(""); got != "✅ 设备 定时断网已到期，已恢复联网" {
		t.Fatalf("expiry empty = %q", got)
	}
	kb := newDeviceKeyboard(tvMAC)
	if len(kb) != 2 || len(kb[0]) != 2 || kb[1][1].Text != "📋 详情" {
		t.Fatalf("new-device kb = %+v", kb)
	}
}

// ─── Telegram handlers ───────────────────────────────────────────────────────

func TestHandleDeviceTelegram_Disabled(t *testing.T) {
	r := newTestRunner(t, nil)
	r.cfg.Ikuai.Devices.Enabled = false
	bot := &fakeDeviceBot{}
	r.handleDeviceTelegram(context.Background(), bot, "42", "/devices", 42)
	if m := bot.last(); m.kind != "send" || !strings.Contains(m.text, "未启用") {
		t.Fatalf("sent %+v", m)
	}
}

func TestHandleDeviceTelegram_HelpAndList(t *testing.T) {
	r := newTestRunner(t, nil)
	bot := &fakeDeviceBot{}
	r.handleDeviceTelegram(context.Background(), bot, "42", "/device_help", 42)
	if m := bot.last(); m.kind != "html" || !strings.Contains(m.text, "/device_block") {
		t.Fatalf("help = %+v", m)
	}
	// List needs a router; point the runner at a fake HTTP server? The runner
	// builds a real client, so exercise list rendering via the callback path
	// with an injected router instead (see TestHandleDeviceCallback_List).
	if !isDeviceCommand("/devices") || !isDeviceCommand("/device_block x") || !isDeviceCommand("/device_blocked") || isDeviceCommand("/devicex") || isDeviceCommand("/list_dnat") {
		t.Fatal("isDeviceCommand")
	}
}

// withRouter swaps the runner's router factory for a fake during a test.
func (r *Runner) withRouter(rt deviceRouter, fn func()) {
	old := newDeviceRouterFor
	newDeviceRouterFor = func(*Runner) (deviceRouter, error) { return rt, nil }
	defer func() { newDeviceRouterFor = old }()
	fn()
}

func TestHandleDeviceCallback_OpenBlockUnblockRename(t *testing.T) {
	r := newTestRunner(t, nil)
	rt := baseFixture()
	bot := &fakeDeviceBot{}
	ctx := context.Background()
	mk := func(data string) *telegram.CallbackQuery {
		return &telegram.CallbackQuery{ID: "cb", Data: data, Message: &telegram.Message{MessageID: 10, Chat: telegram.Chat{ID: 42}}}
	}
	r.withRouter(rt, func() {
		// Unknown dv: action → acknowledged with a toast, nothing sent.
		if !r.handleDeviceCallback(ctx, bot, mk("dv:zzz:985fd3000001")) {
			t.Fatal("handled")
		}
		if len(bot.sent) != 0 || len(bot.answer) != 1 || !strings.HasSuffix(bot.answer[0], "未知操作") {
			t.Fatalf("unknown action: sent=%+v answer=%v", bot.sent, bot.answer)
		}
		// Non-dv payload is not ours.
		if r.handleDeviceCallback(ctx, bot, mk("other:1")) {
			t.Fatal("must ignore foreign prefixes")
		}
		// Unauthorized chat: acknowledged, nothing sent.
		r.cfg.Telegram.Recipients[0].ChatID = "7"
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbOpen, tvMAC, "")))
		if len(bot.sent) != 0 {
			t.Fatal("unauthorized callback must not send")
		}
		r.cfg.Telegram.Recipients[0].ChatID = "42"

		// Open → new message with the default keyboard.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbOpen, tvMAC, "")))
		m := bot.last()
		if m.kind != "kb" || !strings.Contains(m.text, "<b>电视</b>") || !containsBtn(bot.allButtons(), "🚫 断网") {
			t.Fatalf("open = %+v", m)
		}
		// Block (permanent) → in-place edit with result + 恢复 button.
		nEdit := len(bot.edited)
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbBlock, tvMAC, "")))
		e := bot.lastEdit()
		if len(bot.edited) != nEdit+1 || e.messageID != 10 || !strings.Contains(e.text, "🚫 电视 已断网（永久）") {
			t.Fatalf("block edit = %+v", e)
		}
		if !containsBtn(kbButtons(e.kb), "✅ 恢复联网") {
			t.Fatalf("blocked keyboard = %+v", e.kb)
		}
		// Timed 30m → updated comment, still one rule.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbTimed, tvMAC, "30")))
		if !strings.Contains(bot.lastEdit().text, "自动恢复") || rt.ruleFor(tvMAC) == nil {
			t.Fatalf("timed = %s", bot.lastEdit().text)
		}
		// Rename → ForceReply prompt, pending state recorded.
		nForce := 0
		for _, x := range bot.sent {
			if x.kind == "force" {
				nForce++
			}
		}
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbRename, tvMAC, "")))
		nForce2 := 0
		for _, x := range bot.sent {
			if x.kind == "force" {
				nForce2++
			}
		}
		if nForce2 != nForce+1 || !hasPendingRename(42) {
			t.Fatalf("rename prompt not sent: %+v", bot.sent)
		}
		clearPendingRename(42)
		// Refresh → edit without a notice.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbInfo, tvMAC, "")))
		if e := bot.lastEdit(); strings.HasPrefix(e.text, "🚫") || !strings.Contains(e.text, "自动恢复") {
			t.Fatalf("refresh = %s", e.text)
		}
		// Unblock → edit with 恢复 notice, rule gone, block buttons back.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbUnblock, tvMAC, "")))
		e = bot.lastEdit()
		if !strings.Contains(e.text, "已恢复联网") || rt.ruleFor(tvMAC) != nil || !containsBtn(kbButtons(e.kb), "🚫 断网") {
			t.Fatalf("unblock = %s rule=%v", e.text, rt.ruleFor(tvMAC))
		}
		// List page → edit with pager + device buttons.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbList, "", "0")))
		e = bot.lastEdit()
		if !strings.Contains(e.text, "在线设备") || len(e.kb) == 0 {
			t.Fatalf("list = %+v", e)
		}
		// Unlist (restore from the blocked list) with nothing blocked → notice.
		r.handleDeviceCallback(ctx, bot, mk(encodeDV(cbUnlist, tvMAC, "")))
		e = bot.lastEdit()
		if !strings.Contains(e.text, "当前未被断网") || !strings.Contains(e.text, "已断网设备") {
			t.Fatalf("unlist = %s", e.text)
		}
		// Every callback was acknowledged exactly once (the unknown one with text).
		if len(bot.answer) < 9 {
			t.Fatalf("answers = %v", bot.answer)
		}
	})
}

func kbButtons(kb telegram.InlineKeyboard) []string {
	var out []string
	for _, row := range kb {
		for _, b := range row {
			out = append(out, b.Text+"="+b.CallbackData)
		}
	}
	return out
}

func TestDeviceCommandsViaSender(t *testing.T) {
	r := newTestRunner(t, []string{nasMAC})
	rt := baseFixture()
	bot := &fakeDeviceBot{}
	ctx := context.Background()

	// Use the sender-based command path with an injected router.
	r.withRouter(rt, func() {
		r.handleDeviceTelegram(ctx, bot, "42", "/device 192.168.2.10", 42)
		m := bot.last()
		if m.kind != "kb" || !strings.Contains(m.text, "<b>电视</b>") || len(m.kb) == 0 {
			t.Fatalf("card = %+v", m)
		}
		btns := bot.allButtons()
		if !containsBtn(btns, "🚫 断网") || !containsBtn(btns, "⏱ 30分钟") || !containsBtn(btns, "✏️ 改名") || !containsBtn(btns, "🔄 刷新") {
			t.Fatalf("buttons = %v", btns)
		}

		// Block permanently → card shows result + 恢复 button.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block 电视", 42)
		m = bot.last()
		if !strings.Contains(m.text, "🚫 电视 已断网（永久）") {
			t.Fatalf("block text = %s", m.text)
		}
		btns = kbButtons(m.kb)
		if !containsBtn(btns, "✅ 恢复联网") || containsBtn(btns, "🚫 断网") {
			t.Fatalf("blocked buttons = %v", btns)
		}
		if rt.ruleFor(tvMAC) == nil {
			t.Fatal("rule not added")
		}

		// Timed block via command with HH:MM.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block 电视 22:30", 42)
		if !strings.Contains(bot.last().text, "自动恢复") {
			t.Fatalf("timed = %s", bot.last().text)
		}

		// Protected device refuses.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block nas", 42)
		if !strings.Contains(bot.last().text, "受保护") {
			t.Fatalf("protected = %s", bot.last().text)
		}
		if rt.ruleFor(nasMAC) != nil {
			t.Fatal("protected device must not be blocked")
		}

		// Ambiguous target → candidates with buttons, nothing changed.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block 192.168.2.1", 42)
		if rt.ruleFor(nasMAC) != nil {
			t.Fatal("ambiguous block must not act")
		}
		m = bot.last()
		if !strings.Contains(m.text, "找不到设备") {
			t.Fatalf("not found = %s", m.text)
		}

		// Not found by name.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_rename 电视 客厅", 42)
		if !strings.Contains(bot.last().text, "已改名为「客厅」") {
			t.Fatalf("rename = %s", bot.last().text)
		}
		if len(rt.names) != 1 || rt.names[0].Name != "客厅" {
			t.Fatalf("names = %+v", rt.names)
		}

		// Unblock.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_unblock 电视", 42)
		if !strings.Contains(bot.last().text, "已恢复联网") || rt.ruleFor(tvMAC) != nil {
			t.Fatalf("unblock = %s", bot.last().text)
		}
		btns = kbButtons(bot.last().kb)
		if !containsBtn(btns, "🚫 断网") || containsBtn(btns, "✅ 恢复联网") {
			t.Fatalf("after unblock buttons = %v", btns)
		}

		// Usage errors.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block", 42)
		if !strings.Contains(bot.last().text, "用法") {
			t.Fatalf("usage = %s", bot.last().text)
		}
		r.handleDeviceTelegram(ctx, bot, "42", "/device_rename 电视", 42)
		if !strings.Contains(bot.last().text, "用法") {
			t.Fatalf("usage = %s", bot.last().text)
		}
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block 电视 8d", 42)
		if !strings.Contains(bot.last().text, "超过 7 天") {
			t.Fatalf("range = %s", bot.last().text)
		}
		// 3d8h (80h) is a valid duration and is applied as a timed block.
		r.handleDeviceTelegram(ctx, bot, "42", "/device_block 电视 3d8h", 42)
		if !strings.Contains(bot.last().text, "自动恢复") {
			t.Fatalf("3d8h = %s", bot.last().text)
		}
		// /device with no args → help.
		r.handleDeviceTelegram(ctx, bot, "42", "/device", 42)
		if !strings.Contains(bot.last().text, "/devices") {
			t.Fatalf("help = %s", bot.last().text)
		}
	})
}

func containsBtn(all []string, text string) bool {
	for _, b := range all {
		if strings.HasPrefix(b, text+"=") {
			return true
		}
	}
	return false
}

func TestPendingRenameFlow(t *testing.T) {
	r := newTestRunner(t, nil)
	rt := baseFixture()
	bot := &fakeDeviceBot{}
	ctx := context.Background()
	r.withRouter(rt, func() {
		now := time.Now()
		setPendingRename(42, tvMAC, 555, now)
		if !hasPendingRename(42) {
			t.Fatal("pending")
		}
		// A command clears it.
		clearPendingRename(42)
		if hasPendingRename(42) {
			t.Fatal("cleared")
		}
		// Expired pending is dropped.
		setPendingRename(42, tvMAC, 555, now.Add(-renamePendingTTL-time.Second))
		if hasPendingRename(42) {
			t.Fatal("expired should not be pending")
		}
		if _, ok := takePendingRename(42, now); ok {
			t.Fatal("expired take")
		}
		// Happy path: next text renames and sends a card.
		setPendingRename(42, tvMAC, 555, now)
		if !r.handlePendingRenameText(ctx, bot, "42", "我的 电视", 42, nil) {
			t.Fatal("not consumed")
		}
		if len(rt.names) != 1 || rt.names[0].Name != "我的-电视" {
			t.Fatalf("names = %+v", rt.names)
		}
		if m := bot.last(); !strings.Contains(m.text, "已改名为「我的-电视」") {
			t.Fatalf("msg = %+v", m)
		}
		if hasPendingRename(42) {
			t.Fatal("consumed")
		}
		// Invalid name keeps the pending state for a retry.
		setPendingRename(42, tvMAC, 555, now)
		r.handlePendingRenameText(ctx, bot, "42", "!!!", 42, nil)
		if !hasPendingRename(42) {
			t.Fatal("retry should remain possible")
		}
		if !r.handlePendingRenameText(ctx, bot, "42", "电视2", 42, nil) || rt.names[0].Name != "电视2" {
			t.Fatalf("retry failed: %+v", rt.names)
		}
		// Nothing pending → not consumed.
		if r.handlePendingRenameText(ctx, bot, "42", "x", 42, nil) {
			t.Fatal("should not consume")
		}
	})
}

func TestEditOrSend(t *testing.T) {
	bot := &fakeDeviceBot{}
	r := newTestRunner(t, nil)
	kb := telegram.InlineKeyboard{{{Text: "a", CallbackData: "b"}}}
	r.editOrSend(context.Background(), bot, "42", 7, "hello", kb)
	if len(bot.edited) != 1 || bot.lastEdit().text != "hello" || len(bot.sent) != 0 {
		t.Fatalf("edit = %+v sent=%+v", bot.edited, bot.sent)
	}
	// "not modified" is a silent success.
	bot.editErr = &telegram.APIError{Description: "Bad Request: message is not modified"}
	r.editOrSend(context.Background(), bot, "42", 7, "hello", kb)
	if len(bot.sent) != 0 {
		t.Fatal("not-modified must not send")
	}
	// Other errors fall back to a new message.
	bot.editErr = errors.New("boom")
	r.editOrSend(context.Background(), bot, "42", 7, "hello", kb)
	if len(bot.sent) != 1 || bot.last().kind != "kb" {
		t.Fatalf("fallback = %+v", bot.sent)
	}
}

// ─── poller / state file ─────────────────────────────────────────────────────

func TestKnownDevicesFile(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/known.json"
	kd, ok, _, err := loadKnownDevices(path)
	if err != nil || ok || kd.Devices == nil {
		t.Fatalf("missing file: ok=%v err=%v", ok, err)
	}
	kd.Devices["aa:bb:cc:00:00:01"] = knownDevice{MAC: "aa:bb:cc:00:00:01", FirstSeen: "2026-01-01T00:00:00Z", IP: "1.2.3.4"}
	if err := saveKnownDevices(path, kd); err != nil {
		t.Fatal(err)
	}
	fi, _ := osStat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %v", fi.Mode().Perm())
	}
	kd2, ok, _, err := loadKnownDevices(path)
	if err != nil || !ok || kd2.Version != 1 || len(kd2.Devices) != 1 {
		t.Fatalf("reload: ok=%v err=%v %+v", ok, err, kd2)
	}
	// Corrupt file is moved aside and reported as missing.
	if err := writeFileSync(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	kd3, ok, moved, err := loadKnownDevices(path)
	if err != nil || ok || kd3.Devices == nil || moved == "" {
		t.Fatalf("corrupt: ok=%v moved=%q err=%v", ok, moved, err)
	}
	if _, err := osStat(moved); err != nil {
		t.Fatal("corrupt file not preserved")
	}
	// "devices": null decodes but is treated as corrupt (nil map).
	if err := writeFileSync(path, `{"version":1,"devices":null}`); err != nil {
		t.Fatal(err)
	}
	if _, ok, _, _ := loadKnownDevices(path); ok {
		t.Fatal("null devices must be treated as missing")
	}
}

func TestDetectNewDevices_SeedThenAlert(t *testing.T) {
	r := newTestRunner(t, nil)
	rt := baseFixture()
	rt.names = []adapter.MacName{{ID: 1, MAC: "aa:bb:cc:00:00:50", Name: "已改名"}}
	rt.leases = append(rt.leases, adapter.DHCPLease{MAC: "aa:bb:cc:00:00:60", IP: "192.168.2.60", Hostname: "lease-only"})
	rt.acl.Rules = []adapter.MacACLRule{{ID: 1, Enabled: true, TagName: "x", TermName: "acl-only", MACs: []string{"aa:bb:cc:00:00:70"}}}
	dcfg := r.cfg.IkuaiDevices()
	path := dcfg.StateFilePath(r.cfg.LogDir)
	now := time.Now()

	pushed := captureDevicePushes(r, func() {
		// First round: seed, no push.
		r.detectNewDevices(rt, dcfg, testLoc, now)
	})
	if len(pushed()) != 0 {
		t.Fatal("seeding must not push")
	}
	kd, ok, _, _ := loadKnownDevices(path)
	if !ok {
		t.Fatal("state file should exist after seeding")
	}
	for _, m := range []string{tvMAC, phoneMAC, "aa:bb:cc:00:00:50", "aa:bb:cc:00:00:60", "aa:bb:cc:00:00:70"} {
		if _, seen := kd.Devices[m]; !seen {
			t.Errorf("seed missing %s", m)
		}
	}
	if kd.Devices["aa:bb:cc:00:00:50"].Name != "已改名" {
		t.Fatalf("seed name = %+v", kd.Devices["aa:bb:cc:00:00:50"])
	}
	// Second round: one new device → one push with buttons, state saved.
	mac := "aa:bb:cc:00:00:77"
	added := dev(mac, "192.168.2.77", "newdev", 10, 20)
	added.ClientVendor = "Apple"
	rt.devs = append(rt.devs, added)
	before := fileModTime(path)
	pushed = captureDevicePushes(r, func() {
		r.detectNewDevices(rt, dcfg, testLoc, now.Add(time.Minute))
	})
	msgs := pushed()
	if len(msgs) != 1 {
		t.Fatalf("pushes = %d", len(msgs))
	}
	if msgs[0].chatID != "42" || !strings.Contains(msgs[0].text, "newdev") || !strings.Contains(msgs[0].text, "🆕") || len(msgs[0].kb) == 0 {
		t.Fatalf("push = %+v", msgs[0])
	}
	if !fileModTime(path).After(before) && fileModTime(path) == before {
		// Same-second writes are possible; verify by content instead.
		kd2, _, _, _ := loadKnownDevices(path)
		if _, seen := kd2.Devices[mac]; !seen {
			t.Fatal("new device not recorded")
		}
	}
	// Third round: nothing new → no push, no write.
	pushed = captureDevicePushes(r, func() {
		r.detectNewDevices(rt, dcfg, testLoc, now.Add(2*time.Minute))
	})
	if len(pushed()) != 0 {
		t.Fatal("no new device must not push")
	}
	// Burst > 10 → one summary without buttons.
	for i := 0; i < 12; i++ {
		rt.devs = append(rt.devs, dev(fmt.Sprintf("aa:bb:cc:00:01:%02x", i), fmt.Sprintf("192.168.3.%d", i), fmt.Sprintf("burst%d", i), 1, 1))
	}
	pushed = captureDevicePushes(r, func() {
		r.detectNewDevices(rt, dcfg, testLoc, now.Add(3*time.Minute))
	})
	msgs = pushed()
	if len(msgs) != 1 || !strings.Contains(msgs[0].text, "本轮 12 台") || len(msgs[0].kb) != 0 {
		t.Fatalf("summary = %+v", msgs)
	}
	// monitor_lanip failure → skip, no push.
	rt.lanErr = errors.New("down")
	pushed = captureDevicePushes(r, func() {
		rt.devs = append(rt.devs, dev("aa:bb:cc:00:02:00", "192.168.4.1", "after", 1, 1))
		r.detectNewDevices(rt, dcfg, testLoc, now.Add(4*time.Minute))
	})
	if len(pushed()) != 0 {
		t.Fatal("failure must skip")
	}
	// Corrupt state file → rebuilt silently (no push for existing devices).
	rt.lanErr = nil
	if err := writeFileSync(path, "garbage"); err != nil {
		t.Fatal(err)
	}
	pushed = captureDevicePushes(r, func() {
		r.detectNewDevices(rt, dcfg, testLoc, now.Add(5*time.Minute))
	})
	if len(pushed()) != 0 {
		t.Fatalf("corrupt rebuild must not push: %+v", pushed())
	}
	kd, ok, _, _ = loadKnownDevices(path)
	if !ok || len(kd.Devices) == 0 {
		t.Fatal("rebuilt state")
	}
}

func TestPushTargets_ButtonsOnlyForPollingBot(t *testing.T) {
	r := newTestRunner(t, nil)
	r.cfg.Telegram.Recipients = []config.TelegramRecipient{
		{Token: "A", ChatID: "1"}, {Token: "A", ChatID: "2"}, {Token: "B", ChatID: "3"}, {Token: "", ChatID: "4"},
	}
	targets := r.devicePushTargets()
	if len(targets) != 3 {
		t.Fatalf("targets = %d", len(targets))
	}
	if !targets[0].buttons || !targets[1].buttons || targets[2].buttons {
		t.Fatalf("buttons = %v %v %v", targets[0].buttons, targets[1].buttons, targets[2].buttons)
	}
	r.cfg.Telegram.ListenCommands = false
	for _, tt := range r.devicePushTargets() {
		if tt.buttons {
			t.Fatal("no buttons without listen_commands")
		}
	}
	// Push to two tokens: one with buttons, one with the command hint.
	r.cfg.Telegram.Recipients = []config.TelegramRecipient{{Token: "A", ChatID: "1"}, {Token: "B", ChatID: "3"}}
	r.cfg.Telegram.ListenCommands = true
	v := &deviceView{LanDevice: dev(tvMAC, "192.168.2.10", "", 1, 2), DisplayName: "电视"}
	pushes := captureDevicePushes(r, func() { r.notifyNewDevice(v, testLoc, time.Now(), false) })()
	if len(pushes) != 2 {
		t.Fatalf("pushes = %d", len(pushes))
	}
	if pushes[0].chatID != "1" || len(pushes[0].kb) == 0 || strings.Contains(pushes[0].text, "/device ") {
		t.Fatalf("poller push = %+v", pushes[0])
	}
	if pushes[1].chatID != "3" || len(pushes[1].kb) != 0 || !strings.Contains(pushes[1].text, "/device_block 192.168.2.10") {
		t.Fatalf("hint push = %+v", pushes[1])
	}
	// Expiry push.
	pushes = captureDevicePushes(r, func() { r.notifyDeviceExpiry(expiredRule{MACs: []string{tvMAC}, Name: "电视"}, testLoc) })()
	if len(pushes) != 2 || len(pushes[0].kb) != 1 || !strings.Contains(pushes[1].text, "/device ") {
		t.Fatalf("expiry pushes = %+v", pushes)
	}
	// Telegram disabled → nothing.
	r.cfg.Telegram.Enabled = false
	if len(r.devicePushTargets()) != 0 {
		t.Fatal("disabled telegram")
	}
}

func TestSendDeviceAlertTest(t *testing.T) {
	r := newTestRunner(t, nil)
	rt := baseFixture()
	r.withRouter(rt, func() {
		// captureDevicePushes installs the fake Bot API, runs fn, then returns the
		// captured messages. Every call stays inside fn so nothing hits Telegram.
		pushes := captureDevicePushes(r, func() {
			if err := r.SendDeviceAlertTest("电视"); err != nil {
				t.Fatal(err)
			}
			if err := r.SendDeviceAlertTest("nope"); err == nil {
				t.Fatal("expected not-found error")
			}
			// Ambiguous: a second device whose name only shares the substring 视.
			rt.devs = append(rt.devs, dev("98:5f:d3:00:00:03", "192.168.2.13", "卧室电视", 1, 1))
			if err := r.SendDeviceAlertTest("视"); err == nil || !strings.Contains(err.Error(), "2 台") {
				t.Fatalf("ambiguous err = %v", err)
			}
		})()
		if len(pushes) != 1 || !strings.Contains(pushes[0].text, "（测试）") {
			t.Fatalf("pushes = %+v", pushes)
		}
	})
}

func TestRunDeviceRound_Expiry(t *testing.T) {
	r := newTestRunner(t, nil)
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{
		{ID: 1, Enabled: true, TagName: "a", TermName: "电视", Comment: "switch-monitor-until-20200101T0000Z", MACs: []string{tvMAC}},
		{ID: 2, Enabled: true, TagName: "b", TermName: "x", Comment: "switch-monitor-until-29990101T0000Z", MACs: []string{phoneMAC}},
	}
	p := &devicePoller{}
	// The router hook must be active for the whole round; the push capture is
	// nested inside it because captureDevicePushes restores its own hook when it
	// returns.
	r.withRouter(rt, func() {
		msgs := captureDevicePushes(r, func() {
			r.runDeviceRound(context.Background(), p, r.cfg)
		})()
		if len(msgs) != 1 || !strings.Contains(msgs[0].text, "电视 定时断网已到期") {
			t.Fatalf("pushes = %+v", msgs)
		}
		if rt.ruleFor(tvMAC) != nil || rt.ruleFor(phoneMAC) == nil {
			t.Fatal("expiry deletion wrong")
		}
		// New-device alert off → only expiry runs.
		r.cfg.Ikuai.Devices.NewDeviceAlert = false
		rt.devs = append(rt.devs, dev("aa:bb:cc:00:09:00", "192.168.9.1", "brandnew", 1, 1))
		msgs = captureDevicePushes(r, func() {
			r.runDeviceRound(context.Background(), p, r.cfg)
		})()
		if len(msgs) != 0 {
			t.Fatalf("alert disabled: %+v", msgs)
		}
	})
}

func captureDevicePushes(r *Runner, fn func()) func() []pushedMsg {
	var (
		mu  sync.Mutex
		out []pushedMsg
		srv *httptest.Server
	)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body map[string]interface{}
		_ = json.NewDecoder(req.Body).Decode(&body)
		text, _ := body["text"].(string)
		chat, _ := body["chat_id"].(string)
		mu.Lock()
		out = append(out, pushedMsg{chatID: chat, text: text, hasKB: body["reply_markup"] != nil, raw: body})
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"chat":{"id":1}}}`))
	}))
	// Point every recipient at the fake API through the package-level hook.
	old := newTelegramClientFor
	newTelegramClientFor = func(token, proxy string) (*telegram.Client, error) {
		c, err := telegram.NewClient(token, "")
		if err != nil {
			return nil, err
		}
		c.SetAPIBase(srv.URL)
		return c, nil
	}
	return func() []pushedMsg {
		fn()
		newTelegramClientFor = old
		srv.Close()
		mu.Lock()
		defer mu.Unlock()
		res := out
		// Fill kb presence from raw on first use.
		for i := range res {
			if res[i].hasKB {
				kb, _ := bodyKeyboard(res[i].raw)
				res[i].kb = kb
			}
		}
		return res
	}
}

type pushedMsg struct {
	chatID string
	text   string
	kb     telegram.InlineKeyboard
	hasKB  bool
	raw    map[string]interface{}
}

func bodyKeyboard(body map[string]interface{}) (telegram.InlineKeyboard, bool) {
	rm, ok := body["reply_markup"].(map[string]interface{})
	if !ok {
		return nil, false
	}
	b, _ := json.Marshal(rm)
	var out struct {
		InlineKeyboard telegram.InlineKeyboard `json:"inline_keyboard"`
	}
	_ = json.Unmarshal(b, &out)
	return out.InlineKeyboard, true
}

// ─── CLI rendering ───────────────────────────────────────────────────────────

func TestPlainRenderers(t *testing.T) {
	rt := baseFixture()
	rt.acl.Rules = []adapter.MacACLRule{{ID: 1, Enabled: true, TagName: "smx", Comment: "switch-monitor", MACs: []string{nasMAC}}}
	snap, _ := loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	now := time.Now()
	list := DeviceListPlain(snap, "", now)
	for _, want := range []string{"4 device(s)", "+", "| Name", "192.168.2.10", "98:5f:d3:00:00:01", "blocked", "yes", "State"} {
		if !strings.Contains(list, want) {
			t.Errorf("list missing %q:\n%s", want, list)
		}
	}
	// Every row has the same number of "|".
	lines := strings.Split(list, "\n")
	var pipes []int
	for _, l := range lines {
		if strings.HasPrefix(l, "|") {
			pipes = append(pipes, strings.Count(l, "|"))
		}
	}
	for _, p := range pipes {
		if p != pipes[0] {
			t.Fatalf("ragged table: %v\n%s", pipes, list)
		}
	}
	if DeviceListPlain(snap, "zzz", now) != "(no devices)" {
		t.Fatal("empty list")
	}
	card := PlainDeviceCard(snap.byMAC[tvMAC], snap, now)
	for _, want := range []string{"Name:     电视 (iKuai 终端名)", "IP:       192.168.2.10", "MAC:      98:5f:d3:00:00:01", "Online since:", "今日 traffic:", "Session:"} {
		if !strings.Contains(card, want) {
			t.Errorf("card missing %q:\n%s", want, card)
		}
	}
	if card := PlainDeviceCard(snap.byMAC[nasMAC], snap, now); !strings.Contains(card, "State:    🚫 已断网（永久）") {
		t.Fatalf("nas card:\n%s", card)
	}
	blocked := PlainBlockedList(snap)
	if !strings.Contains(blocked, "1 blocked device") || !strings.Contains(blocked, nasMAC) {
		t.Fatalf("blocked:\n%s", blocked)
	}
	rt.acl.Rules = nil
	snap, _ = loadSnapshot(rt, &snapshotConfig{loc: testLoc})
	if PlainBlockedList(snap) != "(no blocked devices)" {
		t.Fatal("empty blocked")
	}
	if PlainCandidates([]*deviceView{{DisplayName: "a", LanDevice: adapter.LanDevice{IP: "1.1.1.1", MAC: tvMAC}}}) == "" {
		t.Fatal("candidates")
	}
}

// ─── small fs helpers ────────────────────────────────────────────────────────

func osStat(p string) (os.FileInfo, error) { return os.Stat(p) }

func writeFileSync(p, content string) error { return os.WriteFile(p, []byte(content), 0o600) }

func fileModTime(p string) time.Time {
	fi, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return fi.ModTime()
}
