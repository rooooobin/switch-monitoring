package adapter

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"
)

// ─── Generic /Action/call helper ─────────────────────────────────────────────

// ErrIkuaiSessionExpired is returned when the router reports code 1008 (the
// sess_key is no longer valid). Callers should re-login and retry once.
var ErrIkuaiSessionExpired = fmt.Errorf("iKuai session expired")

// ikuaiCallResult is the decoded payload of one /Action/call response.
type ikuaiCallResult struct {
	env    ikuaiEnvelope
	fields map[string]json.RawMessage
	raw    []byte
}

// callFunc posts one /Action/call and returns the envelope. API errors are
// mapped onto Go errors that keep the router's own message intact.
func (c *IkuaiClient) callFunc(op, funcName, action string, param map[string]interface{}) (ikuaiCallResult, error) {
	if param == nil {
		param = map[string]interface{}{}
	}
	reqBody := map[string]interface{}{
		"func_name": funcName,
		"action":    action,
		"param":     param,
	}
	b, err := json.Marshal(reqBody)
	if err != nil {
		return ikuaiCallResult{}, err
	}

	slog.Debug("iKuai call", "op", op, "func_name", funcName, "action", action)
	resp, err := c.postJSON("/Action/call", op, b)
	if err != nil {
		return ikuaiCallResult{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return ikuaiCallResult{}, err
	}
	env, fields, err := decodeIkuaiEnvelope(strings.NewReader(string(raw)))
	if err != nil {
		slog.Error("iKuai call JSON decode failed", "op", op, "func_name", funcName, "err", err)
		return ikuaiCallResult{}, err
	}
	res := ikuaiCallResult{env: env, fields: fields, raw: raw}
	if !callSuccess(env, fields) {
		code := callErrorCode(env)
		msg := callErrorMessage(env)
		if msg == "" {
			msg = strings.TrimSpace(string(raw))
		}
		slog.Warn("iKuai call API error", "op", op, "func_name", funcName, "action", action, "result", env.Result, "code", env.Code, "err_msg", msg)
		if code == 1008 {
			return res, fmt.Errorf("%s %s: %w (%s)", funcName, action, ErrIkuaiSessionExpired, msg)
		}
		return res, fmt.Errorf("%s %s failed: %s (code %d)", funcName, action, msg, code)
	}
	return res, nil
}

// data decodes the list payload: v3 uses data.data / data, v4 uses results.data.
func (r ikuaiCallResult) dataList() ([]map[string]interface{}, error) {
	return decodeIkuaiMapList(r.env)
}

// rawValue returns the raw JSON for a top-level or results.<key> field.
func (r ikuaiCallResult) rawValue(key string) json.RawMessage {
	if v, ok := r.fields[key]; ok && len(v) > 0 && string(v) != "null" {
		return v
	}
	if len(r.env.Results) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(r.env.Results, &m); err == nil {
			if v, ok := m[key]; ok {
				return v
			}
		}
	}
	if len(r.env.Data) > 0 {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(r.env.Data, &m); err == nil {
			if v, ok := m[key]; ok {
				return v
			}
		}
	}
	return nil
}

// intValue reads key from the response as an int, accepting JSON numbers,
// numeric strings and nested results.{key}.
func (r ikuaiCallResult) intValue(key string) int {
	v := r.rawValue(key)
	if len(v) == 0 {
		return 0
	}
	return jsonNumber(v)
}

// decodeIkuaiMapList extracts a []map row list from either envelope flavour.
// v3: {"result":30000,"data":{"data":[...]}} or {"data":[...]}
// v4: {"code":0,"results":{"data":[...]}} or {"results":[...]}
func decodeIkuaiMapList(env ikuaiEnvelope) ([]map[string]interface{}, error) {
	var candidates []json.RawMessage
	if len(env.Results) > 0 {
		candidates = append(candidates, env.Results)
	}
	if len(env.Data) > 0 {
		candidates = append(candidates, env.Data)
	}
	var lastErr error
	for _, raw := range candidates {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var direct []map[string]interface{}
		if err := json.Unmarshal(raw, &direct); err == nil {
			return direct, nil
		}
		var wrapped struct {
			Data []map[string]interface{} `json:"data"`
		}
		if err := json.Unmarshal(raw, &wrapped); err == nil {
			return wrapped.Data, nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// jsonNumber converts a JSON number or numeric string to int.
func jsonNumber(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		if f, err := strconv.ParseFloat(n.String(), 64); err == nil {
			return int(f)
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		s = strings.TrimSpace(s)
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int(f)
		}
	}
	return 0
}

// jsonInt64 is jsonNumber for values that may exceed int32 (byte counters).
func jsonInt64(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		if f, err := strconv.ParseFloat(n.String(), 64); err == nil {
			return int64(f)
		}
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return int64(f)
		}
	}
	return 0
}

