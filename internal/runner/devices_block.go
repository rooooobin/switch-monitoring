package runner

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"switch-monitor/internal/adapter"
)

// ─── Block / unblock state machine ───────────────────────────────────────────
//
// All state lives on the router: own rules carry a "switch-monitor" comment
// marker (and an expiry for timed blocks), so nothing is lost across restarts
// or when the CLI and the daemon both act.

// blockOutcome describes what blockDevice did, in user-facing Chinese.
type blockOutcome struct {
	Text       string
	RuleID     int
	AlreadyWas bool // blocked before, nothing changed
}

// blockDevice applies a (possibly timed) block for mac. now is injectable for
// tests. protected is the caller's decision (host MACs + config list).
func blockDevice(rt deviceRouter, d *deviceView, dur time.Duration, timed bool, now time.Time) (blockOutcome, error) {
	if d.Protected {
		return blockOutcome{}, fmt.Errorf("🛡 %s 是受保护设备，不能断网", d.DisplayName)
	}
	acl, err := rt.ListMacACL()
	if err != nil {
		return blockOutcome{}, fmt.Errorf("读取 MAC 访问控制失败，无法断网: %w", err)
	}
	switch acl.Mode {
	case adapter.MACACLWhitelist:
		return blockOutcome{}, fmt.Errorf("当前是白名单模式，黑名单规则不生效。请先在 iKuai「策略中心 → MAC访问控制」切换为黑名单模式")
	case adapter.MACACLUnknown:
		slog.Warn("iKuai acl_mac mode unknown; treating as blacklist", "mac", d.MAC)
	}

	until := time.Time{}
	comment := adapter.OwnRuleComment(time.Time{})
	label := "永久"
	if timed {
		until = now.Add(dur).Truncate(time.Minute)
		comment = adapter.OwnRuleComment(until)
		label = "至 " + formatClock(until, now.Location()) + " 自动恢复"
	}
	termname := ownRuleTermName(d.DisplayName)

	// 1. Own rule exists → update marker + make sure it is enabled.
	var own *adapter.MacACLRule
	var manual []adapter.MacACLRule
	for i := range acl.Rules {
		r := &acl.Rules[i]
		if !containsMAC(r.MACs, d.MAC) {
			continue
		}
		if r.IsOwnRule() {
			if own == nil {
				own = r
			}
			continue
		}
		manual = append(manual, *r)
	}
	if own != nil {
		enabled := true
		if err := rt.UpdateMacACL(own.ID, comment, &enabled); err != nil {
			return blockOutcome{}, fmt.Errorf("更新断网规则失败: %w", err)
		}
		if err := confirmBlocked(rt, d.MAC); err != nil {
			return blockOutcome{}, err
		}
		return blockOutcome{Text: fmt.Sprintf("🚫 %s 已断网（%s）", d.DisplayName, label), RuleID: own.ID}, nil
	}

	// 2. Only manual rules → do not add a second rule; report it.
	enabledManual := enabledManualRules(manual)
	if len(enabledManual) > 0 {
		names := ruleNames(enabledManual)
		return blockOutcome{
			Text:       fmt.Sprintf("ℹ️ %s 已被 iKuai 规则「%s」断网，未重复添加", d.DisplayName, names),
			AlreadyWas: true,
		}, nil
	}

	// 3. Fresh block.
	id, err := rt.AddMacACL(adapter.OwnRuleTagname(d.MAC), termname, d.MAC, comment)
	if err != nil {
		return blockOutcome{}, fmt.Errorf("添加断网规则失败: %w", err)
	}
	if err := confirmBlocked(rt, d.MAC); err != nil {
		return blockOutcome{}, err
	}
	return blockOutcome{Text: fmt.Sprintf("🚫 %s 已断网（%s）", d.DisplayName, label), RuleID: id}, nil
}

