package runner

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/telegram"
)

// ─── Command recognition ─────────────────────────────────────────────────────

// deviceUsage is the /device_help text (Chinese, like all device replies).
const deviceUsage = `📱 <b>局域网设备管理</b>（基于 iKuai 终端监控 + MAC 访问控制）

<b>查看</b>
<code>/devices [关键词]</code> — 在线设备列表，按今日流量排序，可点击打开详情
<code>/device &lt;名称|IP|MAC&gt;</code> — 设备详情卡片
<code>/device_blocked</code> — 已断网设备（含离线）

<b>控制</b>
<code>/device_block &lt;设备&gt; [时长]</code> — 断网；不带时长为永久
<code>/device_unblock &lt;设备&gt;</code> — 恢复联网
<code>/device_rename &lt;设备&gt; &lt;新名称&gt;</code> — 改名（写入 iKuai 终端名称管理）

<b>时长写法</b>
<code>30m</code> <code>2h</code> <code>1h30m</code> <code>1d</code>，纯数字为分钟；
<code>22:30</code> 表示断网到下一个 22:30。范围 1 分钟 ～ 7 天。

<b>说明</b>
• 设备可以写名称、主机名、IP 或 MAC；匹配到多台时会列出候选，不会误操作。
• 断网只断外网，不影响局域网互访；依赖 iKuai「MAC 访问控制」的黑名单模式。
• 定时断网到期后由后台任务自动恢复，精度为一个轮询周期。
• 名称里有空格的设备，请用 IP 或 MAC 指定。`

// isDeviceCommand reports whether text is one of the /device* commands.
func isDeviceCommand(text string) bool {
	first := strings.Fields(strings.TrimSpace(text))
	if len(first) == 0 {
		return false
	}
	switch first[0] {
	case "/devices", "/device", "/device_block", "/device_unblock", "/device_rename", "/device_blocked", "/device_help":
		return true
	default:
		return false
	}
}

// ─── Pending rename state ────────────────────────────────────────────────────

// pendingRename remembers that a chat asked to rename a MAC and is waiting
// for the next non-command text.
type pendingRename struct {
	MAC       string
	PromptID  int
	CreatedAt time.Time
}

const renamePendingTTL = 5 * time.Minute

// pendingRenames is keyed by chat ID; a mutex guards it because the Telegram
// poll loop and the callback path can both touch it.
var (
	pendingRenamesMu sync.Mutex
	pendingRenames   = map[int64]pendingRename{}
)

func setPendingRename(chatID int64, mac string, promptID int, now time.Time) {
	pendingRenamesMu.Lock()
	defer pendingRenamesMu.Unlock()
	pendingRenames[chatID] = pendingRename{MAC: mac, PromptID: promptID, CreatedAt: now}
}

func takePendingRename(chatID int64, now time.Time) (pendingRename, bool) {
	pendingRenamesMu.Lock()
	defer pendingRenamesMu.Unlock()
	p, ok := pendingRenames[chatID]
	if !ok {
		return pendingRename{}, false
	}
	delete(pendingRenames, chatID)
	if now.Sub(p.CreatedAt) > renamePendingTTL {
		return pendingRename{}, false
	}
	return p, true
}

func clearPendingRename(chatID int64) {
	pendingRenamesMu.Lock()
	defer pendingRenamesMu.Unlock()
	delete(pendingRenames, chatID)
}

// hasPendingRename reports whether the chat has an unexpired pending rename.
func hasPendingRename(chatID int64) bool {
	pendingRenamesMu.Lock()
	defer pendingRenamesMu.Unlock()
	p, ok := pendingRenames[chatID]
	return ok && time.Since(p.CreatedAt) <= renamePendingTTL
}

func (r *Runner) hasPendingRename(chatID int64) bool { return hasPendingRename(chatID) }

// ─── Router client ───────────────────────────────────────────────────────────

// newDeviceRouterFor is swapped by tests to inject a fake router.
var newDeviceRouterFor = func(r *Runner) (deviceRouter, error) { return r.newDeviceRouterReal() }

// newDeviceRouter logs in to iKuai and returns the deviceRouter view.
func (r *Runner) newDeviceRouter() (deviceRouter, error) { return newDeviceRouterFor(r) }

func (r *Runner) newDeviceRouterReal() (deviceRouter, error) {
	c, err := adapter.NewIkuaiClient(r.cfg.Ikuai.URL, r.cfg.Ikuai.Username, r.cfg.Ikuai.Password)
	if err != nil {
		return nil, err
	}
	if err := c.Login(); err != nil {
		return nil, err
	}
	return c, nil
}

