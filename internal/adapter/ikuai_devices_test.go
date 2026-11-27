package adapter

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIkuai is a minimal in-memory /Action/call server for the device APIs.
// It records every call request so tests can assert on param shapes.
type fakeIkuai struct {
	mu      sync.Mutex
	srv     *httptest.Server
	calls   []map[string]interface{}
	aclMode int
	aclRows []map[string]interface{}
	macRows []map[string]interface{}
	nextID  int
	// failWith makes the next matching call return this error envelope.
	failWith map[string]map[string]interface{}
}

func newFakeIkuai(t *testing.T) *fakeIkuai {
	f := &fakeIkuai{nextID: 100, failWith: map[string]map[string]interface{}{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

// loadTestdata reads an anonymised capture from testdata/ikuai/<name>_show.json.
// It panics on a missing file, so a broken fixture fails the test loudly.
func loadTestdata(name string) []map[string]interface{} {
	b, err := os.ReadFile("testdata/ikuai/" + name + "_show.json")
	if err != nil {
		panic(err)
	}
	var env struct {
		Results struct {
			Data []map[string]interface{} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		panic(err)
	}
	return env.Results.Data
}

// sameJSONID compares a decoded (float64) id with a param id of any numeric
// or string numeric type, the way the router matches "id" in edit/del.
func sameJSONID(a, b interface{}) bool {
	toF := func(v interface{}) (float64, bool) {
		switch x := v.(type) {
		case float64:
			return x, true
		case int:
			return float64(x), true
		case json.Number:
			f, err := x.Float64()
			return f, err == nil
		case string:
			var f float64
			err := json.Unmarshal([]byte(x), &f)
			return f, err == nil
		}
		return 0, false
	}
	x, ok1 := toF(a)
	y, ok2 := toF(b)
	return ok1 && ok2 && x == y
}

func cloneRows(rows []map[string]interface{}) []map[string]interface{} {
	b, _ := json.Marshal(rows)
	var out []map[string]interface{}
	_ = json.Unmarshal(b, &out)
	return out
}

func (f *fakeIkuai) handle(w http.ResponseWriter, r *http.Request) {
	var req struct {
		FuncName string                 `json:"func_name"`
		Action   string                 `json:"action"`
		Param    map[string]interface{} `json:"param"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	if r.URL.Path == "/Action/login" {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"Result": 10000, "code": 0, "message": "成功"})
		return
	}
	f.mu.Lock()
	f.calls = append(f.calls, map[string]interface{}{"func_name": req.FuncName, "action": req.Action, "param": req.Param})
	f.mu.Unlock()

	key := req.FuncName + ":" + req.Action
	if env, ok := f.failWith[key]; ok {
		delete(f.failWith, key)
		_ = json.NewEncoder(w).Encode(env)
		return
	}
	switch key {
	case "monitor_lanip:show":
		rows := loadTestdata("monitor_lanip")
		limit, _ := req.Param["limit"].(string)
		rows = applyLimit(rows, limit)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "message": "Success", "results": map[string]interface{}{"data": rows, "total": len(rows)}})
	case "dhcp_lease:show":
		rows := loadTestdata("dhcp_lease")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"data": rows, "total": len(rows)}})
	case "mac_comment:show":
		f.mu.Lock()
		rows := cloneRows(f.macRows)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"data": rows, "total": len(rows)}})
	case "mac_comment:add", "mac_comment:edit":
		f.mu.Lock()
		row := map[string]interface{}{}
		for k, v := range req.Param {
			row[k] = v
		}
		if req.Action == "add" {
			f.nextID++
			row["id"] = f.nextID
			// iKuai's add is idempotent on MAC: an existing MAC returns its rowid.
			found := false
			for _, ex := range f.macRows {
				if ex["mac"] == row["mac"] {
					row["id"] = ex["id"]
					found = true
				}
			}
			if !found {
				f.macRows = append(f.macRows, row)
			}
		} else {
			for i, ex := range f.macRows {
				if sameJSONID(ex["id"], row["id"]) {
					f.macRows[i] = row
				}
			}
		}
		id := row["id"]
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "message": "Success", "rowid": id})
	case "mac_comment:del":
		f.mu.Lock()
		var kept []map[string]interface{}
		for _, ex := range f.macRows {
			if !sameJSONID(ex["id"], req.Param["id"]) {
				kept = append(kept, ex)
			}
		}
		f.macRows = kept
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
	case "acl_mac:show":
		if req.Param["TYPE"] == "acl_mac" {
			f.mu.Lock()
			mode := f.aclMode
			f.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"acl_mac": mode}})
			return
		}
		f.mu.Lock()
		rows := cloneRows(f.aclRows)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"data": rows, "total": len(rows)}})
	case "acl_mac:add":
		f.mu.Lock()
		f.nextID++
		row := map[string]interface{}{}
		for k, v := range req.Param {
			row[k] = v
		}
		row["id"] = f.nextID
		f.aclRows = append(f.aclRows, row)
		id := f.nextID
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "message": "Success", "rowid": id})
	case "acl_mac:edit":
		f.mu.Lock()
		for i, ex := range f.aclRows {
			if sameJSONID(ex["id"], req.Param["id"]) {
				row := map[string]interface{}{}
				for k, v := range req.Param {
					row[k] = v
				}
				f.aclRows[i] = row
			}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
	case "acl_mac:up", "acl_mac:down":
		state := "no"
		if req.Action == "up" {
			state = "yes"
		}
		ids := strings.Split(req.Param["id"].(string), ",")
		f.mu.Lock()
		for i, ex := range f.aclRows {
			for _, id := range ids {
				if sameJSONID(ex["id"], id) {
					f.aclRows[i]["enabled"] = state
				}
			}
		}
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
	case "acl_mac:del":
		ids := strings.Split(req.Param["id"].(string), ",")
		f.mu.Lock()
		var kept []map[string]interface{}
		for _, ex := range f.aclRows {
			drop := false
			for _, id := range ids {
				if sameJSONID(ex["id"], id) {
					drop = true
				}
			}
			if !drop {
				kept = append(kept, ex)
			}
		}
		f.aclRows = kept
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
	default:
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 3001, "message": "invalid action"})
	}
}

func fakeIkuaiAtoi(s string) int {
	var n int
	_ = json.Unmarshal([]byte(s), &n)
	return n
}

func applyLimit(rows []map[string]interface{}, limit string) []map[string]interface{} {
	parts := strings.Split(limit, ",")
	if len(parts) != 2 {
		return rows
	}
	off, size := fakeIkuaiAtoi(parts[0]), fakeIkuaiAtoi(parts[1])
	if off >= len(rows) {
		return nil
	}
	end := off + size
	if end > len(rows) {
		end = len(rows)
	}
	return rows[off:end]
}

func (f *fakeIkuai) callsFor(fn, action string) []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]interface{}
	for _, c := range f.calls {
		if c["func_name"] == fn && c["action"] == action {
			out = append(out, c["param"].(map[string]interface{}))
		}
	}
	return out
}

func (f *fakeIkuai) client(t *testing.T) *IkuaiClient {
	c := newTestIkuaiClient(t, f.srv)
	// The fake already answers /Action/call; stub login by calling it.
	if err := c.Login(); err != nil {
		t.Fatalf("login: %v", err)
	}
	return c
}

// ─── tests ───────────────────────────────────────────────────────────────────

func TestListLanDevices_ParsesRealShape(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	sh, _ := time.LoadLocation("Asia/Shanghai")
	devs, err := c.ListLanDevices(sh)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 19 {
		t.Fatalf("got %d devices, want 19", len(devs))
	}
	byMAC := map[string]LanDevice{}
	for _, d := range devs {
		byMAC[d.MAC] = d
	}
	// First row of the fixture: iot-device with a 终端名称管理 name.
	d := byMAC["14:7a:c4:3c:26:e5"]
	if d.IP != "192.168.27.48" || d.TermName != "洗衣机" || d.Hostname != "iot-device-1" {
		t.Fatalf("unexpected device: %+v", d)
	}
	if d.TodayTotal == nil || *d.TodayTotal != 4081718 {
		t.Fatalf("today_total = %v", d.TodayTotal)
	}
	if d.OnlineSince == nil || d.OnlineSince.Format(time.RFC3339) != "2026-10-16T22:50:30+08:00" {
		t.Fatalf("online_since = %v", d.OnlineSince)
	}
	// Surface row has upload/download rates and a static lease.
	s := byMAC["98:cb:db:12:3f:ad"]
	if s.RateUp <= 0 || s.RateDown <= 0 {
		t.Fatalf("rates not parsed: %+v", s)
	}
	if s.TotalUp <= 0 || s.TotalDown <= 0 {
		t.Fatalf("totals not parsed: %+v", s)
	}
	if s.ConnectType != "" || s.UplinkDev == "" {
		t.Fatalf("connection fields not parsed: %+v", s)
	}
	// MAC normalisation: fixture MACs are already lowercase colon form.
	for _, d := range devs {
		if d.MAC != NormalizeMAC(d.MAC) || len(d.MAC) != 17 {
			t.Fatalf("mac not normalised: %q", d.MAC)
		}
	}
}

func TestListLanDevices_StringNumbersAndUptimeForms(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"result": 30000,
			"data": map[string]interface{}{
				"data": []map[string]interface{}{
					// v3 style: numbers as strings, uptime as datetime, no timestamp
					{"mac": "AA-BB-CC-DD-EE-FF", "ip_addr": "10.0.0.2", "upload": "12", "download": "34", "total_up": "1000", "total_down": "2000", "today_total": "3000", "uptime": "2026-01-02 03:04:05", "connect_num": "7"},
					// uptime as seconds-online (small number), MAC in 12-hex form
					{"mac": "22334455aabb", "ip_addr": "10.0.0.3", "uptime": "900", "total_up": 5},
					// no MAC -> skipped
					{"ip_addr": "10.0.0.4"},
					// same MAC as first row on another IP -> ExtraIPs
					{"mac": "aa:bb:cc:dd:ee:ff", "ip_addr": "10.0.0.9"},
					// uptime as epoch > 1e9 in uptime field only
					{"mac": "11:22:33:44:55:66", "ip_addr": "10.0.0.5", "uptime": "1792162230"},
				},
			},
		})
	}))
	defer srv.Close()
	c := newTestIkuaiClient(t, srv)
	loc, _ := time.LoadLocation("Asia/Shanghai")
	devs, err := c.ListLanDevices(loc)
	if err != nil {
		t.Fatal(err)
	}
	if len(devs) != 3 {
		t.Fatalf("got %d devices: %+v", len(devs), devs)
	}
	a := devs[0]
	if a.MAC != "aa:bb:cc:dd:ee:ff" || a.RateUp != 12 || a.RateDown != 34 || a.ConnectNum != 7 {
		t.Fatalf("string numbers not parsed: %+v", a)
	}
	if a.TodayTotal == nil || *a.TodayTotal != 3000 {
		t.Fatalf("today_total (string) = %v", a.TodayTotal)
	}
	if a.OnlineSince == nil || a.OnlineSince.Format("2006-01-02 15:04:05") != "2026-01-02 03:04:05" {
		t.Fatalf("datetime uptime not parsed: %v", a.OnlineSince)
	}
	if len(a.ExtraIPs) != 1 || a.ExtraIPs[0] != "10.0.0.9" {
		t.Fatalf("extra IPs = %v", a.ExtraIPs)
	}
	b := devs[1]
	if b.MAC != "22:33:44:55:aa:bb" || b.OnlineSecs == nil || *b.OnlineSecs != 900 || b.OnlineSince != nil {
		t.Fatalf("seconds uptime / 12-hex MAC not parsed: %+v", b)
	}
	if b.TodayTotal != nil {
		t.Fatalf("today_total should be nil when absent, got %v", *b.TodayTotal)
	}
	e := devs[2]
	if e.OnlineSince == nil || e.OnlineSince.Unix() != 1792162230 {
		t.Fatalf("epoch uptime not parsed: %v", e.OnlineSince)
	}
}

func TestListLanDevices_MissingTodayTotalFallsBackToNil(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"data": []map[string]interface{}{
			{"mac": "aa:bb:cc:dd:ee:ff", "ip_addr": "10.0.0.2", "total_up": 1, "total_down": 2},
		}}})
	}))
	defer srv.Close()
	c := newTestIkuaiClient(t, srv)
	devs, err := c.ListLanDevices(time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if devs[0].TodayTotal != nil {
		t.Fatalf("TodayTotal should be nil when the router omits it")
	}
}

func TestSessionExpired_MappedToSentinel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 1008, "message": "会话已过期"})
	}))
	defer srv.Close()
	c := newTestIkuaiClient(t, srv)
	_, err := c.ListMacACL()
	if !errorsIs(err, ErrIkuaiSessionExpired) {
		t.Fatalf("expected ErrIkuaiSessionExpired, got %v", err)
	}
}

func errorsIs(err, target error) bool {
	return err != nil && strings.Contains(err.Error(), target.Error())
}

func TestNormalizeMACAndRandom(t *testing.T) {
	cases := map[string]string{
		"AA:BB:CC:DD:EE:FF": "aa:bb:cc:dd:ee:ff",
		"aa-bb-cc-dd-ee-ff": "aa:bb:cc:dd:ee:ff",
		"aabb.ccdd.eeff":    "aa:bb:cc:dd:ee:ff",
		"AABBCCDDEEFF":      "aa:bb:cc:dd:ee:ff",
		" aabbccddeeff ":    "aa:bb:cc:dd:ee:ff",
		"xyz":               "",
		"aa:bb:cc:dd:ee":    "",
		"":                  "",
	}
	for in, want := range cases {
		if got := NormalizeMAC(in); got != want {
			t.Errorf("NormalizeMAC(%q) = %q, want %q", in, got, want)
		}
	}
	if !IsRandomMAC("d2:f3:f1:68:e6:b4") {
		t.Error("d2:... has the local bit set and should be random")
	}
	if IsRandomMAC("98:5f:d3:4b:2a:91") {
		t.Error("98:... is a universal MAC")
	}
	if MAC12("AA:BB:CC:DD:EE:FF") != "aabbccddeeff" {
		t.Errorf("MAC12 = %q", MAC12("AA:BB:CC:DD:EE:FF"))
	}
}

func TestListDHCPLeasesAndMacNames(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	leases, err := c.ListDHCPLeases()
	if err != nil {
		t.Fatal(err)
	}
	if len(leases) != 26 {
		t.Fatalf("got %d leases", len(leases))
	}
	for _, l := range leases {
		if l.MAC == "" || l.IP == "" {
			t.Fatalf("bad lease: %+v", l)
		}
	}
	// The mac_comment fixture has 75 entries; feed it through the fake.
	f.mu.Lock()
	f.macRows = loadTestdata("mac_comment")
	f.mu.Unlock()
	names, err := c.ListMacNames()
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 75 {
		t.Fatalf("got %d names", len(names))
	}
	if names[1].Name == "" || names[1].ID == 0 {
		t.Fatalf("name row not decoded: %+v", names[1])
	}
}

func TestSetMacName_AddThenEditKeepingComment(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	mac := "02:53:4d:00:00:01"

	id, err := c.SetMacName(mac, "客厅电视")
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("add should return an id")
	}
	adds := f.callsFor("mac_comment", "add")
	if len(adds) != 1 {
		t.Fatalf("add calls = %d", len(adds))
	}
	if adds[0]["tagname"] != "客厅电视" || adds[0]["mac"] != mac || adds[0]["enabled"] != "yes" || adds[0]["comment"] != "" {
		t.Fatalf("add param = %#v", adds[0])
	}

	// Simulate the user adding a remark in iKuai, then rename again.
	f.mu.Lock()
	for i := range f.macRows {
		if f.macRows[i]["mac"] == mac {
			f.macRows[i]["comment"] = "LG%20OLED"
		}
	}
	f.mu.Unlock()
	id2, err := c.SetMacName(mac, "TV")
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id {
		t.Fatalf("edit should reuse id %d, got %d", id, id2)
	}
	edits := f.callsFor("mac_comment", "edit")
	if len(edits) != 1 {
		t.Fatalf("edit calls = %d", len(edits))
	}
	if !sameJSONID(edits[0]["id"], id) || edits[0]["tagname"] != "TV" {
		t.Fatalf("edit param = %#v", edits[0])
	}
	// The stored comment must be decoded then re-encoded once, not twice.
	if edits[0]["comment"] != "LG%20OLED" {
		t.Fatalf("comment should round-trip to LG%%20OLED, got %#v", edits[0]["comment"])
	}
	// Name with a space is encoded once.
	if _, err := c.SetMacName(mac, "my tv"); err != nil {
		t.Fatal(err)
	}
	if last := f.callsFor("mac_comment", "edit"); last[len(last)-1]["tagname"] != "my%20tv" {
		t.Fatalf("space not encoded: %#v", last[len(last)-1]["tagname"])
	}
	// Encoded length over 15 is rejected before any call.
	if _, err := c.SetMacName(mac, "abcdefghijklmnop"); err == nil {
		t.Fatal("expected length error")
	}
}

func TestSetMacName_RejectsBadMAC(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	if _, err := c.SetMacName("nope", "x"); err == nil {
		t.Fatal("expected error")
	}
}

func TestDeleteMacName(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	f.mu.Lock()
	f.macRows = []map[string]interface{}{{"id": 7, "mac": "02:53:4d:00:00:01", "tagname": "x", "comment": ""}}
	f.mu.Unlock()
	if err := c.DeleteMacName(7); err != nil {
		t.Fatal(err)
	}
	dels := f.callsFor("mac_comment", "del")
	if len(dels) != 1 || dels[0]["id"] != "7" {
		t.Fatalf("del param = %#v", dels)
	}
}

func TestListMacACL_ModeAndRules(t *testing.T) {
	f := newFakeIkuai(t)
	f.mu.Lock()
	f.aclRows = loadTestdata("acl_mac")
	f.aclMode = 0
	f.mu.Unlock()
	c := f.client(t)
	acl, err := c.ListMacACL()
	if err != nil {
		t.Fatal(err)
	}
	if acl.Mode != MACACLBlacklist {
		t.Fatalf("mode = %v", acl.Mode)
	}
	if len(acl.Rules) != 9 {
		t.Fatalf("rules = %d", len(acl.Rules))
	}
	// Fixture rule 3 is enabled.
	var r3 *MacACLRule
	for i := range acl.Rules {
		if acl.Rules[i].ID == 3 {
			r3 = &acl.Rules[i]
		}
	}
	if r3 == nil || !r3.Enabled || len(r3.MACs) != 1 || r3.MACs[0] != NormalizeMAC(r3.MACs[0]) {
		t.Fatalf("rule 3 = %+v", r3)
	}
	if r3.IsOwnRule() {
		t.Fatal("manual rule must not be own rule")
	}
	// Switch to whitelist and re-read.
	f.mu.Lock()
	f.aclMode = 1
	f.mu.Unlock()
	acl, err = c.ListMacACL()
	if err != nil {
		t.Fatal(err)
	}
	if acl.Mode != MACACLWhitelist {
		t.Fatalf("mode = %v", acl.Mode)
	}
	if MACACLUnknown.String() != "unknown" || MACACLWhitelist.String() != "whitelist" || MACACLBlacklist.String() != "blacklist" {
		t.Fatal("mode string")
	}
}

func TestListMacACL_ModeReadFails_KeepsRules(t *testing.T) {
	// If the mode read (TYPE=acl_mac) fails, the rule list must still be
	// returned with Mode = unknown so the caller can decide how to proceed.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Action/login" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0})
			return
		}
		var req struct {
			Param map[string]interface{} `json:"param"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Param["TYPE"] == "acl_mac" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 5000, "message": "boom"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 0, "results": map[string]interface{}{"data": []map[string]interface{}{{"id": 1, "enabled": "yes", "mac": "aa:bb:cc:dd:ee:ff"}}, "total": 1}})
	}))
	defer srv.Close()
	c := newTestIkuaiClient(t, srv)
	acl, err := c.ListMacACL()
	if err != nil {
		t.Fatalf("mode read failure must not fail the list: %v", err)
	}
	if len(acl.Rules) != 1 || acl.Mode != MACACLUnknown {
		t.Fatalf("acl = %+v", acl)
	}

	// But a failing *rule list* read is a real error.
	srv2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 5000, "message": "boom"})
	}))
	defer srv2.Close()
	if _, err := newTestIkuaiClient(t, srv2).ListMacACL(); err == nil {
		t.Fatal("expected error when rule list read fails")
	}
}

