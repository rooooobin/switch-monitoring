package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"switch-monitor/internal/adapter"
	"switch-monitor/internal/config"
)

// fakeMihomo is a minimal external-controller: GET /proxies plus PUT /proxies/{group}.
type fakeMihomo struct {
	mu       sync.Mutex
	group    string
	now      string
	all      []string
	secret   string
	srv      *httptest.Server
	puts     []string // outbounds received, in order
	failPut  bool
	noGroup  bool
	listFail bool
}

func newFakeMihomo(t *testing.T, now string, all ...string) *fakeMihomo {
	t.Helper()
	f := &fakeMihomo{group: "Proxy", now: now, all: all}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.secret != "" && r.Header.Get("Authorization") != "Bearer "+f.secret {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Unauthorized"}`))
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/proxies":
			if f.listFail {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			proxies := map[string]adapter.ProxyEntry{
				"auto": {Type: "URLTest", Now: f.now, All: f.all},
			}
			if !f.noGroup {
				proxies[f.group] = adapter.ProxyEntry{Type: "Selector", Now: f.now, All: f.all}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"proxies": proxies})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/proxies/"):
			if f.failPut {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"message":"boom"}`))
				return
			}
			var body struct {
				Name string `json:"name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			f.puts = append(f.puts, body.Name)
			f.now = body.Name
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeMihomo) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.puts)
}

func scopedTestInstances(a, b *fakeMihomo) []config.MihomoInstance {
	return []config.MihomoInstance{
		{Name: "iKuai Gateway", Alias: "ikuai", APIBase: a.srv.URL, Selector: "Proxy"},
		{Name: "Surface mihomo", Alias: "surface", APIBase: b.srv.URL, Selector: "Proxy"},
	}
}

// The core requirement: switching one proxy device must leave the others alone.
func TestSwitchMihomoInstancesScopedToOneInstance(t *testing.T) {
	ikuai := newFakeMihomo(t, "hk-hy2", "hk-hy2", "kr1-trojan", "us6")
	surface := newFakeMihomo(t, "hk-hy2", "hk-hy2", "kr1-trojan", "us6")
	instances := scopedTestInstances(ikuai, surface)

	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "kr1-trojan")

	if len(results) != 1 {
		t.Fatalf("results = %d, want only the targeted instance", len(results))
	}
	if results[0].Err != nil {
		t.Fatalf("unexpected error: %v", results[0].Err)
	}
	if !results[0].Changed || results[0].Previous != "hk-hy2" || results[0].Outbound != "kr1-trojan" {
		t.Errorf("unexpected result: %#v", results[0])
	}
	if got := ikuai.putCount(); got != 1 {
		t.Errorf("ikuai PUT count = %d, want 1", got)
	}
	if got := surface.putCount(); got != 0 {
		t.Fatalf("surface PUT count = %d, want 0 — scoped switch touched another device", got)
	}
	if surface.now != "hk-hy2" {
		t.Errorf("surface selection changed to %q", surface.now)
	}
}

func TestSwitchMihomoInstancesAllTargets(t *testing.T) {
	ikuai := newFakeMihomo(t, "hk-hy2", "hk-hy2", "us6")
	surface := newFakeMihomo(t, "hk-hy2", "hk-hy2", "us6")
	instances := scopedTestInstances(ikuai, surface)

	results := SwitchMihomoInstances(context.Background(), instances, []int{0, 1}, "us6")
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
	for _, res := range results {
		if res.Err != nil || !res.Changed {
			t.Errorf("instance %s: %#v", res.Label, res)
		}
	}
	if ikuai.putCount() != 1 || surface.putCount() != 1 {
		t.Errorf("PUT counts = %d/%d, want 1/1", ikuai.putCount(), surface.putCount())
	}
}

