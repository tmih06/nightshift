package egress

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// CustomMappingsKey is the secret object's key whose value is the custom
// credential mappings, one JSON array written atomically by nightshift-auth.
// In file mode the volume mirror of the object carries it under the same
// name, so the well-known path below is how a file-only proxy finds it.
const CustomMappingsKey = "CUSTOM_MAPPINGS"

// customRulePrefix names every rule a mapping synthesizes, so the proxy can
// tell them from the shipped policy's own.
const customRulePrefix = "custom-"

// CustomMappingsFile is where the secret volume mounts CustomMappingsKey.
const CustomMappingsFile = "/etc/egress-secrets/" + CustomMappingsKey

// A CustomMapping binds one user-named credential: outbound requests to its
// hosts that carry the placeholder nightshift:secret:<name> have it swapped
// for the real value, and the value is scrubbed from every reply. The hosts
// become egress allows in their own right: a mapping is the only way a
// sandbox reaches a host the shipped policy does not name.
type CustomMapping struct {
	Name  string   `json:"name"`
	Hosts []string `json:"hosts"`
	Value string   `json:"value"`
	// Ports are the outbound ports the hosts answer on, 80 and 443 when empty.
	Ports []int `json:"ports,omitempty"`
}

// Placeholder is what a sandbox sends and the proxy swaps for the value.
func (m CustomMapping) Placeholder() string {
	return DefaultPlaceholderPrefix + m.Name
}

var (
	customNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
	customHostPattern = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// reservedCustomNames are the object keys and prefixes the vault itself
// writes; a custom mapping may not shadow any of them.
func reservedCustomName(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range []string{"REAL_", "POOL_", "LABEL_", "CUSTOM_"} {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

// parseCustomMappings reads the blob into validated mappings. staticSecrets
// is the set of binding names the shipped policy owns; a mapping may not take
// one. Every entry must be valid: a partially valid blob is rejected whole,
// so a hand edit either works entirely or not at all.
func parseCustomMappings(blob []byte, staticSecrets map[string]bool) ([]CustomMapping, error) {
	var raw []CustomMapping
	if err := json.Unmarshal(blob, &raw); err != nil {
		return nil, fmt.Errorf("custom mappings are not JSON: %w", err)
	}
	seen := map[string]bool{}
	out := make([]CustomMapping, 0, len(raw))
	for i, m := range raw {
		m.Name = strings.TrimSpace(m.Name)
		if err := validateCustomName(m.Name, staticSecrets, seen); err != nil {
			return nil, fmt.Errorf("custom mapping %d: %w", i+1, err)
		}
		seen[m.Name] = true
		if err := m.validateValue(); err != nil {
			return nil, fmt.Errorf("custom mapping %s: %w", m.Name, err)
		}
		hosts, err := validateCustomHosts(m.Hosts)
		if err != nil {
			return nil, fmt.Errorf("custom mapping %s: %w", m.Name, err)
		}
		m.Hosts = hosts
		ports, err := validateCustomPorts(m.Ports)
		if err != nil {
			return nil, fmt.Errorf("custom mapping %s: %w", m.Name, err)
		}
		m.Ports = ports
		out = append(out, m)
	}
	return out, nil
}

func validateCustomName(name string, staticSecrets, seen map[string]bool) error {
	switch {
	case !customNamePattern.MatchString(name):
		return fmt.Errorf("name %q must be letters, digits, and underscores, starting with a letter", name)
	case reservedCustomName(name):
		return fmt.Errorf("name %s is reserved for the vault's own keys", name)
	case staticSecrets[name]:
		return fmt.Errorf("name %s collides with a shipped secret", name)
	case seen[name]:
		return fmt.Errorf("name %s is used twice", name)
	}
	return nil
}

func (m CustomMapping) validateValue() error {
	if len(m.Value) < 4 || len(m.Value) > 1<<14 {
		return errors.New("the value must be between 4 and 16384 bytes; shorter could not be scrubbed from replies")
	}
	if strings.TrimSpace(m.Value) != m.Value {
		return errors.New("the value must not start or end with whitespace")
	}
	for _, r := range m.Value {
		if r < 0x20 || r == 0x7f {
			return errors.New("the value must not carry control characters")
		}
	}
	return nil
}

func validateCustomHosts(hosts []string) ([]string, error) {
	if len(hosts) == 0 || len(hosts) > 8 {
		return nil, errors.New("a mapping needs between 1 and 8 hosts")
	}
	out := make([]string, len(hosts))
	for i, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(h, ".")))
		if !customHostPattern.MatchString(h) || h == "*" {
			return nil, fmt.Errorf("host %q is not a host name or a *.domain wildcard", h)
		}
		out[i] = h
	}
	return out, nil
}

func validateCustomPorts(ports []int) ([]int, error) {
	if len(ports) == 0 {
		return []int{80, 443}, nil
	}
	if len(ports) > 8 {
		return nil, errors.New("a mapping takes at most 8 ports")
	}
	out := make([]int, len(ports))
	for i, p := range ports {
		if p <= 0 || p > 65535 {
			return nil, fmt.Errorf("port %d is not a port", p)
		}
		out[i] = p
	}
	return out, nil
}

// customPolicy is what the custom mappings add to the shipped policy: one
// binding and one MITM rule each. The rules sort after the shipped ones, so
// a mapping can never take a host the shipped policy already owns.
type customPolicy struct {
	bindings map[string]SecretBinding
	rules    []Rule
}

