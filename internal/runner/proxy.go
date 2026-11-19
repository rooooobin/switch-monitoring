package runner

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/config"
)

// MihomoSwitchResult is the outcome of switching (or skipping) one instance.
type MihomoSwitchResult struct {
	Instance config.MihomoInstance
	Label    string
	Group    string
	Outbound string // outbound name actually applied (may differ in case from the request)
	Previous string // group's selection before the switch
	Changed  bool   // false when the group already pointed at Outbound
	Err      error
}

// MihomoSelectorList returns the configured instances, or nil when the
// integration is off. Callers use it to gate command handling.
func MihomoSelectorList(cfg *config.MonitorConfig) []config.MihomoInstance {
	if cfg == nil || cfg.Mihomo == nil || !cfg.Mihomo.Enabled {
		return nil
	}
	return cfg.Mihomo.Instances
}

// newMihomoClient builds a client for one instance, resolving secret_file so the
// credential can live outside the config file.
func newMihomoClient(inst config.MihomoInstance) (*adapter.MihomoClient, error) {
	secret, err := inst.SecretOrDefault()
	if err != nil {
		return nil, err
	}
	return adapter.NewMihomoClient(inst.APIBase, secret), nil
}

// SwitchMihomoInstances points the selector of every targeted instance at
// outbound. Each instance is validated first: the outbound must exist in that
// instance's own proxy group, which both catches typos and handles proxies whose
// node names differ between hosts.
//
// One instance failing never aborts the others; every outcome is reported so a
// partial switch is never mistaken for a full one.
func SwitchMihomoInstances(ctx context.Context, instances []config.MihomoInstance, targets []int, outbound string) []MihomoSwitchResult {
	results := make([]MihomoSwitchResult, 0, len(targets))
	for _, idx := range targets {
		if idx < 0 || idx >= len(instances) {
			continue
		}
		inst := instances[idx]
		res := MihomoSwitchResult{
			Instance: inst,
			Label:    inst.Label(),
			Group:    inst.SelectorOrDefault(),
			Outbound: outbound,
		}
		results = append(results, res)
		resPtr := &results[len(results)-1]

		client, err := newMihomoClient(inst)
		if err != nil {
			resPtr.Err = err
			continue
		}
		proxies, err := client.GetProxies(ctx)
		if err != nil {
			resPtr.Err = err
			continue
		}
		group, ok := proxies[res.Group]
		if !ok {
			resPtr.Err = fmt.Errorf("no proxy group %q (have: %s)", res.Group, proxyGroupNames(proxies))
			continue
		}
		if len(group.All) == 0 {
			resPtr.Err = fmt.Errorf("group %q is type %s and has no selectable outbounds", res.Group, group.Type)
			continue
		}
		name, ok := matchOutbound(group.All, outbound)
		if !ok {
			resPtr.Err = fmt.Errorf("%q is not in group %q; available: %s", outbound, res.Group, strings.Join(group.All, ", "))
			continue
		}
		resPtr.Outbound = name
		resPtr.Previous = group.Now
		if group.Now == name {
			resPtr.Changed = false
			continue
		}
		if err := client.SetSelector(ctx, res.Group, name); err != nil {
			resPtr.Err = err
			continue
		}
		resPtr.Changed = true
	}
	return results
}

// matchOutbound finds name in the group's outbound list, preferring an exact
// match and falling back to a case-insensitive one so a chat message with
// different capitalisation still works.
func matchOutbound(all []string, name string) (string, bool) {
	for _, cand := range all {
		if cand == name {
			return cand, true
		}
	}
	for _, cand := range all {
		if strings.EqualFold(cand, name) {
			return cand, true
		}
	}
	return "", false
}