// deviceLocation is the configured display timezone.
func (r *Runner) deviceLocation() *time.Location {
	return r.cfg.IkuaiDevices().Location(r.xiaoduFallbackTZ())
}

// isDeviceProtected adds the host's own MACs on top of the config list so the
// machine running switch-monitor can never lock itself out.
func (r *Runner) isDeviceProtected(mac, ip string) bool {
	for _, m := range adapter.LocalMACs() {
		if m == mac {
			return true
		}
	}
	return r.cfg.IkuaiDevices().IsProtected(mac, ip)
}

// loadDeviceSnapshot fetches a consistent view with the runner's config.
func (r *Runner) loadDeviceSnapshot(rt deviceRouter) (*deviceSnapshot, error) {
	return loadSnapshot(rt, &snapshotConfig{loc: r.deviceLocation(), isProtected: r.isDeviceProtected})
}

// ─── Telegram dispatch ───────────────────────────────────────────────────────

// handleDeviceTelegram dispatches all /device* commands. client must be a
// deviceBot (the poll loop passes *telegram.Client).
func (r *Runner) handleDeviceTelegram(ctx context.Context, client dnatSender, chatIDStr, text string, chatID int64) {
	bot, ok := client.(deviceBot)
	if !ok {
		_ = client.SendMessage(ctx, chatIDStr, "❌ 内部错误：Telegram 客户端不支持按钮")
		return
	}
	if !r.cfg.IkuaiDevicesEnabled() {
		_ = client.SendMessage(ctx, chatIDStr, "⚠️ 设备管理未启用（ikuai.devices.enabled）")
		return
	}
	// Any command cancels a pending rename for this chat.
	clearPendingRename(chatID)

	first := strings.Fields(text)[0]
	args := strings.Fields(strings.TrimSpace(strings.TrimPrefix(text, first)))
	now := time.Now()

	switch first {
	case "/device_help":
		_ = client.SendMessageHTML(ctx, chatIDStr, deviceUsage)

	case "/devices":
		rt, err := r.newDeviceRouter()
		if err != nil {
			_ = client.SendMessage(ctx, chatIDStr, "❌ iKuai 连接失败: "+err.Error())
			return
		}
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = client.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return
		}
		r.sendDeviceList(ctx, bot, chatIDStr, snap, strings.Join(args, " "), 0, now)

	case "/device_blocked":
		rt, err := r.newDeviceRouter()
		if err != nil {
			_ = client.SendMessage(ctx, chatIDStr, "❌ iKuai 连接失败: "+err.Error())
			return
		}
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = client.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return
		}
		msg := snap.renderBlockedList("", now)
		text, _ := truncateHTML(msg, maxMessageRunes)
		if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, text, blockedListKeyboard(snap.blockedViews())); err != nil {
			slog.Error("发送已断网列表失败", "chat_id", chatID, "err", err)
		}

	case "/device":
		if len(args) == 0 {
			_ = client.SendMessageHTML(ctx, chatIDStr, deviceUsage)
			return
		}
		r.withResolvedDevice(ctx, bot, chatIDStr, chatID, strings.Join(args, " "), now, func(snap *deviceSnapshot, rt deviceRouter, v *deviceView) {
			text, _ := truncateHTML(snap.renderDeviceCard(v, "", now), maxMessageRunes)
			if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, text, deviceKeyboard(v)); err != nil {
				slog.Error("发送设备卡片失败", "chat_id", chatID, "err", err)
			}
		})

	case "/device_block":
		target, dur, timed, err := splitBlockArgs(args, now, r.deviceLocation())
		if err != nil {
			_ = client.SendMessageHTML(ctx, chatIDStr, "⚠️ "+err.Error()+"\n\n"+stripHTML(deviceUsage))
			return
		}
		r.withResolvedDevice(ctx, bot, chatIDStr, chatID, target, now, func(snap *deviceSnapshot, rt deviceRouter, v *deviceView) {
			out, err := blockDevice(rt, v, dur, timed, now)
			notice := out.Text
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("断网操作", "chat_id", chatID, "mac", v.MAC, "timed", timed, "until", out.Text, "err", err)
			r.sendCardAfterAction(ctx, bot, chatIDStr, rt, v.MAC, notice, now)
		})

	case "/device_unblock":
		if len(args) == 0 {
			_ = client.SendMessageHTML(ctx, chatIDStr, "⚠️ 用法：/device_unblock &lt;设备&gt;")
			return
		}
		r.withResolvedDevice(ctx, bot, chatIDStr, chatID, strings.Join(args, " "), now, func(snap *deviceSnapshot, rt deviceRouter, v *deviceView) {
			out, err := unblockDevice(rt, v, now)
			notice := out.Text
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("恢复联网操作", "chat_id", chatID, "mac", v.MAC, "still_blocked", out.StillBlocked, "err", err)
			r.sendCardAfterAction(ctx, bot, chatIDStr, rt, v.MAC, notice, now)
		})

	case "/device_rename":
		if len(args) < 2 {
			_ = client.SendMessageHTML(ctx, chatIDStr, "⚠️ 用法：/device_rename &lt;设备&gt; &lt;新名称&gt;")
			return
		}
		target := args[0]
		newName := strings.Join(args[1:], " ")
		r.withResolvedDevice(ctx, bot, chatIDStr, chatID, target, now, func(snap *deviceSnapshot, rt deviceRouter, v *deviceView) {
			clean, err := renameDevice(rt, v, newName)
			notice := fmt.Sprintf("✅ 已改名为「%s」", clean)
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("改名操作", "chat_id", chatID, "mac", v.MAC, "name", clean, "err", err)
			r.sendCardAfterAction(ctx, bot, chatIDStr, rt, v.MAC, notice, now)
		})
	}
}

