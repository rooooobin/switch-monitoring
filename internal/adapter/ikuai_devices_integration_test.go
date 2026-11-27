//go:build integration

package adapter

import (
	"os"
	"strings"
	"testing"
	"time"
)

// liveIkuaiEnv returns the router credentials from the environment.
func liveIkuaiEnv(t *testing.T) (string, string, string) {
	t.Helper()
	url := os.Getenv("IKUAI_URL")
	user := os.Getenv("IKUAI_USER")
	pass := os.Getenv("IKUAI_PASS")
	if url == "" || user == "" || pass == "" {
		t.Skip("set IKUAI_URL, IKUAI_USER, IKUAI_PASS to run live test")
	}
	return url, user, pass
}

func liveIkuaiClient(t *testing.T) *IkuaiClient {
	t.Helper()
	url, user, pass := liveIkuaiEnv(t)
	c, err := NewIkuaiClient(url, user, pass)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Login(); err != nil {
		t.Fatalf("Login: %v", err)
	}
	return c
}

// fakeMAC is a locally-administered address that cannot belong to a real
// device, so round-trip tests never touch an actual terminal.
const fakeMAC = "02:53:4d:00:00:01"
const fakeMAC2 = "02:53:4d:00:00:02"

// cleanupMacACL removes every acl_mac rule covering the given MACs.
//
// NOTE (verified on 4.0.313): adding an acl_mac rule makes the router create a
// matching 终端名称管理 (mac_comment) entry named after the rule's termname.
// Deleting the rule does NOT remove that entry, so callers clean both up.
func cleanupMacACL(t *testing.T, c *IkuaiClient, macs ...string) {
	t.Helper()
	acl, err := c.ListMacACL()
	if err != nil {
		return
	}
	var ids []int
	for _, r := range acl.Rules {
		for _, m := range r.MACs {
			for _, want := range macs {
				if m == want {
					ids = append(ids, r.ID)
				}
			}
		}
	}
	if len(ids) > 0 {
		_ = c.DeleteMacACL(ids...)
	}
	cleanupMacNames(t, c, macs...)
}

// cleanupMacNames removes 终端名称管理 entries for the given MACs.
func cleanupMacNames(t *testing.T, c *IkuaiClient, macs ...string) {
	t.Helper()
	names, err := c.ListMacNames()
	if err != nil {
		return
	}
	for _, n := range names {
		for _, want := range macs {
			if n.MAC == want {
				_ = c.DeleteMacName(n.ID)
			}
		}
	}
}

// Run against a live iKuai router (read-only):
//
//	IKUAI_URL=https://192.168.2.1 IKUAI_USER=admin IKUAI_PASS=secret \
//	  go test -tags=integration -v ./internal/adapter -run TestLiveIkuaiDevices
func TestLiveIkuaiDevicesReadOnly(t *testing.T) {
	c := liveIkuaiClient(t)
	loc, _ := time.LoadLocation("Asia/Shanghai")

	devs, err := c.ListLanDevices(loc)
	if err != nil {
		t.Fatalf("ListLanDevices: %v", err)
	}
	if len(devs) == 0 {
		t.Fatal("expected at least one LAN device")
	}
	for _, d := range devs {
		if d.MAC != NormalizeMAC(d.MAC) || len(d.MAC) != 17 {
			t.Fatalf("mac not normalised: %q", d.MAC)
		}
	}
	t.Logf("devices=%d first=%s ip=%s today=%v rate↓=%d rate↑=%d online=%v",
		len(devs), devs[0].DisplayName(), devs[0].IP, devs[0].TodayTotal, devs[0].RateDown, devs[0].RateUp, devs[0].OnlineSince)

	leases, err := c.ListDHCPLeases()
	if err != nil {
		t.Fatalf("ListDHCPLeases: %v", err)
	}
	t.Logf("dhcp leases=%d", len(leases))

	names, err := c.ListMacNames()
	if err != nil {
		t.Fatalf("ListMacNames: %v", err)
	}
	t.Logf("terminal names=%d", len(names))

	acl, err := c.ListMacACL()
	if err != nil {
		t.Fatalf("ListMacACL: %v", err)
	}
	t.Logf("acl_mac rules=%d mode=%s", len(acl.Rules), acl.Mode)
	for _, r := range acl.Rules {
		if len(r.MACs) == 0 {
			t.Fatalf("rule %d has no MACs: %+v", r.ID, r)
		}
		for _, m := range r.MACs {
			if m != NormalizeMAC(m) {
				t.Fatalf("rule mac not normalised: %q", m)
			}
		}
	}
}