// proxyGroupNames lists the selectable group names, for error messages.
func proxyGroupNames(proxies map[string]adapter.ProxyEntry) string {
	names := make([]string, 0, 8)
	for name, p := range proxies {
		if len(p.All) > 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	if len(names) > 6 {
		names = names[:6]
	}
	return strings.Join(names, ", ") + " …"
}

// mihomoUsage is the shared help text for the scoped proxy commands.
const mihomoUsage = `⚠️ <b>Mihomo proxy commands</b>

<b>Read</b>
<code>/list_proxy [target]</code>
<code>/delay_proxy &lt;proxy&gt;</code>

<b>Switch</b>
<code>/set_proxy &lt;outbound&gt; [target]</code>

<b>target</b> picks which proxy device to touch — omit it to change all:
<code>all</code> · 1-based index · alias or name
%TARGETS%`

// mihomoUsageHTML renders mihomoUsage with the configured target list.
func mihomoUsageHTML(instances []config.MihomoInstance) string {
	return strings.ReplaceAll(mihomoUsage, "%TARGETS%", html.EscapeString(config.MihomoTargets(instances)))
}

// ParseSetProxyArgs splits "/set_proxy" arguments into an outbound name and an
// optional target.
//
// Outbound names may contain spaces ("Hong Kong 01"), so the trailing token is
// only treated as a target when it actually resolves to a configured instance.
// Otherwise the whole remainder is the outbound name, and the per-group
// validation produces an error that lists both the valid outbounds and the valid
// targets — so a typo in either position is still readable.
func ParseSetProxyArgs(instances []config.MihomoInstance, args []string) (outbound, target string, err error) {
	tokens := strings.Fields(strings.Join(args, " "))
	if len(tokens) == 0 {
		return "", "", fmt.Errorf("missing outbound name")
	}
	if len(tokens) >= 2 {
		last := tokens[len(tokens)-1]
		if _, resolveErr := config.ResolveMihomoTarget(instances, last); resolveErr == nil {
			return strings.Join(tokens[:len(tokens)-1], " "), last, nil
		}
	}
	return strings.Join(tokens, " "), "", nil
}

// LooksLikeTarget reports whether tok is probably an instance target the operator
// meant to use but which did not resolve (a typo such as "ikaui", an out-of-range
// index, or a stray "all").
//
// It exists so /set_proxy can answer "unknown target" instead of "that outbound
// does not exist", which would send the operator looking at the wrong half of the
// command. A node name is never shaped like this: proxies are named after
// locations, not bare numbers or transliterated device names.
func LooksLikeTarget(instances []config.MihomoInstance, tok string) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	if strings.EqualFold(tok, config.MihomoAllTargets) {
		return true
	}
	if n, err := strconv.Atoi(tok); err == nil && strconv.Itoa(n) == tok {
		return true // canonical index, possibly out of range
	}
	// Edit distance 1 against any tag: catches transposed/typo'd aliases only.
	for _, inst := range instances {
		for _, tag := range inst.Tags() {
			if editDistanceWithin1(strings.ToLower(tok), strings.ToLower(tag)) {
				return true
			}
		}
	}
	return false
}

// editDistanceWithin1 reports whether a and b differ by at most one insertion,
// deletion, substitution or adjacent transposition (the "ikaui" → "ikuai" typo).
// The first three characters must match, so bare node names like "us6" or "hk"
// are never mistaken for an alias.
func editDistanceWithin1(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	shorter := len(ra)
	if len(rb) < shorter {
		shorter = len(rb)
	}
	if shorter < 3 {
		return false
	}
	if diff := len(ra) - len(rb); diff > 2 || diff < -2 {
		return false
	}
	// A shared prefix is what separates a mistyped alias from an unrelated node
	// name. Three characters are convincing on their own; two are enough for
	// longer strings ("ikaui" vs "ikuai"), where the distance check below does
	// the rest of the work.
	shared := 0
	for shared < shorter && ra[shared] == rb[shared] {
		shared++
	}
	if shared < 3 && !(shared >= 2 && len(ra) >= 5 && len(rb) >= 5) {
		return false
	}
	return damerauWithin1(ra, rb)
}

// damerauWithin1 is the edit-distance check proper: at most one insert, delete,
// substitute or swap of adjacent runes.
func damerauWithin1(a, b []rune) bool {
	diff := len(a) - len(b)
	if diff > 1 || diff < -1 {
		return false
	}
	i, j, edits := 0, 0, 0
	for i < len(a) && j < len(b) {
		if a[i] == b[j] {
			i++
			j++
			continue
		}
		edits++
		if edits > 1 {
			return false
		}
		switch {
		case diff > 0:
			i++
		case diff < 0:
			j++
		case i+1 < len(a) && j+1 < len(b) && a[i] == b[j+1] && a[i+1] == b[j]:
			i += 2 // adjacent transposition counts as one edit
			j += 2
		default:
			i++
			j++
		}
	}
	if i < len(a) || j < len(b) {
		edits++
	}
	return edits <= 1
}

// SplitTrailingTarget separates a trailing instance target from a value that may
// itself contain spaces (a proxy name in /delay_proxy). The last token is only
// treated as a target when it resolves against the configured instances.
func SplitTrailingTarget(instances []config.MihomoInstance, args []string) (value, target string) {
	tokens := strings.Fields(strings.Join(args, " "))
	if len(tokens) == 0 {
		return "", ""
	}
	if len(tokens) >= 2 {
		last := tokens[len(tokens)-1]
		if _, err := config.ResolveMihomoTarget(instances, last); err == nil {
			return strings.Join(tokens[:len(tokens)-1], " "), last
		}
	}
	return strings.Join(tokens, " "), ""
}