// withResolvedDevice loads a snapshot, resolves target, and invokes fn for a
// unique match. Ambiguous or missing targets produce the right reply instead.
func (r *Runner) withResolvedDevice(ctx context.Context, bot deviceBot, chatIDStr string, chatID int64, target string, now time.Time, fn func(snap *deviceSnapshot, rt deviceRouter, v *deviceView)) {
	rt, err := newDeviceRouterFor(r)
	if err != nil {
		_ = bot.SendMessage(ctx, chatIDStr, "❌ iKuai 连接失败: "+err.Error())
		return
	}
	snap, err := r.loadDeviceSnapshot(rt)
	if err != nil {
		_ = bot.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
		return
	}
	v, cands, err := snap.resolveTarget(target)
	if err != nil {
		_ = bot.SendMessageHTML(ctx, chatIDStr, "⚠️ "+err.Error())
		return
	}
	if v == nil && len(cands) > 0 {
		msg := renderCandidates(target, cands)
		if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, msg, candidateKeyboard(cands)); err != nil {
			slog.Error("发送候选列表失败", "chat_id", chatID, "err", err)
		}
		return
	}
	if v == nil {
		_ = bot.SendMessageHTML(ctx, chatIDStr, "⚠️ 找不到设备「"+esc(target)+"」，请改用 IP 或 MAC 指定")
		return
	}
	fn(snap, rt, v)
}

// sendCardAfterAction re-reads the router so the card reflects the new state,
// then sends it with the action's result on top.
func (r *Runner) sendCardAfterAction(ctx context.Context, bot deviceBot, chatIDStr string, rt deviceRouter, mac, notice string, now time.Time) {
	snap, err := r.loadDeviceSnapshot(rt)
	if err != nil {
		_ = bot.SendMessage(ctx, chatIDStr, notice+"\n\n⚠️ 刷新设备状态失败: "+err.Error())
		return
	}
	v := snap.byMAC[mac]
	if v == nil {
		v = snap.offlineView(mac)
	}
	text, _ := truncateHTML(snap.renderDeviceCard(v, notice, now), maxMessageRunes)
	if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, text, deviceKeyboard(v)); err != nil {
		slog.Error("发送设备卡片失败", "chat_id", chatIDStr, "err", err)
	}
}

// sendDeviceList renders /devices for a page and attaches the pager keyboard.
func (r *Runner) sendDeviceList(ctx context.Context, bot deviceBot, chatIDStr string, snap *deviceSnapshot, filter string, page int, now time.Time) {
	text, totalPages, _ := snap.renderDeviceList(filter, page, now)
	text, _ = truncateHTML(text, maxMessageRunes)
	var kb telegram.InlineKeyboard
	if filter == "" {
		kb = append(kb, listButtons(pagedDevices(snap, page))...)
		kb = append(kb, listKeyboard(page, totalPages)...)
	}
	if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, text, kb); err != nil {
		slog.Error("发送设备列表失败", "chat_id", chatIDStr, "err", err)
	}
}

// pagedDevices returns the devices shown on page (mirror of renderDeviceList).
func pagedDevices(snap *deviceSnapshot, page int) []deviceView {
	totalPages := maxInt(1, (len(snap.devices)+devicesPerPage-1)/devicesPerPage)
	if page >= totalPages {
		page = totalPages - 1
	}
	if page < 0 {
		page = 0
	}
	return slicePage(snap.devices, page, devicesPerPage)
}

// ─── Callback handling ───────────────────────────────────────────────────────