// A node that exists on one device but not the other must fail per instance
// instead of reporting a blanket success.
func TestSwitchMihomoInstancesMissingOutboundIsPerInstance(t *testing.T) {
	ikuai := newFakeMihomo(t, "hk-hy2", "hk-hy2", "us6")
	surface := newFakeMihomo(t, "hk-hy2", "hk-hy2") // no us6 on this device
	instances := scopedTestInstances(ikuai, surface)

	results := SwitchMihomoInstances(context.Background(), instances, []int{0, 1}, "us6")
	if results[0].Err != nil || !results[0].Changed {
		t.Errorf("ikuai should switch: %#v", results[0])
	}
	if results[1].Err == nil {
		t.Fatal("surface should report the missing outbound")
	}
	if !strings.Contains(results[1].Err.Error(), "available:") || !strings.Contains(results[1].Err.Error(), "hk-hy2") {
		t.Errorf("error should list the outbounds it does have: %v", results[1].Err)
	}
	if surface.putCount() != 0 {
		t.Errorf("surface PUT count = %d, want 0", surface.putCount())
	}
}

func TestSwitchMihomoInstancesAlreadySelected(t *testing.T) {
	ikuai := newFakeMihomo(t, "us6", "hk-hy2", "us6")
	instances := scopedTestInstances(ikuai, newFakeMihomo(t, "us6", "hk-hy2", "us6"))

	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "us6")
	if results[0].Err != nil {
		t.Fatalf("unexpected error: %v", results[0].Err)
	}
	if results[0].Changed {
		t.Error("Changed should be false when the group already points at the outbound")
	}
	if ikuai.putCount() != 0 {
		t.Errorf("PUT count = %d, want 0 for an already-selected outbound", ikuai.putCount())
	}
}

func TestSwitchMihomoInstancesCaseInsensitiveOutbound(t *testing.T) {
	ikuai := newFakeMihomo(t, "hk-hy2", "hk-hy2", "US6")
	instances := scopedTestInstances(ikuai, newFakeMihomo(t, "hk-hy2", "hk-hy2", "US6"))

	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "us6")
	if results[0].Err != nil {
		t.Fatalf("unexpected error: %v", results[0].Err)
	}
	// The controller's own spelling is applied and reported.
	if results[0].Outbound != "US6" {
		t.Errorf("outbound = %q, want the group's spelling US6", results[0].Outbound)
	}
}

func TestSwitchMihomoInstancesGroupErrors(t *testing.T) {
	missing := newFakeMihomo(t, "x", "y")
	missing.noGroup = true
	instances := []config.MihomoInstance{{Name: "a", APIBase: missing.srv.URL, Selector: "Proxy"}}
	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "y")
	if results[0].Err == nil || !strings.Contains(results[0].Err.Error(), `no proxy group "Proxy"`) {
		t.Errorf("err = %v, want a missing-group error", results[0].Err)
	}

	listDown := newFakeMihomo(t, "x", "y")
	listDown.listFail = true
	results = SwitchMihomoInstances(context.Background(), []config.MihomoInstance{{Name: "b", APIBase: listDown.srv.URL, Selector: "Proxy"}}, []int{0}, "y")
	if results[0].Err == nil {
		t.Error("a failing GET /proxies should surface as an error")
	}
	if listDown.putCount() != 0 {
		t.Error("no PUT should be attempted when validation failed")
	}
}

func TestSwitchMihomoInstancesSecret(t *testing.T) {
	auth := newFakeMihomo(t, "hk-hy2", "hk-hy2", "us6")
	auth.secret = "s3cret"
	instances := []config.MihomoInstance{{Name: "auth", APIBase: auth.srv.URL, Secret: "s3cret", Selector: "Proxy"}}
	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "us6")
	if results[0].Err != nil {
		t.Fatalf("authenticated switch failed: %v", results[0].Err)
	}

	// A wrong secret must be reported, not silently ignored.
	bad := []config.MihomoInstance{{Name: "auth", APIBase: auth.srv.URL, Secret: "wrong", Selector: "Proxy"}}
	results = SwitchMihomoInstances(context.Background(), bad, []int{0}, "us6")
	if results[0].Err == nil {
		t.Fatal("a 401 should surface as an error")
	}
}