// formatSwitchResultsHTML renders per-instance outcomes as Telegram HTML.
func formatSwitchResultsHTML(results []MihomoSwitchResult) string {
	var ok, skipped, failed []string
	for _, res := range results {
		switch {
		case res.Err != nil:
			failed = append(failed, fmt.Sprintf("❌ <b>%s</b>: %s",
				html.EscapeString(res.Label), html.EscapeString(res.Err.Error())))
		case !res.Changed:
			skipped = append(skipped, fmt.Sprintf("↩️ <b>%s</b>: %s already on %s",
				html.EscapeString(res.Label), html.EscapeString(res.Group), html.EscapeString(res.Outbound)))
		default:
			ok = append(ok, fmt.Sprintf("✅ <b>%s</b>: %s → %s",
				html.EscapeString(res.Label), html.EscapeString(res.Group), html.EscapeString(res.Outbound)))
		}
	}
	lines := make([]string, 0, len(ok)+len(skipped)+len(failed))
	lines = append(lines, ok...)
	lines = append(lines, skipped...)
	lines = append(lines, failed...)
	return strings.Join(lines, "\n")
}

// handleMihomoTelegram dispatches /list_proxy, /set_proxy and /delay_proxy.
func (r *Runner) handleMihomoTelegram(ctx context.Context, client dnatSender, chatIDStr, text string, chatID int64) {
	instances := MihomoSelectorList(r.cfg)
	if len(instances) == 0 {
		_ = client.SendMessage(ctx, chatIDStr, "⚠️ Mihomo integration is not enabled in config.")
		return
	}
	cmd, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	args := strings.Fields(rest)

	switch cmd {
	case "/set_proxy":
		r.telegramSetProxy(ctx, client, chatIDStr, chatID, instances, args)
	case "/list_proxy":
		r.telegramListProxy(ctx, client, chatIDStr, chatID, instances, args)
	case "/delay_proxy":
		r.telegramDelayProxy(ctx, client, chatIDStr, chatID, instances, strings.TrimSpace(rest))
	}
}

// telegramSetProxy handles "/set_proxy <outbound> [target]".
func (r *Runner) telegramSetProxy(ctx context.Context, client dnatSender, chatIDStr string, chatID int64, instances []config.MihomoInstance, args []string) {
	outbound, target, err := ParseSetProxyArgs(instances, args)
	if err != nil {
		_ = client.SendMessageHTML(ctx, chatIDStr, mihomoUsageHTML(instances))
		return
	}
	// A trailing token that looks like a mistyped target is reported as such;
	// otherwise the outbound-validation error points at the wrong argument.
	if target == "" && len(args) >= 2 && LooksLikeTarget(instances, args[len(args)-1]) {
		_ = client.SendMessageHTML(ctx, chatIDStr, fmt.Sprintf("❌ Unknown target %s\nAvailable: %s",
			html.EscapeString(args[len(args)-1]), html.EscapeString(config.MihomoTargets(instances))))
		return
	}
	targets, err := config.ResolveMihomoTarget(instances, target)
	if err != nil {
		_ = client.SendMessageHTML(ctx, chatIDStr, "❌ "+html.EscapeString(err.Error()))
		return
	}
	slog.Info("Mihomo set_proxy via Telegram", "chat_id", chatID, "outbound", outbound, "target", target, "instance_count", len(targets))
	results := SwitchMihomoInstances(ctx, instances, targets, outbound)
	for _, res := range results {
		if res.Err != nil {
			slog.Error("Mihomo switch failed via Telegram", "chat_id", chatID, "instance", res.Label, "group", res.Group, "target", outbound, "err", res.Err)
			continue
		}
		slog.Info("Mihomo switch OK via Telegram", "chat_id", chatID, "instance", res.Label, "group", res.Group, "outbound", res.Outbound, "previous", res.Previous, "changed", res.Changed)
	}
	_ = client.SendMessageHTML(ctx, chatIDStr, formatSwitchResultsHTML(results))
}