// unblockOutcome describes what unblockDevice did.
type unblockOutcome struct {
	Text          string
	StillBlocked  bool // a multi-MAC manual rule still covers the device
	ManualRuleIDs []int
}

// unblockDevice restores network access for mac.
func unblockDevice(rt deviceRouter, d *deviceView, now time.Time) (unblockOutcome, error) {
	acl, err := rt.ListMacACL()
	if err != nil {
		return unblockOutcome{}, fmt.Errorf("读取 MAC 访问控制失败，无法恢复: %w", err)
	}
	var ownIDs, singleManual, multiManual []adapter.MacACLRule
	for _, r := range acl.Rules {
		if !containsMAC(r.MACs, d.MAC) {
			continue
		}
		switch {
		case r.IsOwnRule():
			ownIDs = append(ownIDs, r)
		case !r.Enabled:
			// already off: nothing to do
		case len(r.MACs) == 1:
			singleManual = append(singleManual, r)
		default:
			multiManual = append(multiManual, r)
		}
	}
	// Delete own rules (an already-missing rule is "done").
	if len(ownIDs) > 0 {
		ids := make([]int, 0, len(ownIDs))
		for _, r := range ownIDs {
			ids = append(ids, r.ID)
		}
		if err := rt.DeleteMacACL(ids...); err != nil {
			return unblockOutcome{}, fmt.Errorf("删除断网规则失败: %w", err)
		}
	}
	// Disable single-MAC manual rules instead of deleting them.
	if len(singleManual) > 0 {
		ids := make([]int, 0, len(singleManual))
		for _, r := range singleManual {
			ids = append(ids, r.ID)
		}
		if err := rt.SetMacACLEnabled(ids, false); err != nil {
			return unblockOutcome{}, fmt.Errorf("禁用手动规则失败: %w", err)
		}
	}
	// Read back: still blocked by anything enabled?
	still, err := stillBlockedBy(rt, d.MAC)
	if err != nil {
		return unblockOutcome{}, err
	}
	var b strings.Builder
	switch {
	case len(ownIDs) > 0 && len(singleManual) > 0:
		b.WriteString(fmt.Sprintf("✅ %s 已恢复联网（已删除本工具规则，并禁用手动规则「%s」）", d.DisplayName, ruleNames(singleManual)))
	case len(ownIDs) > 0:
		b.WriteString(fmt.Sprintf("✅ %s 已恢复联网", d.DisplayName))
	case len(singleManual) > 0:
		b.WriteString(fmt.Sprintf("✅ %s 已恢复联网（已禁用手动规则「%s」，可在 iKuai 中重新启用）", d.DisplayName, ruleNames(singleManual)))
	case len(multiManual) == 0:
		b.WriteString(fmt.Sprintf("ℹ️ %s 当前未被断网", d.DisplayName))
	}
	var manualIDs []int
	if len(still) > 0 {
		names := ruleNames(still)
		total := 0
		for _, r := range still {
			total += len(r.MACs)
			manualIDs = append(manualIDs, r.ID)
		}
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString(fmt.Sprintf("⚠️ 仍被 iKuai 规则「%s」（包含 %d 台设备）拦截，请在 iKuai 中处理", names, total))
	}
	return unblockOutcome{Text: b.String(), StillBlocked: len(still) > 0, ManualRuleIDs: manualIDs}, nil
}

// stillBlockedBy returns the enabled manual rules that still cover mac.
func stillBlockedBy(rt deviceRouter, mac string) ([]adapter.MacACLRule, error) {
	acl, err := rt.ListMacACL()
	if err != nil {
		return nil, fmt.Errorf("回读 MAC 访问控制失败: %w", err)
	}
	var out []adapter.MacACLRule
	for _, r := range acl.Rules {
		if r.Enabled && !r.IsOwnRule() && containsMAC(r.MACs, mac) {
			out = append(out, r)
		}
	}
	return out, nil
}