func TestAddUpdateEnableDeleteMacACL(t *testing.T) {
	f := newFakeIkuai(t)
	c := f.client(t)
	mac := "02:53:4d:00:00:01"

	until := time.Date(2026, 11, 28, 13, 30, 0, 0, time.UTC)
	id, err := c.AddMacACL(OwnRuleTagname(mac), "测试设备", mac, OwnRuleComment(until))
	if err != nil {
		t.Fatal(err)
	}
	if id == 0 {
		t.Fatal("add should return id")
	}
	adds := f.callsFor("acl_mac", "add")
	if len(adds) != 1 {
		t.Fatalf("add calls = %d", len(adds))
	}
	p := adds[0]
	if p["tagname"] != "sm02534d000001" || p["termname"] != "测试设备" || p["mac"] != mac {
		t.Fatalf("add param = %#v", p)
	}
	if p["comment"] != "switch-monitor-until-20261128T1330Z" || p["enabled"] != "yes" || !sameJSONID(p["expires"], 0) {
		t.Fatalf("add param = %#v", p)
	}
	tp, _ := p["time"].(map[string]interface{})
	custom, _ := tp["custom"].([]interface{})
	if len(custom) != 1 {
		t.Fatalf("time plan = %#v", p["time"])
	}
	c0, _ := custom[0].(map[string]interface{})
	if c0["type"] != "weekly" || c0["weekdays"] != "1234567" || c0["start_time"] != "00:00" || c0["end_time"] != "23:59" {
		t.Fatalf("time plan = %#v", p["time"])
	}
	if objs, _ := tp["object"].([]interface{}); len(objs) != 0 {
		t.Fatalf("time object should be empty: %#v", p["time"])
	}

	// Read back: the fake stores what we sent, so decode through ListMacACL.
	acl, err := c.ListMacACL()
	if err != nil {
		t.Fatal(err)
	}
	var own *MacACLRule
	for i := range acl.Rules {
		if acl.Rules[i].ID == id {
			own = &acl.Rules[i]
		}
	}
	if own == nil || !own.IsOwnRule() || !own.Enabled || own.TagName != "sm02534d000001" {
		t.Fatalf("own rule = %+v", own)
	}
	got, ok := own.OwnRuleUntil()
	if !ok || !got.Equal(until) {
		t.Fatalf("until = %v ok=%v", got, ok)
	}
	if len(own.MACs) != 1 || own.MACs[0] != mac {
		t.Fatalf("own macs = %v", own.MACs)
	}

	// Edit: switch to permanent + disabled.
	off := false
	if err := c.UpdateMacACL(id, OwnRuleComment(time.Time{}), &off); err != nil {
		t.Fatal(err)
	}
	edits := f.callsFor("acl_mac", "edit")
	if len(edits) != 1 {
		t.Fatalf("edit calls = %d", len(edits))
	}
	e := edits[0]
	if !sameJSONID(e["id"], id) || e["comment"] != "switch-monitor" || e["enabled"] != "no" || e["mac"] != mac || e["tagname"] != "sm02534d000001" {
		t.Fatalf("edit param = %#v", e)
	}
	if _, ok := e["time"]; !ok {
		t.Fatalf("edit must carry a time plan: %#v", e)
	}

	// up/down
	if err := c.SetMacACLEnabled([]int{id}, true); err != nil {
		t.Fatal(err)
	}
	ups := f.callsFor("acl_mac", "up")
	if len(ups) != 1 || ups[0]["id"] != strconvItoa(id) {
		t.Fatalf("up param = %#v", ups)
	}
	if err := c.SetMacACLEnabled([]int{id}, false); err != nil {
		t.Fatal(err)
	}
	if downs := f.callsFor("acl_mac", "down"); len(downs) != 1 || downs[0]["id"] != strconvItoa(id) {
		t.Fatalf("down param = %#v", downs)
	}
	if err := c.SetMacACLEnabled(nil, true); err == nil {
		t.Fatal("expected error for empty ids")
	}

	// del
	if err := c.DeleteMacACL(id, 999); err != nil {
		t.Fatal(err)
	}
	dels := f.callsFor("acl_mac", "del")
	if len(dels) != 1 || dels[0]["id"] != strconvItoa(id)+",999" {
		t.Fatalf("del param = %#v", dels)
	}
	if err := c.DeleteMacACL(); err == nil {
		t.Fatal("expected error for empty ids")
	}
	// Editing a missing id errors out before any call.
	if err := c.UpdateMacACL(424242, "x", nil); err == nil {
		t.Fatal("expected not-found error")
	}
}

