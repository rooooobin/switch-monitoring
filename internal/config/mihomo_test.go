package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testInstances() []MihomoInstance {
	return []MihomoInstance{
		{Name: "iKuai Gateway", Alias: "ikuai", APIBase: "http://192.168.10.10:9090", Selector: "Proxy"},
		{Name: "Surface mihomo", Alias: "surface", APIBase: "http://127.0.0.1:9090", Selector: "Proxy"},
		{Name: "R2S Gateway", APIBase: "http://192.168.2.154:9090", Selector: "Proxy"},
	}
}

func TestResolveMihomoTarget(t *testing.T) {
	instances := testInstances()

	cases := []struct {
		target  string
		want    []int
		wantErr bool
	}{
		{"", []int{0, 1, 2}, false},
		{"all", []int{0, 1, 2}, false},
		{"ALL", []int{0, 1, 2}, false},
		{"ikuai", []int{0}, false},
		{"IKUAI", []int{0}, false},
		{"surface", []int{1}, false},
		{"r2s", []int{2}, false},         // slug of "R2S Gateway"
		{"r2s-gateway", []int{2}, false}, // full slug
		{"R2S Gateway", []int{2}, false},
		{"1", []int{0}, false},
		{"2", []int{1}, false},
		{"3", []int{2}, false},
		{"192.168.10.10", []int{0}, false}, // addressed by api_base host
		{"4", nil, true},
		{"0", nil, true},
		{"-1", nil, true},
		{"nope", nil, true},
	}
	for _, tc := range cases {
		got, err := ResolveMihomoTarget(instances, tc.target)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ResolveMihomoTarget(%q) = %v, want error", tc.target, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("ResolveMihomoTarget(%q) error: %v", tc.target, err)
			continue
		}
		if len(got) != len(tc.want) {
			t.Errorf("ResolveMihomoTarget(%q) = %v, want %v", tc.target, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("ResolveMihomoTarget(%q) = %v, want %v", tc.target, got, tc.want)
				break
			}
		}
	}
}

// A typo must never silently expand to "every instance": that is the behaviour
// scoped switching exists to prevent.
func TestResolveMihomoTargetTypoDoesNotFallBackToAll(t *testing.T) {
	instances := testInstances()
	got, err := ResolveMihomoTarget(instances, "ikaui") // transposed
	if err == nil {
		t.Fatalf("typo target resolved to %v, want error", got)
	}
}

func TestResolveMihomoTargetAmbiguous(t *testing.T) {
	instances := []MihomoInstance{
		{Name: "mihomo", APIBase: "http://10.0.0.1:9090"},
		{Name: "mihomo", APIBase: "http://10.0.0.2:9090"},
	}
	if _, err := ResolveMihomoTarget(instances, "mihomo"); err == nil {
		t.Fatal("duplicate name should be ambiguous, want error")
	}
	// The index still works, which is what the error message recommends.
	if got, err := ResolveMihomoTarget(instances, "2"); err != nil || len(got) != 1 || got[0] != 1 {
		t.Fatalf("index target = %v, %v", got, err)
	}
}

func TestMihomoInstanceLabelAndTags(t *testing.T) {
	inst := MihomoInstance{Name: "iKuai Gateway", Alias: "ikuai"}
	if got := inst.Label(); got != "ikuai" {
		t.Errorf("Label() = %q, want alias", got)
	}
	tags := inst.Tags()
	want := map[string]bool{"ikuai": true, "iKuai Gateway": true, "ikuai-gateway": true}
	for _, tag := range tags {
		delete(want, tag)
	}
	if len(want) != 0 {
		t.Errorf("Tags() = %v, missing %v", tags, want)
	}

	// No alias: the name is the label, and a gateway-less mihomo keeps its name.
	plain := MihomoInstance{Name: "Surface mihomo"}
	if plain.Label() != "Surface mihomo" {
		t.Errorf("Label() = %q", plain.Label())
	}
	var empty MihomoInstance
	if empty.Label() != "mihomo" {
		t.Errorf("empty Label() = %q", empty.Label())
	}
}

func TestSecretOrDefault(t *testing.T) {
	inst := MihomoInstance{Name: "x", Secret: "inline-secret"}
	if got, err := inst.SecretOrDefault(); err != nil || got != "inline-secret" {
		t.Fatalf("inline secret = %q, %v", got, err)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "api-secret")
	if err := os.WriteFile(path, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst.SecretFile = path
	inst.Secret = "inline-secret"
	// secret_file wins, and the trailing newline is trimmed.
	if got, err := inst.SecretOrDefault(); err != nil || got != "file-secret" {
		t.Fatalf("file secret = %q, %v", got, err)
	}

	inst.SecretFile = filepath.Join(dir, "missing")
	if _, err := inst.SecretOrDefault(); err == nil {
		t.Fatal("missing secret_file should error, not fall back to an unauthenticated request")
	}

	blank := filepath.Join(dir, "blank")
	if err := os.WriteFile(blank, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inst.SecretFile = blank
	if _, err := inst.SecretOrDefault(); err == nil {
		t.Fatal("empty secret_file should error")
	}
}

func TestMihomoTargetsString(t *testing.T) {
	got := MihomoTargets(testInstances())
	for _, want := range []string{"1=ikuai (iKuai Gateway)", "2=surface (Surface mihomo)", "3=R2S Gateway"} {
		if !strings.Contains(got, want) {
			t.Errorf("MihomoTargets() = %q, missing %q", got, want)
		}
	}
	if MihomoTargets(nil) == "" {
		t.Error("MihomoTargets(nil) should still be readable")
	}
}

func TestLoadConfigMihomoAliasAndSecretFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	yaml := `
mihomo:
  enabled: true
  instances:
    - name: "iKuai Gateway"
      alias: "ikuai"
      api_base: "http://192.168.10.10:9090"
      secret_file: "/etc/mihomo/api-secret"
      selector: "Proxy"
    - api_base: "http://127.0.0.1:9090"
`
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.Mihomo.Instances) != 2 {
		t.Fatalf("instances = %d, want 2", len(cfg.Mihomo.Instances))
	}
	first := cfg.Mihomo.Instances[0]
	if first.Alias != "ikuai" || first.SecretFile != "/etc/mihomo/api-secret" {
		t.Errorf("first instance = %#v", first)
	}
	if got := cfg.Mihomo.Instances[1].Label(); got != "mihomo" {
		t.Errorf("nameless instance label = %q, want mihomo", got)
	}
}