// synthesizeCustomPolicy renders validated mappings into bindings and rules.
func synthesizeCustomPolicy(mappings []CustomMapping) customPolicy {
	p := customPolicy{bindings: map[string]SecretBinding{}}
	for _, m := range mappings {
		p.bindings[m.Name] = SecretBinding{
			Placeholder: m.Placeholder(),
			Value:       m.Value,
		}
		p.rules = append(p.rules, Rule{
			Name:    customRulePrefix + strings.ToLower(m.Name),
			Hosts:   append([]string(nil), m.Hosts...),
			Ports:   append([]int(nil), m.Ports...),
			Mode:    ModeMITM,
			Secrets: []string{m.Name},
		})
	}
	return p
}

// hashCustomMappings writes a canonical form of the mappings into h, so the
// policy signature changes exactly when they do.
func hashCustomMappings(h hash.Hash, mappings []CustomMapping) {
	names := make([]string, 0, len(mappings))
	byName := map[string]CustomMapping{}
	for _, m := range mappings {
		names = append(names, m.Name)
		byName[m.Name] = m
	}
	sort.Strings(names)
	for _, name := range names {
		m := byName[name]
		h.Write([]byte(m.Name))
		h.Write([]byte{0})
		h.Write([]byte(m.Value))
		h.Write([]byte{0})
		h.Write([]byte(strings.Join(m.Hosts, ",")))
		h.Write([]byte{0})
		ports := make([]string, len(m.Ports))
		for i, port := range m.Ports {
			ports[i] = strconv.Itoa(port)
		}
		h.Write([]byte(strings.Join(ports, ";")))
		h.Write([]byte{1})
	}
}

// buildPolicy is one load of the egress policy: the secret engine for the
// shipped bindings plus whatever custom mappings the object carries, and the
// merged rules. The CUSTOM_MAPPINGS blob resolves through read like every
// other secret file, so object and volume modes need no separate path.
// A blob that does not validate fails the whole load: the caller keeps the
// policy it already runs rather than dropping mappings one bad entry at a
// time.
func buildPolicy(static Config, read func(string) ([]byte, error), getenv func(string) string) (*policySnapshot, error) {
	var mappings []CustomMapping
	blob, err := read(CustomMappingsFile)
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		// Anything but absence means the object could not be read at all:
		// dropping the mappings over it would close the hosts they open.
		return nil, fmt.Errorf("read the custom mappings: %w", err)
	case err == nil && strings.TrimSpace(string(blob)) != "":
		staticSecrets := make(map[string]bool, len(static.Secrets))
		for name := range static.Secrets {
			staticSecrets[name] = true
		}
		parsed, err := parseCustomMappings(blob, staticSecrets)
		if err != nil {
			return nil, fmt.Errorf("read the custom mappings: %w", err)
		}
		mappings = parsed
	}
	custom := synthesizeCustomPolicy(mappings)
	merged := make(map[string]SecretBinding, len(static.Secrets)+len(custom.bindings))
	for name, b := range static.Secrets {
		merged[name] = b
	}
	for name, b := range custom.bindings {
		merged[name] = b
	}
	engine := newSecretEngine(merged, read, getenv)
	rules := append([]Rule(nil), static.Rules...)
	rules = append(rules, custom.rules...)
	cfg := static
	cfg.Rules = rules
	cfg.Secrets = merged
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("merge the custom mappings: %w", err)
	}
	return &policySnapshot{engine: engine, cfg: cfg, mappings: mappings}, nil
}

// policySnapshot is one coherent load of the policy: the engine and the rules
// swap into the proxy together, so a request never meets a rule whose secrets
// are not loaded, nor secrets no rule binds.
// matchesHostPort is the rule matcher's logic for one mapping: an exact host
// or a *.domain wildcard, and the port when the mapping names any.
func (m CustomMapping) matchesHostPort(host string, port int) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	found := false
	for _, pat := range m.Hosts {
		if pat == host {
			found = true
			break
		}
		if strings.HasPrefix(pat, "*.") {
			suffix := pat[1:]
			if len(host) > len(suffix) && strings.HasSuffix(host, suffix) {
				found = true
				break
			}
		}
	}
	if !found {
		return false
	}
	if len(m.Ports) == 0 {
		return port == 80 || port == 443
	}
	for _, p := range m.Ports {
		if p == port {
			return true
		}
	}
	return false
}

type policySnapshot struct {
	engine   *SecretEngine
	cfg      Config
	mappings []CustomMapping
}

// customSecretsFor names the credentials mapped onto host:port. Rules match
// first-wins, so a host shared by several mappings would otherwise swap only
// the first rule's secret; a request swaps a credential exactly where the
// credential's own mapping names it.
func (s *policySnapshot) customSecretsFor(host string, port int) []string {
	if len(s.mappings) == 0 {
		return nil
	}
	var out []string
	for _, m := range s.mappings {
		if m.matchesHostPort(host, port) {
			out = append(out, m.Name)
		}
	}
	return out
}

// signature identifies the loaded values and mappings so a reload can tell
// whether anything changed without comparing the values themselves.
func (s *policySnapshot) signature() string {
	h := sha256.New()
	h.Write([]byte(s.engine.signature()))
	hashCustomMappings(h, s.mappings)
	return string(h.Sum(nil))
}