// rowString reads a string field from a decoded row ("" for numbers/missing).
func rowString(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		switch s := v.(type) {
		case string:
			return s
		case json.Number:
			return s.String()
		case float64:
			return strconv.FormatFloat(s, 'f', -1, 64)
		}
	}
	return ""
}

// hasKey reports whether the raw list carried a field at all (so "0" and
// "absent" can be told apart, e.g. for today_total).
func hasKey(m map[string]interface{}, key string) bool {
	_, ok := m[key]
	return ok
}

// ─── MAC helpers ─────────────────────────────────────────────────────────────

// NormalizeMAC accepts "aa:bb:cc:dd:ee:ff", "AA-BB-CC-DD-EE-FF", "aabb.ccdd.eeff"
// or 12 bare hex digits and returns the lowercase colon form, or "" if invalid.
func NormalizeMAC(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.NewReplacer(":", "", "-", "", ".", "", " ", "").Replace(s)
	if len(s) != 12 {
		return ""
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return ""
		}
	}
	var b strings.Builder
	for i := 0; i < 12; i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(s[i : i+2])
	}
	return b.String()
}

// MAC12 returns the MAC without separators (lowercase hex).
func MAC12(mac string) string {
	return strings.ReplaceAll(strings.ToLower(mac), ":", "")
}

// IsRandomMAC reports whether the universal/local bit of the first octet is
// set, i.e. a locally-administered (private/random) address.
func IsRandomMAC(mac string) bool {
	m := NormalizeMAC(mac)
	if m == "" {
		return false
	}
	b, err := strconv.ParseUint(m[0:2], 16, 8)
	if err != nil {
		return false
	}
	return b&0x02 != 0
}

// ─── monitor_lanip ───────────────────────────────────────────────────────────

// LanDevice is one row of iKuai's 终端监控 (monitor_lanip), normalised.
type LanDevice struct {
	MAC      string `json:"mac"`
	IP       string `json:"ip"`
	ExtraIPs []string
	Hostname string `json:"hostname"`
	// TermName is iKuai's own 名称 column (from 终端名称管理, may be empty).
	TermName string `json:"termname"`
	Comment  string `json:"comment"`

	RateUp    int64 `json:"rate_up"`   // bytes/s (verified against total_up deltas)
	RateDown  int64 `json:"rate_down"` // bytes/s
	TotalUp   int64 `json:"total_up"`
	TotalDown int64 `json:"total_down"`
	// TodayTotal is nil when the router did not report today_total at all.
	TodayTotal *int64 `json:"today_total,omitempty"`

	OnlineSince  *time.Time `json:"online_since,omitempty"`
	OnlineSecs   *int64     `json:"online_secs,omitempty"`
	UptimeRaw    string     `json:"uptime_raw"`
	ConnectNum   int        `json:"connect_num"`
	ClientType   string     `json:"client_type"`
	ClientVendor string     `json:"client_vendor"`
	ClientModel  string     `json:"client_model"`
	ConnectType  string     `json:"connect_type"` // ppptype / interface
	Interface    string     `json:"interface"`
	UplinkDev    string     `json:"uplink_dev"`
	UplinkAddr   string     `json:"uplink_addr"`
	Signal       int        `json:"signal"`
	VlanID       int        `json:"vlan_id"`
}

