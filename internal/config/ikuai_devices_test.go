package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfig_IkuaiDevicesDefaults(t *testing.T) {
	p := writeTempConfig(t, `
ikuai:
  enabled: true
  url: https://192.168.2.1
  username: admin
  password: x
  devices:
    enabled: true
    new_device_alert: true
    poll_interval_seconds: 5
    timezone: Asia/Shanghai
    protected:
      - "AA:BB:CC:DD:EE:FF"
      - 192.168.2.178
      - 1c-1b-0d-aa-bb-cc
log_dir: logs
`)
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.IkuaiDevicesEnabled() {
		t.Fatal("devices should be enabled")
	}
	d := cfg.Ikuai.Devices
	if !d.NewDeviceAlert {
		t.Fatal("new_device_alert")
	}
	// 5s is below the floor → 15s.
	if got := d.PollInterval(); got != 15*time.Second {
		t.Fatalf("PollInterval = %v", got)
	}
	if got := d.StateFilePath(cfg.LogDir); got != filepath.Join("logs", "ikuai_known_devices.json") {
		t.Fatalf("StateFilePath = %q", got)
	}
	loc := d.Location("")
	if _, off := time.Date(2026, 1, 1, 0, 0, 0, 0, loc).Zone(); off != 8*3600 {
		t.Fatalf("Location = %v", loc)
	}
	if !d.IsProtected("aa:bb:cc:dd:ee:ff", "") || !d.IsProtected("", "192.168.2.178") || !d.IsProtected("1C:1B:0D:AA:BB:CC", "") {
		t.Fatal("protected entries not matched")
	}
	if d.IsProtected("00:00:00:00:00:01", "10.0.0.1") {
		t.Fatal("unrelated device reported protected")
	}
	// Explicit state_file wins.
	d.StateFile = "/var/lib/sm/known.json"
	if got := d.StateFilePath("logs"); got != "/var/lib/sm/known.json" {
		t.Fatalf("StateFilePath = %q", got)
	}
	// Poll interval above the floor is kept.
	d.PollIntervalSec = 120
	if got := d.PollInterval(); got != 120*time.Second {
		t.Fatalf("PollInterval = %v", got)
	}
	// Nil section behaves as disabled / default.
	var nilD *IkuaiDevicesConfig
	if nilD.PollInterval() != 60*time.Second || nilD.IsProtected("aa", "") || nilD.StateFilePath("logs") != filepath.Join("logs", "ikuai_known_devices.json") {
		t.Fatal("nil receivers misbehaved")
	}
}

func TestLoadConfig_IkuaiDevicesAbsent(t *testing.T) {
	p := writeTempConfig(t, "ikuai:\n  enabled: true\n  url: https://x\n")
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IkuaiDevicesEnabled() {
		t.Fatal("devices should be disabled when the section is absent")
	}
	if cfg.IkuaiDevices() != nil {
		t.Fatal("IkuaiDevices should be nil")
	}
	// Without ikuai at all.
	cfg2, err := LoadConfig(writeTempConfig(t, "switches: []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.IkuaiDevicesEnabled() || cfg2.IkuaiDevices() != nil {
		t.Fatal("no ikuai section")
	}
}

func TestLoadConfig_IkuaiDevicesValidation(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"bad protected entry", "ikuai:\n  devices:\n    enabled: true\n    protected: [\"not-a-mac\"]\n", "protected"},
		{"bad protected ip", "ikuai:\n  devices:\n    enabled: true\n    protected: [\"192.168.2.999\"]\n", "protected"},
		{"bad timezone", "ikuai:\n  devices:\n    enabled: true\n    timezone: Mars/Olympus\n", "timezone"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadConfig(writeTempConfig(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
	// Empty entries are dropped by the parser (not an error), and a list that
	// becomes empty is fine.
	cfgEmpty, err := LoadConfig(writeTempConfig(t, "ikuai:\n  devices:\n    enabled: true\n    protected: [\"aa:bb:cc:dd:ee:ff\", \"\"]\n"))
	if err != nil {
		t.Fatalf("empty protected entry should be ignored: %v", err)
	}
	if len(cfgEmpty.Ikuai.Devices.Protected) != 1 {
		t.Fatalf("protected = %v", cfgEmpty.Ikuai.Devices.Protected)
	}
	// Validation is skipped while disabled so a half-written section can be staged.
	if _, err := LoadConfig(writeTempConfig(t, "ikuai:\n  devices:\n    enabled: false\n    protected: [\"junk\"]\n    timezone: Nope\n")); err != nil {
		t.Fatalf("disabled section must not be validated: %v", err)
	}
	// ikuai.enabled=false but devices.enabled=true → devices still off overall.
	cfg, err := LoadConfig(writeTempConfig(t, "ikuai:\n  enabled: false\n  devices:\n    enabled: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IkuaiDevicesEnabled() {
		t.Fatal("devices require ikuai.enabled")
	}
}
