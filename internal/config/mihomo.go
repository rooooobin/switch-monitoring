package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// MihomoAllTargets is the keyword that addresses every configured instance.
const MihomoAllTargets = "all"

// SecretOrDefault returns the API secret, preferring SecretFile so the
// credential can live outside the config file. A missing or unreadable file is
// reported as an error instead of silently falling back to an unauthenticated
// request: that failure mode is an opaque 401 at the controller.
func (i MihomoInstance) SecretOrDefault() (string, error) {
	path := strings.TrimSpace(i.SecretFile)
	if path == "" {
		return strings.TrimSpace(i.Secret), nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("mihomo %s: read secret_file: %w", i.Label(), err)
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return "", fmt.Errorf("mihomo %s: secret_file %q is empty", i.Label(), path)
	}
	return secret, nil
}

// Label returns what to show for this instance in messages: the alias when set,
// otherwise the display name.
func (i MihomoInstance) Label() string {
	if a := strings.TrimSpace(i.Alias); a != "" {
		return a
	}
	if n := strings.TrimSpace(i.Name); n != "" {
		return n
	}
	return "mihomo"
}

// Targets returns a human-readable list of the selectors /set_proxy accepts,
// e.g. `ikuai (iKuai Gateway), surface (Surface mihomo), 1-2`.
func MihomoTargets(instances []MihomoInstance) string {
	if len(instances) == 0 {
		return "(none configured)"
	}
	parts := make([]string, 0, len(instances))
	for idx, inst := range instances {
		label := inst.Label()
		name := strings.TrimSpace(inst.Name)
		if name != "" && !strings.EqualFold(name, label) {
			label = fmt.Sprintf("%s (%s)", label, name)
		}
		parts = append(parts, fmt.Sprintf("%d=%s", idx+1, label))
	}
	return strings.Join(parts, ", ")
}

// ResolveMihomoTarget maps a user-supplied target ("all", a 1-based index, an
// alias, the display name, its slug form, or the api_base host) to the matching
// instance indexes. An empty target means "all", which keeps /set_proxy
// backwards compatible.
//
// It returns an error instead of falling back to all instances when the target
// does not match: silently switching every proxy because of a typo is exactly
// the surprise this scoping exists to avoid.
func ResolveMihomoTarget(instances []MihomoInstance, target string) ([]int, error) {
	if len(instances) == 0 {
		return nil, fmt.Errorf("no mihomo instances configured")
	}
	t := strings.TrimSpace(target)
	if t == "" || strings.EqualFold(t, MihomoAllTargets) {
		all := make([]int, len(instances))
		for idx := range instances {
			all[idx] = idx
		}
		return all, nil
	}

	if n, err := strconv.Atoi(t); err == nil {
		// Only a canonical decimal is an index. Without this, a node named
		// "01" or "007" would be swallowed as a target.
		if strconv.Itoa(n) == t {
			if n < 1 || n > len(instances) {
				return nil, fmt.Errorf("target %q is out of range (1-%d): %s", t, len(instances), MihomoTargets(instances))
			}
			return []int{n - 1}, nil
		}
	}

	var hits []int
	for idx, inst := range instances {
		if instanceMatches(inst, t) {
			hits = append(hits, idx)
		}
	}
	switch len(hits) {
	case 0:
		return nil, fmt.Errorf("unknown target %q; use one of: %s", t, MihomoTargets(instances))
	case 1:
		return hits, nil
	default:
		return nil, fmt.Errorf("target %q is ambiguous (%d instances match); use the 1-based index: %s", t, len(hits), MihomoTargets(instances))
	}
}

// instanceMatches reports whether one instance answers to target t.
func instanceMatches(inst MihomoInstance, t string) bool {
	for _, tag := range inst.Tags() {
		if strings.EqualFold(strings.TrimSpace(tag), t) {
			return true
		}
	}
	if slugify(t) != "" {
		if strings.EqualFold(slugify(inst.Name), slugify(t)) {
			return true
		}
		// "r2s" addresses "R2S Gateway": the leading word of a name is a natural
		// short form. Duplicate matches surface as an ambiguity error.
		if strings.EqualFold(leadSlug(inst.Name), slugify(t)) {
			return true
		}
	}
	if host := apiHost(inst.APIBase); host != "" && strings.EqualFold(host, t) {
		return true
	}
	return false
}

// leadSlug slugifies the first word of a display name.
func leadSlug(name string) string {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return ""
	}
	return slugify(fields[0])
}

// apiHost extracts the hostname from an api_base URL ("http://192.168.10.10:9090"
// → "192.168.10.10") so an instance can also be addressed by its address.
func apiHost(apiBase string) string {
	raw := strings.TrimSpace(apiBase)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// slugify lowercases a display name and collapses anything that is not a letter
// or digit into single dashes, so "iKuai Gateway" → "ikuai-gateway".
func slugify(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
			dash = false
		default:
			if !dash && b.Len() > 0 {
				b.WriteRune('-')
				dash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}