// ListLanDevices fetches every 终端监控 row (500 per page) and normalises it.
func (c *IkuaiClient) ListLanDevices(loc *time.Location) ([]LanDevice, error) {
	var out []LanDevice
	seen := make(map[string]int)
	for offset := 0; ; offset += 500 {
		res, err := c.callFunc("monitor_lanip_show", "monitor_lanip", "show", map[string]interface{}{
			"TYPE": "data,total", "ORDER_BY": "", "ORDER": "",
			"limit": fmt.Sprintf("%d,500", offset),
		})
		if err != nil {
			return nil, err
		}
		rows, err := res.dataList()
		if err != nil {
			return nil, fmt.Errorf("monitor_lanip: %w", err)
		}
		for _, row := range rows {
			mac := NormalizeMAC(rowString(row, "mac"))
			if mac == "" {
				continue
			}
			dev := lanDeviceFromRow(row, mac, loc)
			if idx, ok := seen[mac]; ok {
				// Same MAC on a second IP: keep the first row, remember the IP.
				if dev.IP != "" && dev.IP != out[idx].IP {
					out[idx].ExtraIPs = append(out[idx].ExtraIPs, dev.IP)
				}
				continue
			}
			seen[mac] = len(out)
			out = append(out, dev)
		}
		if len(rows) < 500 {
			break
		}
	}
	slog.Info("iKuai LAN devices loaded", "count", len(out))
	return out, nil
}

func lanDeviceFromRow(row map[string]interface{}, mac string, loc *time.Location) LanDevice {
	dev := LanDevice{
		MAC:          mac,
		IP:           strings.TrimSpace(rowString(row, "ip_addr")),
		Hostname:     DecodeIkuaiText(strings.TrimSpace(rowString(row, "hostname"))),
		TermName:     DecodeIkuaiText(strings.TrimSpace(rowString(row, "termname"))),
		Comment:      DecodeIkuaiText(strings.TrimSpace(rowString(row, "comment"))),
		RateUp:       jsonInt64(rawField(row, "upload")),
		RateDown:     jsonInt64(rawField(row, "download")),
		TotalUp:      jsonInt64(rawField(row, "total_up")),
		TotalDown:    jsonInt64(rawField(row, "total_down")),
		UptimeRaw:    rowString(row, "uptime"),
		ConnectNum:   jsonNumber(rawField(row, "connect_num")),
		ClientType:   DecodeIkuaiText(rowString(row, "client_type")),
		ClientVendor: DecodeIkuaiText(rowString(row, "client_vendor")),
		ClientModel:  DecodeIkuaiText(rowString(row, "client_model")),
		ConnectType:  rowString(row, "ppptype"),
		Interface:    rowString(row, "interface"),
		UplinkDev:    DecodeIkuaiText(rowString(row, "uplink_dev")),
		UplinkAddr:   NormalizeMAC(rowString(row, "uplink_addr")),
		Signal:       jsonNumber(rawField(row, "signal")),
		VlanID:       jsonNumber(rawField(row, "vlan_id")),
	}
	if hasKey(row, "today_total") {
		v := jsonInt64(rawField(row, "today_total"))
		dev.TodayTotal = &v
	}
	// timestamp is the online-since epoch; uptime is its "YYYY-MM-DD HH:MM:SS"
	// rendering. Prefer timestamp, fall back to parsing uptime, and treat a
	// small bare number as seconds-online.
	if ts := jsonInt64(rawField(row, "timestamp")); ts > 1e9 {
		t := time.Unix(ts, 0)
		if loc != nil {
			t = t.In(loc)
		}
		dev.OnlineSince = &t
	} else if ts > 0 {
		dev.OnlineSecs = &ts
	}
	if dev.OnlineSince == nil {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", strings.TrimSpace(dev.UptimeRaw), locOrDefault(loc)); err == nil {
			dev.OnlineSince = &t
		} else if secs, err := strconv.ParseInt(strings.TrimSpace(dev.UptimeRaw), 10, 64); err == nil && secs > 0 {
			if secs > 1e9 {
				t := time.Unix(secs, 0)
				if loc != nil {
					t = t.In(loc)
				}
				dev.OnlineSince = &t
			} else {
				dev.OnlineSecs = &secs
			}
		}
	}
	return dev
}