// handleDeviceCallback dispatches one dv: callback. It answers the callback
// first so the button stops spinning, then edits or sends a message.
// It returns true when the callback was a dv: payload.
func (r *Runner) handleDeviceCallback(ctx context.Context, bot deviceBot, cb *telegram.CallbackQuery) bool {
	parsed, ok := decodeDV(cb.Data)
	if !ok {
		if !strings.HasPrefix(cb.Data, cbPrefix) {
			return false
		}
		_ = bot.AnswerCallbackQuery(ctx, cb.ID, "未知操作")
		return true
	}
	// Acknowledge first so the button stops spinning, then decide whether this
	// chat may act. Unauthorized chats get only the acknowledgement.
	if cb.Message != nil && !r.isAuthorizedTelegramChat(cb.Message.Chat.ID) {
		_ = bot.AnswerCallbackQuery(ctx, cb.ID, "")
		slog.Warn("收到未授权 chat 的设备回调", "chat_id", cb.Message.Chat.ID, "data", cb.Data)
		return true
	}
	_ = bot.AnswerCallbackQuery(ctx, cb.ID, "")
	if cb.Message == nil {
		return true
	}
	chatID := cb.Message.Chat.ID
	if !r.cfg.IkuaiDevicesEnabled() {
		_ = bot.SendMessage(ctx, strconv.FormatInt(chatID, 10), "⚠️ 设备管理未启用（ikuai.devices.enabled）")
		return true
	}
	chatIDStr := strconv.FormatInt(chatID, 10)
	msgID := cb.Message.MessageID
	now := time.Now()

	// Always acknowledge, then act.
	rt, err := r.newDeviceRouter()
	if err != nil {
		_ = bot.SendMessage(ctx, chatIDStr, "❌ iKuai 连接失败: "+err.Error())
		return true
	}

	switch parsed.Action {
	case cbOpen:
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = bot.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return true
		}
		v := snap.byMAC[parsed.MAC]
		if v == nil {
			v = snap.offlineView(parsed.MAC)
		}
		text, _ := truncateHTML(snap.renderDeviceCard(v, "", now), maxMessageRunes)
		if _, err := bot.SendMessageKeyboard(ctx, chatIDStr, text, deviceKeyboard(v)); err != nil {
			slog.Error("打开设备卡片失败", "chat_id", chatID, "err", err)
		}

	case cbInfo, cbBlock, cbTimed, cbUnblock:
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = bot.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return true
		}
		v := snap.byMAC[parsed.MAC]
		if v == nil {
			v = snap.offlineView(parsed.MAC)
		}
		notice := ""
		switch parsed.Action {
		case cbBlock:
			out, err := blockDevice(rt, v, 0, false, now)
			notice = out.Text
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("断网操作(按钮)", "chat_id", chatID, "mac", v.MAC, "err", err)
		case cbTimed:
			mins, _ := strconv.Atoi(parsed.Arg)
			out, err := blockDevice(rt, v, time.Duration(mins)*time.Minute, true, now)
			notice = out.Text
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("定时断网操作(按钮)", "chat_id", chatID, "mac", v.MAC, "minutes", mins, "err", err)
		case cbUnblock:
			out, err := unblockDevice(rt, v, now)
			notice = out.Text
			if err != nil {
				notice = "❌ " + err.Error()
			}
			slog.Info("恢复联网操作(按钮)", "chat_id", chatID, "mac", v.MAC, "err", err)
		}
		// Re-read so the card shows the new state.
		snap, err = r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = bot.SendMessage(ctx, chatIDStr, notice+"\n\n⚠️ 刷新设备状态失败: "+err.Error())
			return true
		}
		v = snap.byMAC[parsed.MAC]
		if v == nil {
			v = snap.offlineView(parsed.MAC)
		}
		text, _ := truncateHTML(snap.renderDeviceCard(v, notice, now), maxMessageRunes)
		r.editOrSend(ctx, bot, chatIDStr, msgID, text, deviceKeyboard(v))

	case cbUnlist:
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = bot.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return true
		}
		v := snap.byMAC[parsed.MAC]
		if v == nil {
			v = snap.offlineView(parsed.MAC)
		}
		out, err := unblockDevice(rt, v, now)
		notice := out.Text
		if err != nil {
			notice = "❌ " + err.Error()
		}
		slog.Info("恢复联网操作(列表按钮)", "chat_id", chatID, "mac", v.MAC, "err", err)
		snap, err = r.loadDeviceSnapshot(rt)
		if err == nil {
			text, _ := truncateHTML(snap.renderBlockedList(notice, now), maxMessageRunes)
			r.editOrSend(ctx, bot, chatIDStr, msgID, text, blockedListKeyboard(snap.blockedViews()))
		} else {
			_ = bot.SendMessage(ctx, chatIDStr, notice)
		}

	case cbRename:
		prompt := fmt.Sprintf("请回复「%s」的新名称（最多 15 个字，空格会换成 -）", trimDisplay(snap2Name(rt, parsed.MAC, now), 24))
		m, err := bot.SendMessageForceReply(ctx, chatIDStr, prompt)
		if err != nil {
			slog.Error("发送改名提示失败", "chat_id", chatID, "err", err)
			_ = bot.SendMessage(ctx, chatIDStr, "❌ 发送改名提示失败: "+err.Error())
			return true
		}
		setPendingRename(chatID, parsed.MAC, m.MessageID, now)

	case cbList:
		page, _ := strconv.Atoi(parsed.Arg)
		snap, err := r.loadDeviceSnapshot(rt)
		if err != nil {
			_ = bot.SendMessage(ctx, chatIDStr, "❌ "+err.Error())
			return true
		}
		text, totalPages, _ := snap.renderDeviceList("", page, now)
		text, _ = truncateHTML(text, maxMessageRunes)
		var kb telegram.InlineKeyboard
		kb = append(kb, listButtons(pagedDevices(snap, page))...)
		kb = append(kb, listKeyboard(page, totalPages)...)
		r.editOrSend(ctx, bot, chatIDStr, msgID, text, kb)
	}
	return true
}