// telegramListProxy handles "/list_proxy [target]".
func (r *Runner) telegramListProxy(ctx context.Context, client dnatSender, chatIDStr string, chatID int64, instances []config.MihomoInstance, args []string) {
	targets, err := config.ResolveMihomoTarget(instances, strings.Join(args, " "))
	if err != nil {
		_ = client.SendMessageHTML(ctx, chatIDStr, "❌ "+html.EscapeString(err.Error()))
		return
	}
	var sb strings.Builder
	for i, idx := range targets {
		inst := instances[idx]
		label := html.EscapeString(inst.Label())
		sel := inst.SelectorOrDefault()
		m, err := newMihomoClient(inst)
		if err != nil {
			sb.WriteString(fmt.Sprintf("❌ <b>%s</b>: %s\n\n", label, html.EscapeString(err.Error())))
			continue
		}
		proxies, err := m.GetProxies(ctx)
		if err != nil {
			slog.Error("Mihomo list_proxy failed via Telegram", "chat_id", chatID, "instance", inst.Label(), "err", err)
			sb.WriteString(fmt.Sprintf("❌ <b>%s</b>: %s\n\n", label, html.EscapeString(err.Error())))
			continue
		}
		p, ok := proxies[sel]
		if !ok {
			sb.WriteString(fmt.Sprintf("❌ <b>%s</b>: no proxy group %q\n\n", label, html.EscapeString(sel)))
			continue
		}
		if len(p.All) == 0 {
			sb.WriteString(fmt.Sprintf("⚠️ <b>%s</b>: group %q is type %s and has no selectable outbounds\n\n", label, html.EscapeString(sel), html.EscapeString(p.Type)))
			continue
		}
		if i > 0 {
			sb.WriteString("\n")
		}
		sb.WriteString(fmt.Sprintf("🔌 <b>%s</b> <i>(target %d)</i>\n<pre>group: %s (%s)\ncurrent: %s\n\n",
			label, idx+1, html.EscapeString(sel), html.EscapeString(p.Type), html.EscapeString(p.Now)))
		for _, name := range p.All {
			sb.WriteString(fmt.Sprintf("  %s\n", html.EscapeString(name)))
		}
		sb.WriteString("</pre>")
		slog.Info("Mihomo list_proxy OK via Telegram", "chat_id", chatID, "instance", inst.Label(), "outbounds", len(p.All), "current", p.Now)
	}
	_ = client.SendMessageHTML(ctx, chatIDStr, sb.String())
}

// telegramDelayProxy handles "/delay_proxy <proxy>"; latency is measured on every
// instance because node names differ between hosts and a missing node is itself
// worth seeing.
func (r *Runner) telegramDelayProxy(ctx context.Context, client dnatSender, chatIDStr string, chatID int64, instances []config.MihomoInstance, proxyName string) {
	if proxyName == "" {
		_ = client.SendMessage(ctx, chatIDStr, "⚠️ Usage: /delay_proxy <proxy name>")
		return
	}
	testURL := r.cfg.Mihomo.LatencyTestURLOrDefault()
	timeoutMS := r.cfg.Mihomo.LatencyTimeoutMSOrDefault()
	var sb strings.Builder
	for _, inst := range instances {
		m, err := newMihomoClient(inst)
		if err != nil {
			sb.WriteString(fmt.Sprintf("❌ <b>%s</b>: %s\n", html.EscapeString(inst.Label()), html.EscapeString(err.Error())))
			continue
		}
		delay, err := m.GetProxyDelay(ctx, proxyName, testURL, timeoutMS)
		if err != nil {
			slog.Error("Mihomo delay test failed via Telegram", "chat_id", chatID, "instance", inst.Label(), "proxy", proxyName, "error", err)
			sb.WriteString(fmt.Sprintf("❌ <b>%s</b>: %s\n", html.EscapeString(inst.Label()), html.EscapeString(err.Error())))
			continue
		}
		if delay <= 0 {
			sb.WriteString(fmt.Sprintf("⚠️ <b>%s</b>: <code>%s</code> — unreachable or failed (0 ms)\n", html.EscapeString(inst.Label()), html.EscapeString(proxyName)))
		} else {
			sb.WriteString(fmt.Sprintf("✅ <b>%s</b>: <code>%s</code> → <b>%d ms</b>\n", html.EscapeString(inst.Label()), html.EscapeString(proxyName), delay))
		}
	}
	header := fmt.Sprintf("⏱ <b>Proxy delay</b>\n<code>%s</code>\n<i>timeout %d ms</i>\n\n", html.EscapeString(proxyName), timeoutMS)
	_ = client.SendMessageHTML(ctx, chatIDStr, header+sb.String())
}

// isMihomoCommand reports whether text is a Mihomo proxy command.
func isMihomoCommand(text string) bool {
	first, _, _ := strings.Cut(strings.TrimSpace(text), " ")
	switch first {
	case "/list_proxy", "/set_proxy", "/delay_proxy":
		return true
	default:
		return false
	}
}