func rawField(row map[string]interface{}, key string) json.RawMessage {
	v, ok := row[key]
	if !ok || v == nil {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

func locOrDefault(loc *time.Location) *time.Location {
	if loc == nil {
		return time.Local
	}
	return loc
}

// ─── dhcp_lease ──────────────────────────────────────────────────────────────

// DHCPLease is one row of dhcp_lease.
type DHCPLease struct {
	MAC      string
	IP       string
	Hostname string
	Static   bool
}

// ListDHCPLeases returns all DHCP leases.
func (c *IkuaiClient) ListDHCPLeases() ([]DHCPLease, error) {
	res, err := c.callFunc("dhcp_lease_show", "dhcp_lease", "show", map[string]interface{}{
		"TYPE": "data,total", "ORDER_BY": "", "ORDER": "", "limit": "0,1000",
	})
	if err != nil {
		return nil, err
	}
	rows, err := res.dataList()
	if err != nil {
		return nil, fmt.Errorf("dhcp_lease: %w", err)
	}
	out := make([]DHCPLease, 0, len(rows))
	for _, row := range rows {
		mac := NormalizeMAC(rowString(row, "mac"))
		if mac == "" {
			continue
		}
		out = append(out, DHCPLease{
			MAC:      mac,
			IP:       strings.TrimSpace(rowString(row, "ip_addr")),
			Hostname: DecodeIkuaiText(strings.TrimSpace(rowString(row, "hostname"))),
			Static:   jsonNumber(rawField(row, "static_status")) == 1,
		})
	}
	return out, nil
}

// ─── mac_comment (终端名称管理) ──────────────────────────────────────────────

// MacName is one 终端名称管理 entry.
type MacName struct {
	ID      int
	MAC     string
	Name    string
	Comment string
}

// ListMacNames returns all entries of 终端名称管理.
func (c *IkuaiClient) ListMacNames() ([]MacName, error) {
	res, err := c.callFunc("mac_comment_show", "mac_comment", "show", map[string]interface{}{
		"TYPE": "data,total", "ORDER_BY": "", "ORDER": "", "limit": "0,2000",
	})
	if err != nil {
		return nil, err
	}
	rows, err := res.dataList()
	if err != nil {
		return nil, fmt.Errorf("mac_comment: %w", err)
	}
	out := make([]MacName, 0, len(rows))
	for _, row := range rows {
		mac := NormalizeMAC(rowString(row, "mac"))
		if mac == "" {
			continue
		}
		out = append(out, MacName{
			ID:      jsonNumber(rawField(row, "id")),
			MAC:     mac,
			Name:    DecodeIkuaiText(rowString(row, "tagname")),
			Comment: DecodeIkuaiText(rowString(row, "comment")),
		})
	}
	return out, nil
}

// SetMacName writes name for mac into 终端名称管理: edit when an entry exists
// (keeping its comment), add otherwise. Returns the entry id.
func (c *IkuaiClient) SetMacName(mac, name string) (int, error) {
	mac = NormalizeMAC(mac)
	if mac == "" {
		return 0, fmt.Errorf("invalid mac %q", mac)
	}
	if len(EncodeIkuaiText(name)) > DNATMaxTagnameLen {
		return 0, fmt.Errorf("name %q is too long (iKuai max %d after encoding)", name, DNATMaxTagnameLen)
	}
	names, err := c.ListMacNames()
	if err != nil {
		return 0, err
	}
	var existing *MacName
	for i := range names {
		if names[i].MAC == mac {
			existing = &names[i]
			break
		}
	}
	param := map[string]interface{}{
		"enabled": "yes",
		"tagname": EncodeIkuaiText(name),
		"mac":     mac,
	}
	if existing != nil {
		param["id"] = existing.ID
		param["comment"] = EncodeIkuaiText(existing.Comment)
		if _, err := c.callFunc("mac_comment_edit", "mac_comment", "edit", param); err != nil {
			return 0, err
		}
		return existing.ID, nil
	}
	param["comment"] = ""
	res, err := c.callFunc("mac_comment_add", "mac_comment", "add", param)
	if err != nil {
		return 0, err
	}
	return res.intValue("rowid"), nil
}

// DeleteMacName removes a 终端名称管理 entry by id (used by integration tests).
func (c *IkuaiClient) DeleteMacName(id int) error {
	_, err := c.callFunc("mac_comment_del", "mac_comment", "del", map[string]interface{}{"id": strconv.Itoa(id)})
	return err
}

// ─── acl_mac (MAC 访问控制) ──────────────────────────────────────────────────

// MACACLMode is the global 黑名单/白名单 setting of MAC 访问控制.
type MACACLMode int

const (
	// MACACLBlacklist: only listed MACs are denied (acl_mac = 0).
	MACACLBlacklist MACACLMode = iota
	// MACACLWhitelist: only listed MACs are allowed (acl_mac = 1).
	MACACLWhitelist
	// MACACLUnknown: the mode could not be read.
	MACACLUnknown
)

func (m MACACLMode) String() string {
	switch m {
	case MACACLBlacklist:
		return "blacklist"
	case MACACLWhitelist:
		return "whitelist"
	default:
		return "unknown"
	}
}

// MacACLRule is one MAC 访问控制 rule.
type MacACLRule struct {
	ID       int
	Enabled  bool
	TagName  string // rule name (tagname)
	TermName string
	Comment  string
	MACs     []string // normalised lowercase
	// Raw keeps every original field so an edit can send the row back with
	// only comment/enabled changed.
	Raw map[string]interface{}
}

// MacACL is the rule list plus the global mode.
type MacACL struct {
	Rules []MacACLRule
	Mode  MACACLMode
}

// OwnRuleMarker is the comment prefix of rules created by switch-monitor.
const OwnRuleMarker = "switch-monitor"

// OwnRuleUntilPrefix precedes the UTC expiry inside the comment of timed rules.
const OwnRuleUntilPrefix = OwnRuleMarker + "-until-"

// OwnRuleTagname is the tagname switch-monitor gives its own rules ("sm"+mac12).
func OwnRuleTagname(mac string) string {
	return "sm" + MAC12(mac)
}

// IsOwnRule reports whether the rule was created by switch-monitor.
func (r MacACLRule) IsOwnRule() bool {
	return strings.HasPrefix(r.Comment, OwnRuleMarker)
}

// OwnRuleUntil parses the expiry encoded in an own timed rule's comment.
func (r MacACLRule) OwnRuleUntil() (time.Time, bool) {
	if !strings.HasPrefix(r.Comment, OwnRuleUntilPrefix) {
		return time.Time{}, false
	}
	stamp := strings.TrimPrefix(r.Comment, OwnRuleUntilPrefix)
	t, err := time.Parse("20060102T1504Z", stamp)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

// OwnRuleComment renders the comment for an own rule; until.IsZero() = permanent.
func OwnRuleComment(until time.Time) string {
	if until.IsZero() {
		return OwnRuleMarker
	}
	return OwnRuleUntilPrefix + until.UTC().Format("20060102T1504Z")
}

// ListMacACL returns all rules and the global mode.
func (c *IkuaiClient) ListMacACL() (*MacACL, error) {
	res, err := c.callFunc("acl_mac_show", "acl_mac", "show", map[string]interface{}{
		"TYPE": "total,data", "ORDER_BY": "", "ORDER": "", "limit": "0,2000",
	})
	if err != nil {
		return nil, err
	}
	rows, err := res.dataList()
	if err != nil {
		return nil, fmt.Errorf("acl_mac: %w", err)
	}
	out := &MacACL{Mode: MACACLUnknown}
	for _, row := range rows {
		rule := macACLRuleFromRow(row)
		out.Rules = append(out.Rules, rule)
	}
	modeRes, err := c.callFunc("acl_mac_mode", "acl_mac", "show", map[string]interface{}{"TYPE": "acl_mac"})
	if err != nil {
		slog.Warn("iKuai acl_mac mode read failed; assuming blacklist", "err", err)
		return out, nil
	}
	switch modeRes.intValue("acl_mac") {
	case 0:
		out.Mode = MACACLBlacklist
	case 1:
		out.Mode = MACACLWhitelist
	}
	return out, nil
}

func macACLRuleFromRow(row map[string]interface{}) MacACLRule {
	rule := MacACLRule{
		ID:       jsonNumber(rawField(row, "id")),
		Enabled:  rowString(row, "enabled") == "yes",
		TagName:  DecodeIkuaiText(rowString(row, "tagname")),
		TermName: DecodeIkuaiText(rowString(row, "termname")),
		Comment:  DecodeIkuaiText(rowString(row, "comment")),
		Raw:      row,
	}
	switch v := row["mac"].(type) {
	case string:
		for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' }) {
			if m := NormalizeMAC(part); m != "" {
				rule.MACs = append(rule.MACs, m)
			}
		}
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if m := NormalizeMAC(s); m != "" {
					rule.MACs = append(rule.MACs, m)
				}
			}
		}
	}
	return rule
}