func TestSwitchMihomoInstancesSecretFile(t *testing.T) {
	f := newFakeMihomo(t, "hk-hy2", "hk-hy2", "us6")
	f.secret = "from-file"
	path := t.TempDir() + "/api-secret"
	if err := os.WriteFile(path, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	instances := []config.MihomoInstance{{Name: "file", APIBase: f.srv.URL, SecretFile: path, Selector: "Proxy"}}
	results := SwitchMihomoInstances(context.Background(), instances, []int{0}, "us6")
	if results[0].Err != nil {
		t.Fatalf("secret_file switch failed: %v", results[0].Err)
	}
}

func TestParseSetProxyArgs(t *testing.T) {
	instances := []config.MihomoInstance{
		{Name: "iKuai Gateway", Alias: "ikuai"},
		{Name: "Surface mihomo", Alias: "surface"},
	}

	cases := []struct {
		args         []string
		wantOutbound string
		wantTarget   string
	}{
		{[]string{"hk-hy2"}, "hk-hy2", ""},
		{[]string{"hk-hy2", "ikuai"}, "hk-hy2", "ikuai"},
		{[]string{"hk-hy2", "SURFACE"}, "hk-hy2", "SURFACE"},
		{[]string{"hk-hy2", "2"}, "hk-hy2", "2"},
		{[]string{"hk-hy2", "all"}, "hk-hy2", "all"},
		// A node name containing spaces stays whole when the last token is not
		// a target.
		{[]string{"Hong", "Kong", "01"}, "Hong Kong 01", ""},
		{[]string{"Hong", "Kong", "01", "ikuai"}, "Hong Kong 01", "ikuai"},
	}
	for _, tc := range cases {
		outbound, target, err := ParseSetProxyArgs(instances, tc.args)
		if err != nil {
			t.Errorf("ParseSetProxyArgs(%v) error: %v", tc.args, err)
			continue
		}
		if outbound != tc.wantOutbound || target != tc.wantTarget {
			t.Errorf("ParseSetProxyArgs(%v) = (%q, %q), want (%q, %q)", tc.args, outbound, target, tc.wantOutbound, tc.wantTarget)
		}
	}

	if _, _, err := ParseSetProxyArgs(instances, nil); err == nil {
		t.Error("empty args should error")
	}
}

func TestSplitTrailingTarget(t *testing.T) {
	instances := []config.MihomoInstance{{Name: "iKuai Gateway", Alias: "ikuai"}}
	if v, target := SplitTrailingTarget(instances, []string{"Hong", "Kong"}); v != "Hong Kong" || target != "" {
		t.Errorf("got (%q, %q)", v, target)
	}
	if v, target := SplitTrailingTarget(instances, []string{"hk", "ikuai"}); v != "hk" || target != "ikuai" {
		t.Errorf("got (%q, %q)", v, target)
	}
}

func TestIsMihomoCommand(t *testing.T) {
	for _, text := range []string{"/list_proxy", "/set_proxy hk", "/delay_proxy hk ikuai", "/set_proxy"} {
		if !isMihomoCommand(text) {
			t.Errorf("%q should be a mihomo command", text)
		}
	}
	for _, text := range []string{"/list_proxyx", "/check", "/set_proxyfoo", "", "  "} {
		if isMihomoCommand(text) {
			t.Errorf("%q should not be a mihomo command", text)
		}
	}
}

func TestFormatSwitchResultsHTML(t *testing.T) {
	results := []MihomoSwitchResult{
		{Label: "ikuai", Group: "Proxy", Outbound: "us6", Changed: true},
		{Label: "surface", Group: "Proxy", Outbound: "us6", Changed: false},
		{Label: "r2s", Group: "Proxy", Outbound: "us6", Err: errString("boom <bad>")},
	}
	got := formatSwitchResultsHTML(results)
	for _, want := range []string{"✅ <b>ikuai</b>", "↩️ <b>surface</b>", "❌ <b>r2s</b>", "boom &lt;bad&gt;"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestLooksLikeTarget(t *testing.T) {
	instances := []config.MihomoInstance{
		{Name: "iKuai Gateway", Alias: "ikuai"},
		{Name: "Surface mihomo", Alias: "surface"},
		{Name: "R2S Gateway", Alias: "r2s"},
	}
	yes := []string{"all", "ALL", "1", "3", "9", "ikaui", "surfce", "r2ss"}
	for _, tok := range yes {
		if !LooksLikeTarget(instances, tok) {
			t.Errorf("%q should look like a target", tok)
		}
	}
	// Proxy names must never look like targets, or a legitimate switch would be
	// rejected with a confusing "unknown target".
	no := []string{"hk-hy2", "us6", "kr2", "auto", "HK", "01", ""}
	for _, tok := range no {
		if LooksLikeTarget(instances, tok) {
			t.Errorf("%q should not look like a target", tok)
		}
	}
}