// snap2Name fetches a snapshot just to display the current name in a prompt.
func snap2Name(rt deviceRouter, mac string, now time.Time) string {
	snap, err := loadSnapshot(rt, &snapshotConfig{loc: time.Local})
	if err != nil || snap == nil {
		return "设备"
	}
	if v, ok := snap.byMAC[mac]; ok {
		return v.DisplayName
	}
	return snap.offlineView(mac).DisplayName
}

// editOrSend edits a message in place, treating "not modified" as success and
// falling back to a new message on other failures.
func (r *Runner) editOrSend(ctx context.Context, bot deviceBot, chatIDStr string, msgID int, text string, kb telegram.InlineKeyboard) {
	err := bot.EditMessageText(ctx, chatIDStr, msgID, text, kb)
	if err == nil || telegram.IsNotModified(err) {
		return
	}
	slog.Warn("编辑消息失败，改为发送新消息", "chat_id", chatIDStr, "message_id", msgID, "err", err)
	if _, serr := bot.SendMessageKeyboard(ctx, chatIDStr, text, kb); serr != nil {
		slog.Error("发送新消息也失败", "chat_id", chatIDStr, "err", serr)
	}
}

// handlePendingRenameText consumes the next non-command text of a chat that
// has a pending rename. Returns true when the text was consumed.
func (r *Runner) handlePendingRenameText(ctx context.Context, client dnatSender, chatIDStr, text string, chatID int64, replyTo *telegram.Message) bool {
	p, ok := takePendingRename(chatID, time.Now())
	if !ok {
		return false
	}
	name := strings.TrimSpace(text)
	if name == "" {
		return true
	}
	bot, _ := client.(deviceBot)
	if !r.cfg.IkuaiDevicesEnabled() {
		_ = client.SendMessage(ctx, chatIDStr, "⚠️ 设备管理未启用（ikuai.devices.enabled）")
		return true
	}
	rt, err := r.newDeviceRouter()
	if err != nil {
		_ = client.SendMessage(ctx, chatIDStr, "❌ iKuai 连接失败: "+err.Error())
		return true
	}
	// A reply to a different message than the prompt still counts: the chat
	// asked for a rename and this is its next free text.
	_ = replyTo
	v := &deviceView{LanDevice: adapter.LanDevice{MAC: p.MAC}}
	clean, err := renameDevice(rt, v, name)
	if err != nil {
		_ = client.SendMessage(ctx, chatIDStr, "❌ "+err.Error()+"\n\n请重新回复新名称，或发送 /device_rename")
		// Keep the pending state so the user can retry within the TTL.
		setPendingRename(chatID, p.MAC, p.PromptID, p.CreatedAt)
		return true
	}
	slog.Info("改名操作(回复)", "chat_id", chatID, "mac", p.MAC, "name", clean)
	if bot == nil {
		_ = client.SendMessage(ctx, chatIDStr, fmt.Sprintf("✅ 已改名为「%s」", clean))
		return true
	}
	now := time.Now()
	r.sendCardAfterAction(ctx, bot, chatIDStr, rt, p.MAC, fmt.Sprintf("✅ 已改名为「%s」", clean), now)
	return true
}