func strconvItoa(n int) string {
	b, _ := json.Marshal(n)
	return strings.Trim(string(b), `"`)
}

func TestUpdateMacACL_ReencodesCommentExactlyOnce(t *testing.T) {
	// A manual rule whose stored comment already contains %20 must not become
	// %2520 when UpdateMacACL sends it back. The pure round-trip is what the
	// adapter relies on (Encode(Decode(stored)) == stored).
	in := "Nintendo%20Switch"
	if got := EncodeIkuaiText(DecodeIkuaiText(in)); got != in {
		t.Fatalf("round-trip changed value: %q -> %q", in, got)
	}
	in2 := "LG%20OLED,客厅"
	if got := EncodeIkuaiText(DecodeIkuaiText(in2)); got != in2 {
		t.Fatalf("round-trip changed value: %q -> %q", in2, got)
	}
}

func TestOwnRuleHelpers(t *testing.T) {
	if OwnRuleTagname("AA:BB:CC:DD:EE:FF") != "smaabbccddeeff" || len(OwnRuleTagname("aa:bb:cc:dd:ee:ff")) != 14 {
		t.Fatal("tagname shape")
	}
	perm := OwnRuleComment(time.Time{})
	if perm != "switch-monitor" {
		t.Fatalf("permanent comment = %q", perm)
	}
	r := MacACLRule{Comment: perm}
	if _, ok := r.OwnRuleUntil(); ok {
		t.Fatal("permanent rule must not carry an expiry")
	}
	bad := MacACLRule{Comment: "switch-monitor-until-garbage"}
	if _, ok := bad.OwnRuleUntil(); ok {
		t.Fatal("garbage stamp must not parse")
	}
	if !(MacACLRule{Comment: "switch-monitor-x"}).IsOwnRule() {
		t.Fatal("prefix match")
	}
	if (MacACLRule{Comment: "xswitch-monitor"}).IsOwnRule() {
		t.Fatal("must be a prefix")
	}
}

func TestLocalMACs(t *testing.T) {
	macs := LocalMACs()
	for _, m := range macs {
		if m != NormalizeMAC(m) {
			t.Fatalf("not normalised: %q", m)
		}
	}
	// The loopback 00:00:00:00:00:00 must be filtered.
	for _, m := range macs {
		if m == "00:00:00:00:00:00" {
			t.Fatal("zero mac included")
		}
	}
}

func TestCallFunc_SessionExpiredAndGenericError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"code": 3001, "message": "请求参数不合法", "errors": "参数错误: mac"})
	}))
	defer srv.Close()
	c := newTestIkuaiClient(t, srv)
	err := c.DeleteMacACL(1)
	if err == nil || !strings.Contains(err.Error(), "请求参数不合法") || !strings.Contains(err.Error(), "3001") {
		t.Fatalf("generic error should keep router message and code: %v", err)
	}
	if strings.Contains(err.Error(), ErrIkuaiSessionExpired.Error()) {
		t.Fatalf("3001 must not be reported as session expired: %v", err)
	}
}
