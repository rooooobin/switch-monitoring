//go:build integration

package runner

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/config"
)

// liveDeviceEnv returns the router credentials and skips when unset.
func liveDeviceEnv(t *testing.T) (string, string, string) {
	t.Helper()
	url := os.Getenv("IKUAI_URL")
	user := os.Getenv("IKUAI_USER")
	pass := os.Getenv("IKUAI_PASS")
	if url == "" || user == "" || pass == "" {
		t.Skip("set IKUAI_URL, IKUAI_USER, IKUAI_PASS to run live test")
	}
	return url, user, pass
}

// liveFakeMAC is a locally-administered address that cannot be a real device.
const liveFakeMAC = "02:53:4d:00:00:03"

// newLiveDeviceRunner builds a Runner wired to the real router with a fake bot
// and a config that enables device management. Cleanup removes leftover rules.
func newLiveDeviceRunner(t *testing.T) (*Runner, *fakeDeviceBot) {
	t.Helper()
	url, user, pass := liveDeviceEnv(t)
	cfg := &config.MonitorConfig{
		LogDir: t.TempDir(),
		Ikuai: &config.IkuaiConfig{Enabled: true, URL: url, Username: user, Password: pass,
			Devices: &config.IkuaiDevicesConfig{Enabled: true, NewDeviceAlert: false, Timezone: "Asia/Shanghai"}},
		Telegram: &config.TelegramConfig{Enabled: true, ListenCommands: true, Recipients: []config.TelegramRecipient{{Token: "T", ChatID: "42"}}},
	}
	r := New(cfg, "", true, false)
	cfg.Telegram.Enabled = true
	bot := &fakeDeviceBot{}
	// Leftover cleanup: remove any own rule for the fake MAC.
	t.Cleanup(func() {
		rt, err := r.newDeviceRouterReal()
		if err != nil {
			return
		}
		if acl, err := rt.ListMacACL(); err == nil {
			var ids []int
			for _, rule := range acl.Rules {
				for _, m := range rule.MACs {
					if m == liveFakeMAC {
						ids = append(ids, rule.ID)
					}
				}
			}
			if len(ids) > 0 {
				_ = rt.DeleteMacACL(ids...)
			}
		}
		// Blocking a MAC makes iKuai auto-create a 终端名称管理 entry named
		// after the rule's termname; remove it too (verified on 4.0.313).
		url, user, pass := liveDeviceEnv(t)
		if c, err := adapter.NewIkuaiClient(url, user, pass); err == nil && c.Login() == nil {
			if names, err := c.ListMacNames(); err == nil {
				for _, n := range names {
					if n.MAC == liveFakeMAC {
						_ = c.DeleteMacName(n.ID)
					}
				}
			}
		}
	})
	return r, bot
}

