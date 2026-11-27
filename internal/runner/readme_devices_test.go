package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// botFatherBlockRe finds the ```text fenced block that starts with "check - ",
// i.e. the BotFather /setcommands listing in the README.
var botFatherBlockRe = regexp.MustCompile("(?s)```text\n(check - .*?)\n```")

// TestReadmeBotFatherBlockMatchesMenu keeps the README's BotFather listing in
// lock-step with TelegramCommands(). Paste the output of
// `go test -run TestReadmeBotFatherBlockMatchesMenu -v` if this fails: the
// wanted block is printed so it can replace the stale one.
func TestReadmeBotFatherBlockMatchesMenu(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("read README: %v", err)
	}
	m := botFatherBlockRe.FindSubmatch(b)
	if m == nil {
		t.Fatal("README has no ```text block starting with 'check - ' (the BotFather /setcommands listing)")
	}
	got := strings.TrimSpace(string(m[1]))
	want := strings.TrimSpace(TelegramCommandsBotFather())
	if got != want {
		t.Errorf("README BotFather block is out of date.\n--- README has ---\n%s\n--- TelegramCommandsBotFather() renders ---\n%s", got, want)
	}
}

// TestReadmeDocumentsDeviceCommands checks the README mentions every device
// command and the new config keys, so the docs cannot silently fall behind.
func TestReadmeDocumentsDeviceCommands(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	readme := string(b)
	for _, c := range TelegramCommands() {
		switch c.Command {
		case "devices", "device", "device_block", "device_unblock", "device_rename", "device_blocked", "device_help":
			if !strings.Contains(readme, "/"+c.Command) {
				t.Errorf("README does not mention /%s", c.Command)
			}
		}
	}
	for _, key := range []string{"ikuai.devices.enabled", "ikuai.devices.new_device_alert", "ikuai.devices.poll_interval_seconds", "ikuai.devices.state_file", "ikuai.devices.timezone", "ikuai.devices.protected"} {
		if !strings.Contains(readme, key) {
			t.Errorf("README does not document %s", key)
		}
	}
	for _, sub := range []string{"ikuai devices", "ikuai device-block", "ikuai device-unblock", "ikuai device-rename", "ikuai device-blocked", "ikuai device-alert-test"} {
		if !strings.Contains(readme, sub) {
			t.Errorf("README does not mention CLI '%s'", sub)
		}
	}
}

// TestReadmeExampleConfigDocumentsDevices keeps config.example.yaml in sync.
func TestReadmeExampleConfigDocumentsDevices(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	ex := string(b)
	for _, key := range []string{"devices:", "new_device_alert:", "poll_interval_seconds:", "state_file:", "protected:"} {
		if !strings.Contains(ex, key) {
			t.Errorf("config.example.yaml does not mention %s", key)
		}
	}
}
