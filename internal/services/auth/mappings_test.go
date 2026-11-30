package auth

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tmih06/nightshift/internal/services/auth/providers"
)

// A mapping written to the vault is published into the proxy's object as part
// of CUSTOM_MAPPINGS, and the next read of the object carries it within a
// publish.
func TestACustomMappingIsPublishedWithTheTokens(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	svc := newTestService(t, cluster, &fakeProvider{id: "alpha"})
	m := Mapping{
		Name:  "NIGHTSHIFT_TEST_API_KEY",
		Hosts: []string{"api.example.com"},
		Value: "sk-live-test-key",
	}
	if err := svc.SetMapping(t.Context(), m); err != nil {
		t.Fatalf("SetMapping: %v", err)
	}
	blob := cluster.egress("CUSTOM_MAPPINGS")
	if blob == "" {
		t.Fatal("CUSTOM_MAPPINGS was not published")
	}
	var entries []Mapping
	if err := json.Unmarshal([]byte(blob), &entries); err != nil {
		t.Fatalf("CUSTOM_MAPPINGS is not JSON: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != m.Name || entries[0].Value != m.Value {
		t.Errorf("CUSTOM_MAPPINGS = %s", blob)
	}
	if len(entries[0].Hosts) != 1 || entries[0].Hosts[0] != "api.example.com" {
		t.Errorf("hosts = %v", entries[0].Hosts)
	}
	if len(entries[0].Ports) != 0 {
		t.Errorf("ports = %v, want them unset so the proxy defaults them", entries[0].Ports)
	}
}

// Replacing a mapping keeps one entry, and removing it drops the object key
// entirely so no stale credential lingers in the proxy.
func TestACustomMappingIsReplacedAndRemoved(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	svc := newTestService(t, cluster, &fakeProvider{id: "alpha"})
	m := Mapping{Name: "MY_API_KEY", Hosts: []string{"api.example.com"}, Value: "valid-key-1"}
	if err := svc.SetMapping(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	m.Value, m.Hosts = "valid-key-2", []string{"api.example.com", "*.example.org"}
	if err := svc.SetMapping(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	var entries []Mapping
	if err := json.Unmarshal([]byte(cluster.egress("CUSTOM_MAPPINGS")), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("after replace: %s (%v)", cluster.egress("CUSTOM_MAPPINGS"), err)
	}
	if entries[0].Value != "valid-key-2" || len(entries[0].Hosts) != 2 {
		t.Errorf("replaced entry = %+v", entries[0])
	}
	if err := svc.RemoveMapping(t.Context(), "MY_API_KEY"); err != nil {
		t.Fatalf("RemoveMapping: %v", err)
	}
	if got := cluster.egress("CUSTOM_MAPPINGS"); got != "" {
		t.Errorf("after removal CUSTOM_MAPPINGS = %q, want the key gone", got)
	}
	if err := svc.RemoveMapping(t.Context(), "MY_API_KEY"); err == nil {
		t.Error("removing a mapping twice did not fail")
	}
}

// The vault's own keys and the providers' secrets are not valid mapping
// names, and neither is junk input.
func TestCustomMappingValidation(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	svc := newTestService(t, cluster, &fakeProvider{id: "alpha"})
	good := Mapping{Name: "MY_KEY", Hosts: []string{"api.example.com"}, Value: "valid-key"}
	bad := map[string]Mapping{
		"empty name":      {Name: "", Hosts: good.Hosts, Value: good.Value},
		"name with space": {Name: "MY KEY", Hosts: good.Hosts, Value: good.Value},
		"vault key":       {Name: "POOL_ALPHA_TOKEN", Hosts: good.Hosts, Value: good.Value},
		"the blob itself": {Name: "CUSTOM_MAPPINGS", Hosts: good.Hosts, Value: good.Value},
		"provider secret": {Name: "ALPHA_TOKEN", Hosts: good.Hosts, Value: good.Value},
		"empty value":     {Name: "MY_KEY", Hosts: good.Hosts, Value: ""},
		"value newline":   {Name: "MY_KEY", Hosts: good.Hosts, Value: "a\nb"},
		"no hosts":        {Name: "MY_KEY", Hosts: nil, Value: good.Value},
		"bad host":        {Name: "MY_KEY", Hosts: []string{"not a host!"}, Value: good.Value},
		"star host":       {Name: "MY_KEY", Hosts: []string{"*"}, Value: good.Value},
		"bad port":        {Name: "MY_KEY", Hosts: good.Hosts, Value: good.Value, Ports: []int{0}},
	}
	for what, m := range bad {
		if err := svc.SetMapping(t.Context(), m); err == nil {
			t.Errorf("%s: SetMapping(%+v) did not fail", what, m)
		}
	}
	if err := svc.SetMapping(t.Context(), good); err != nil {
		t.Errorf("the good mapping failed: %v", err)
	}
	if len(svc.View().Mappings) != 1 {
		t.Errorf("view holds %d mappings, want the one good one", len(svc.View().Mappings))
	}
}

// Mappings in the view never carry their values: the screen and everything
// downstream of it learns names and hosts, not keys.
func TestTheViewNeverCarriesAMappingValue(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	svc := newTestService(t, cluster, &fakeProvider{id: "alpha"})
	m := Mapping{Name: "MY_KEY", Hosts: []string{"api.example.com"}, Value: "sk-live-secret"}
	if err := svc.SetMapping(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	for _, got := range svc.View().Mappings {
		if got.Value != "" {
			t.Errorf("the view's mapping carries its value: %+v", got)
		}
		if len(got.Hosts) != 1 {
			t.Errorf("the view's mapping lost its hosts: %+v", got)
		}
	}
}

// A restart of the service must not lose the mappings: they live in the same
// vault file as the accounts, and the first pass after the restart puts them
// back into the object even when it was wiped.
func TestCustomMappingsSurviveARestart(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	dir := t.TempDir()
	cfg := Config{Namespaces: Namespaces{Sandboxes: "nightshift", Egress: "nightshift-egress"}}
	store, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	one, err := New(store, []providers.Provider{&fakeProvider{id: "alpha"}}, cluster, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := one.SetMapping(t.Context(), Mapping{Name: "MY_KEY", Hosts: []string{"h.example.com"}, Value: "valid-key"}); err != nil {
		t.Fatal(err)
	}
	if blob := cluster.egress("CUSTOM_MAPPINGS"); !strings.Contains(blob, "MY_KEY") {
		t.Fatalf("after SetMapping CUSTOM_MAPPINGS = %q", blob)
	}

	store2, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	two, err := New(store2, []providers.Provider{&fakeProvider{id: "alpha"}}, cluster, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ms := two.View().Mappings
	if len(ms) != 1 || ms[0].Name != "MY_KEY" {
		t.Fatalf("after a restart the vault holds %+v", ms)
	}

	// The object loses the key (a hand edit, a fresh cluster); the restarted
	// service's first pass publishes it back.
	if err := cluster.MergeSecret(t.Context(), "nightshift-egress", "egress-secrets", map[string][]byte{"CUSTOM_MAPPINGS": nil}); err != nil {
		t.Fatal(err)
	}
	if blob := cluster.egress("CUSTOM_MAPPINGS"); blob != "" {
		t.Fatalf("the wipe did not take: %q", blob)
	}
	two.pass(t.Context())
	if blob := cluster.egress("CUSTOM_MAPPINGS"); !strings.Contains(blob, "MY_KEY") {
		t.Errorf("after the pass CUSTOM_MAPPINGS = %q, want the mapping republished", blob)
	}
}

// Removal trims as writing does: a name with stray whitespace still finds its
// mapping.
func TestRemoveMappingTrimsTheName(t *testing.T) {
	cluster := newFakeCluster("alpha-pool")
	svc := newTestService(t, cluster, &fakeProvider{id: "alpha"})
	m := Mapping{Name: "MY_KEY", Hosts: []string{"api.example.com"}, Value: "valid-key"}
	if err := svc.SetMapping(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if err := svc.RemoveMapping(t.Context(), "  MY_KEY\t"); err != nil {
		t.Fatalf("RemoveMapping with whitespace: %v", err)
	}
	if len(svc.View().Mappings) != 0 {
		t.Error("the mapping should be gone")
	}
}