// confirmBlocked re-reads the ACL and fails unless mac is covered by an
// enabled own rule. This is the "read back before claiming success" step.
func confirmBlocked(rt deviceRouter, mac string) error {
	acl, err := rt.ListMacACL()
	if err != nil {
		return fmt.Errorf("回读断网状态失败: %w", err)
	}
	for _, r := range acl.Rules {
		if r.Enabled && r.IsOwnRule() && containsMAC(r.MACs, mac) {
			return nil
		}
	}
	return fmt.Errorf("断网规则未生效，请到 iKuai「MAC访问控制」检查")
}

// expireOwnTimedRules deletes own timed rules whose deadline has passed. It
// returns the devices (MAC, name) that were actually restored, i.e. rules
// that were enabled and got deleted. Failures are logged and retried next round.
func expireOwnTimedRules(rt deviceRouter, now time.Time) ([]expiredRule, error) {
	acl, err := rt.ListMacACL()
	if err != nil {
		return nil, err
	}
	var expired []expiredRule
	for _, r := range acl.Rules {
		until, ok := r.OwnRuleUntil()
		if !ok || until.After(now) {
			continue
		}
		if err := rt.DeleteMacACL(r.ID); err != nil {
			slog.Warn("定时断网到期但删除规则失败，下一轮重试", "rule_id", r.ID, "mac", strings.Join(r.MACs, ","), "err", err)
			continue
		}
		slog.Info("定时断网到期，已删除规则", "rule_id", r.ID, "mac", strings.Join(r.MACs, ","), "until", until)
		// Only a rule that was actually enforcing gets an "已恢复" notice; a
		// disabled timed rule was already not blocking anyone.
		if r.Enabled {
			expired = append(expired, expiredRule{MACs: r.MACs, Name: r.TermName})
		}
	}
	return expired, nil
}

type expiredRule struct {
	MACs []string
	Name string
}

// renameDevice writes name into 终端名称管理 and returns the normalised name.
func renameDevice(rt deviceRouter, d *deviceView, name string) (string, error) {
	clean := deviceNameFormatter(name)
	if clean == "" {
		return "", fmt.Errorf("名称 %q 无效：只保留中英文、数字、- 和 _，最多 15 个字", name)
	}
	if _, err := rt.SetMacName(d.MAC, clean); err != nil {
		return "", fmt.Errorf("写入终端名称失败: %w", err)
	}
	return clean, nil
}

// deviceNameFormatter reuses the DNAT name rules: spaces → '-', only
// letters/digits/CJK/-/_, at most 15 runes.
func deviceNameFormatter(s string) string {
	return dnatFieldFormatter(s, adapter.DNATMaxTagnameLen, false)
}

// ownRuleTermName is the termname for an own rule: display name restricted to
// CJK/letters/digits (iKuai's rule for this field), max 21 runes, "device" if empty.
func ownRuleTermName(display string) string {
	var out []rune
	for _, r := range display {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', isCJKRune(r):
			out = append(out, r)
		}
		if len(out) == 21 {
			break
		}
	}
	out = []rune(strings.TrimSpace(string(out)))
	if len(out) == 0 {
		return "device"
	}
	return string(out)
}

// ruleNames joins rule display names with "、".
func ruleNames(rules []adapter.MacACLRule) string {
	names := make([]string, 0, len(rules))
	for _, r := range rules {
		n := r.TagName
		if n == "" {
			n = r.TermName
		}
		if n == "" {
			n = fmt.Sprintf("#%d", r.ID)
		}
		names = append(names, n)
	}
	return strings.Join(names, "、")
}

func enabledManualRules(rules []adapter.MacACLRule) []adapter.MacACLRule {
	var out []adapter.MacACLRule
	for _, r := range rules {
		if r.Enabled {
			out = append(out, r)
		}
	}
	return out
}

func containsMAC(macs []string, mac string) bool {
	for _, m := range macs {
		if m == mac {
			return true
		}
	}
	return false
}