// TestLiveIkuaiMacACLRoundTrip walks acl_mac add → read back → edit comment →
// disable → enable → delete with a fake MAC. Cleanup removes leftovers.
//
//	IKUAI_URL=... IKUAI_USER=... IKUAI_PASS=... \
//	  go test -tags=integration -v ./internal/adapter -run TestLiveIkuaiMacACL
func TestLiveIkuaiMacACLRoundTrip(t *testing.T) {
	c := liveIkuaiClient(t)
	cleanupMacACL(t, c, fakeMAC)
	t.Cleanup(func() { cleanupMacACL(t, c, fakeMAC) })

	until := time.Now().UTC().Add(2 * time.Minute).Truncate(time.Minute)
	id, err := c.AddMacACL(OwnRuleTagname(fakeMAC), "sm集成测试", fakeMAC, OwnRuleComment(until))
	if err != nil {
		t.Fatalf("AddMacACL: %v", err)
	}
	if id == 0 {
		t.Fatal("AddMacACL returned id 0")
	}

	find := func() *MacACLRule {
		acl, err := c.ListMacACL()
		if err != nil {
			t.Fatalf("ListMacACL: %v", err)
		}
		for i := range acl.Rules {
			if acl.Rules[i].ID == id {
				return &acl.Rules[i]
			}
		}
		return nil
	}
	r := find()
	if r == nil || !r.Enabled || !r.IsOwnRule() || !containsMACLive(r.MACs, fakeMAC) {
		t.Fatalf("rule after add = %+v", r)
	}
	got, ok := r.OwnRuleUntil()
	if !ok || !got.Equal(until) {
		t.Fatalf("until = %v (%s)", got, r.Comment)
	}
	if r.TagName != OwnRuleTagname(fakeMAC) || r.TermName != "sm集成测试" {
		t.Fatalf("names = %q / %q", r.TagName, r.TermName)
	}

	// Edit → permanent marker.
	if err := c.UpdateMacACL(id, OwnRuleComment(time.Time{}), nil); err != nil {
		t.Fatalf("UpdateMacACL: %v", err)
	}
	if r = find(); r == nil || r.Comment != OwnRuleMarker || !r.Enabled || r.TagName != OwnRuleTagname(fakeMAC) {
		t.Fatalf("rule after edit = %+v", r)
	}
	// The time plan must survive the edit untouched.
	if r.Raw["time"] == nil {
		t.Fatal("time plan lost on edit")
	}

	// Disable via edit(enabled=no), enable via up.
	off := false
	if err := c.UpdateMacACL(id, OwnRuleComment(time.Time{}), &off); err != nil {
		t.Fatalf("UpdateMacACL disabled: %v", err)
	}
	if r = find(); r == nil || r.Enabled {
		t.Fatalf("rule should be disabled: %+v", r)
	}
	if err := c.SetMacACLEnabled([]int{id}, true); err != nil {
		t.Fatalf("SetMacACLEnabled: %v", err)
	}
	if r = find(); r == nil || !r.Enabled {
		t.Fatalf("rule should be enabled: %+v", r)
	}

	// Delete; deleting again is a no-op on the router.
	if err := c.DeleteMacACL(id); err != nil {
		t.Fatalf("DeleteMacACL: %v", err)
	}
	if r = find(); r != nil {
		t.Fatalf("rule should be gone: %+v", r)
	}
	if err := c.DeleteMacACL(id); err != nil {
		t.Fatalf("DeleteMacACL (already gone) should succeed: %v", err)
	}
}

// TestLiveIkuaiMacNameRoundTrip walks mac_comment add → edit → delete.
//
//	IKUAI_URL=... IKUAI_USER=... IKUAI_PASS=... \
//	  go test -tags=integration -v ./internal/adapter -run TestLiveIkuaiMacName
func TestLiveIkuaiMacNameRoundTrip(t *testing.T) {
	c := liveIkuaiClient(t)
	cleanupMacNames(t, c, fakeMAC2)
	t.Cleanup(func() { cleanupMacNames(t, c, fakeMAC2) })

	id, err := c.SetMacName(fakeMAC2, "sm测试设备")
	if err != nil {
		t.Fatalf("SetMacName add: %v", err)
	}
	if id == 0 {
		t.Fatal("SetMacName returned id 0")
	}
	// Rename: must reuse the id and keep the stored comment intact.
	id2, err := c.SetMacName(fakeMAC2, "sm改名")
	if err != nil {
		t.Fatalf("SetMacName edit: %v", err)
	}
	if id2 != id {
		t.Fatalf("edit returned id %d, want %d", id2, id)
	}
	names, err := c.ListMacNames()
	if err != nil {
		t.Fatal(err)
	}
	var found *MacName
	for i := range names {
		if names[i].MAC == fakeMAC2 {
			found = &names[i]
		}
	}
	if found == nil || found.Name != "sm改名" {
		t.Fatalf("entry after rename = %+v", found)
	}
	if found.Comment != "" {
		t.Fatalf("comment should be untouched (empty): %q", found.Comment)
	}
	if strings.Contains(found.Name, "%") {
		t.Fatalf("name must not be stored percent-encoded when no escaping is needed: %q", found.Name)
	}
	if err := c.DeleteMacName(id); err != nil {
		t.Fatalf("DeleteMacName: %v", err)
	}
	names, _ = c.ListMacNames()
	for _, n := range names {
		if n.MAC == fakeMAC2 {
			t.Fatalf("entry should be deleted: %+v", n)
		}
	}
}

func containsMACLive(macs []string, mac string) bool {
	for _, m := range macs {
		if m == mac {
			return true
		}
	}
	return false
}

// DisplayName is a tiny helper for logging in the read-only test.
func (d LanDevice) DisplayName() string {
	if d.TermName != "" {
		return d.TermName
	}
	return d.Hostname
}