// TestLiveDeviceTimedBlockExpiry does a 1-minute timed block on a fake MAC via
// the real router, verifies the rule carries the expiry marker, then runs the
// expiry pass with "now" moved 2 minutes ahead and checks the rule is removed
// and an expiry notice is produced.
//
//	IKUAI_URL=... IKUAI_USER=... IKUAI_PASS=... \
//	  go test -tags=integration -v ./internal/runner -run TestLiveDeviceTimedBlockExpiry
func TestLiveDeviceTimedBlockExpiry(t *testing.T) {
	r, _ := newLiveDeviceRunner(t)
	rt, err := r.newDeviceRouterReal()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	v := &deviceView{LanDevice: adapter.LanDevice{MAC: liveFakeMAC}, DisplayName: "sm-live-test"}
	out, err := blockDevice(rt, v, time.Minute, true, now)
	if err != nil {
		t.Fatalf("blockDevice: %v", err)
	}
	t.Logf("block: %s", out.Text)

	acl, err := rt.ListMacACL()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, rule := range acl.Rules {
		if len(rule.MACs) == 1 && rule.MACs[0] == liveFakeMAC {
			until, ok := rule.OwnRuleUntil()
			if !ok || !rule.IsOwnRule() || !rule.Enabled {
				t.Fatalf("rule missing expiry marker: %+v", rule)
			}
			if until.Before(now) || until.After(now.Add(2*time.Minute)) {
				t.Fatalf("until %v not within (now, now+2m)", until)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("rule not found after block")
	}

	// Run the expiry pass 2 minutes in the future.
	later := now.Add(2 * time.Minute)
	expired, err := expireOwnTimedRules(rt, later)
	if err != nil {
		t.Fatalf("expireOwnTimedRules: %v", err)
	}
	if len(expired) != 1 || expired[0].MACs[0] != liveFakeMAC {
		t.Fatalf("expired = %+v", expired)
	}
	acl, _ = rt.ListMacACL()
	for _, rule := range acl.Rules {
		for _, m := range rule.MACs {
			if m == liveFakeMAC {
				t.Fatalf("rule should have been removed: %+v", rule)
			}
		}
	}
	t.Logf("expiry notice: %s", renderExpiryPush(expired[0].Name))
}

// TestLiveDevicePermanentBlockAndUnblock blocks a fake MAC permanently via the
// Telegram command path, then restores it via the unblock command.
//
//	IKUAI_URL=... IKUAI_USER=... IKUAI_PASS=... \
//	  go test -tags=integration -v ./internal/runner -run TestLiveDevicePermanentBlockAndUnblock
func TestLiveDevicePermanentBlockAndUnblock(t *testing.T) {
	r, bot := newLiveDeviceRunner(t)
	ctx := context.Background()
	mac := liveFakeMAC
	// Target by MAC so resolution works even though the device is offline.
	r.handleDeviceTelegram(ctx, bot, "42", "/device_block "+mac, 42)
	m := bot.last()
	if !strings.Contains(m.text, "已断网（永久）") {
		t.Fatalf("block reply = %s", m.text)
	}
	rt, err := r.newDeviceRouterReal()
	if err != nil {
		t.Fatal(err)
	}
	acl, _ := rt.ListMacACL()
	found := false
	for _, rule := range acl.Rules {
		for _, m2 := range rule.MACs {
			if m2 == mac && rule.Enabled && rule.IsOwnRule() {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("own rule not present after /device_block")
	}

	r.handleDeviceTelegram(ctx, bot, "42", "/device_unblock "+mac, 42)
	m = bot.last()
	if !strings.Contains(m.text, "已恢复联网") {
		t.Fatalf("unblock reply = %s", m.text)
	}
	acl, _ = rt.ListMacACL()
	for _, rule := range acl.Rules {
		for _, m2 := range rule.MACs {
			if m2 == mac {
				t.Fatalf("rule should be gone after /device_unblock: %+v", rule)
			}
		}
	}
}

// TestLiveDeviceRename renames a fake MAC through the Telegram command and
// the rename-reply flow, then removes the entry.
//
//	IKUAI_URL=... IKUAI_USER=... IKUAI_PASS=... \
//	  go test -tags=integration -v ./internal/runner -run TestLiveDeviceRename
func TestLiveDeviceRename(t *testing.T) {
	r, bot := newLiveDeviceRunner(t)
	mac := "02:53:4d:00:00:04"
	rt, err := r.newDeviceRouterReal()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		names, err := rt.ListMacNames()
		if err != nil {
			return
		}
		for _, n := range names {
			if n.MAC == mac {
				// The runner's router interface has no DeleteMacName; build a
				// concrete client for the cleanup.
				url, user, pass := liveDeviceEnv(t)
				c, err := adapter.NewIkuaiClient(url, user, pass)
				if err == nil && c.Login() == nil {
					_ = c.DeleteMacName(n.ID)
				}
			}
		}
	})
	ctx := context.Background()
	r.handleDeviceTelegram(ctx, bot, "42", "/device_rename "+mac+" sm-live-rename", 42)
	m := bot.last()
	if !strings.Contains(m.text, "已改名为「sm-live-rename」") {
		t.Fatalf("rename reply = %s", m.text)
	}
	names, err := rt.ListMacNames()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range names {
		if n.MAC == mac && n.Name == "sm-live-rename" {
			found = true
		}
	}
	if !found {
		t.Fatalf("entry not written: %+v", names)
	}
}