// alwaysTimePlan is 每天 00:00-23:59 全周, the default the iKuai UI sends.
func alwaysTimePlan() map[string]interface{} {
	return map[string]interface{}{
		"custom": []map[string]interface{}{{
			"type": "weekly", "start_time": "00:00", "end_time": "23:59", "weekdays": "1234567",
		}},
		"object": []map[string]interface{}{},
	}
}

// AddMacACL creates a rule blocking mac. Returns the new rule id.
//
// Side effect (iKuai 4.0.313): the router also creates a 终端名称管理
// (mac_comment) entry for mac named after termname. It is left in place when
// the rule is removed, which is harmless: it only supplies a display name.
func (c *IkuaiClient) AddMacACL(tagname, termname, mac, comment string) (int, error) {
	mac = NormalizeMAC(mac)
	if mac == "" {
		return 0, fmt.Errorf("invalid mac")
	}
	param := map[string]interface{}{
		"tagname":  EncodeIkuaiText(tagname),
		"termname": EncodeIkuaiText(termname),
		"mac":      mac,
		"comment":  EncodeIkuaiText(comment),
		"enabled":  "yes",
		"expires":  0,
		"time":     alwaysTimePlan(),
	}
	res, err := c.callFunc("acl_mac_add", "acl_mac", "add", param)
	if err != nil {
		return 0, err
	}
	return res.intValue("rowid"), nil
}

// UpdateMacACL edits rule id: sends the stored row back with only comment and
// enabled replaced, so time plan / termname / mac survive untouched.
func (c *IkuaiClient) UpdateMacACL(id int, comment string, enabled *bool) error {
	rules, err := c.ListMacACL()
	if err != nil {
		return err
	}
	var target *MacACLRule
	for i := range rules.Rules {
		if rules.Rules[i].ID == id {
			target = &rules.Rules[i]
			break
		}
	}
	if target == nil {
		return fmt.Errorf("acl_mac rule %d not found", id)
	}
	param := map[string]interface{}{}
	for k, v := range target.Raw {
		if k == "time" {
			continue
		}
		if s, ok := v.(string); ok && (k == "tagname" || k == "termname" || k == "comment") {
			// Re-encode from the decoded value so nothing is double-encoded.
			param[k] = EncodeIkuaiText(DecodeIkuaiText(s))
		} else {
			param[k] = v
		}
	}
	param["id"] = id
	param["time"] = alwaysTimePlan()
	param["comment"] = EncodeIkuaiText(comment)
	if enabled != nil {
		if *enabled {
			param["enabled"] = "yes"
		} else {
			param["enabled"] = "no"
		}
	}
	_, err = c.callFunc("acl_mac_edit", "acl_mac", "edit", param)
	return err
}

// SetMacACLEnabled enables (up) or disables (down) rules by id.
func (c *IkuaiClient) SetMacACLEnabled(ids []int, enabled bool) error {
	if len(ids) == 0 {
		return fmt.Errorf("no rule id given")
	}
	action := "down"
	if enabled {
		action = "up"
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.Itoa(id))
	}
	_, err := c.callFunc("acl_mac_"+action, "acl_mac", action, map[string]interface{}{"id": strings.Join(parts, ",")})
	return err
}

// DeleteMacACL deletes rules by id. Unknown ids are already gone, which the
// router also treats as success.
func (c *IkuaiClient) DeleteMacACL(ids ...int) error {
	if len(ids) == 0 {
		return fmt.Errorf("no rule id given")
	}
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, strconv.Itoa(id))
	}
	_, err := c.callFunc("acl_mac_del", "acl_mac", "del", map[string]interface{}{"id": strings.Join(parts, ",")})
	return err
}

// ContainsMAC reports whether mac (normalised) is in the list.
func ContainsMAC(macs []string, mac string) bool {
	for _, m := range macs {
		if m == mac {
			return true
		}
	}
	return false
}

// LocalMACs returns the MAC addresses of this host's interfaces (lowercase,
// colon form), used to auto-protect the machine switch-monitor runs on.
func LocalMACs() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []string
	for _, ifc := range ifaces {
		if m := NormalizeMAC(ifc.HardwareAddr.String()); m != "" && m != "00:00:00:00:00:00" {
			out = append(out, m)
		}
	}
	return out
}
