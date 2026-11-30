package accountsview

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func mappedSnapshot() v1.Accounts {
	snap := sampleSnapshot()
	snap.Mappings = []v1.CustomMapping{
		{Name: "NIGHTSHIFT_TEST_API_KEY", Hosts: []string{"api.example.com"}, Ports: nil},
		{Name: "MY_OTHER_KEY", Hosts: []string{"a.example.org", "*.b.example.org"}, Ports: []int{8443}},
	}
	return snap
}

func TestTheMappingsSectionListsAndNavigates(t *testing.T) {
	m := shown(t, &fakeService{snap: mappedSnapshot()})
	view := plain(m)
	if !strings.Contains(view, "Custom mappings") || !strings.Contains(view, "NIGHTSHIFT_TEST_API_KEY") {
		t.Fatalf("the list must name the mappings section and the mapping:\n%s", view)
	}
	m = press(t, m, "G")
	view = plain(m)
	for _, want := range []string{"NIGHTSHIFT_TEST_API_KEY", "nightshift:secret:NIGHTSHIFT_TEST_API_KEY", "api.example.com", "never shown"} {
		if !strings.Contains(view, want) {
			t.Errorf("the last mapping's detail lacks %q:\n%s", want, view)
		}
	}
	m = press(t, m, "k")
	view = plain(m)
	for _, want := range []string{"MY_OTHER_KEY", "a.example.org", "8443"} {
		if !strings.Contains(view, want) {
			t.Errorf("moving up must select the first mapping with its detail, missing %q:\n%s", want, view)
		}
	}
}

func TestTheDetailTeachesTheExport(t *testing.T) {
	m := shown(t, &fakeService{snap: mappedSnapshot()})
	m = press(t, m, "G", "k")
	view := plain(m)
	if !strings.Contains(view, "export MY_OTHER_KEY=nightshift:secret:MY_OTHER_KEY") {
		t.Errorf("the detail must teach the export:\n%s", view)
	}
}

func paste(t *testing.T, m Model, content string) Model {
	t.Helper()
	next, cmd := m.Update(tea.PasteMsg{Content: content})
	return drain(t, next, cmd)
}

func TestAddingACustomMapping(t *testing.T) {
	svc := &fakeService{snap: sampleSnapshot()}
	m := shown(t, svc)
	m = press(t, m, "c")
	view := plain(m)
	for _, want := range []string{"Map a credential of your own", "Name", "Hosts", "Key"} {
		if !strings.Contains(view, want) {
			t.Fatalf("the form lacks %q:\n%s", want, view)
		}
	}
	m = paste(t, m, "NIGHTSHIFT_TEST_API_KEY")
	m = press(t, m, "enter")
	m = paste(t, m, "api.example.com, *.example.org")
	m = press(t, m, "enter")
	m = paste(t, m, "sk-live-never-shown")
	m = press(t, m, "enter", "enter")
	got := svc.log()
	if !strings.Contains(got, "map NIGHTSHIFT_TEST_API_KEY api.example.com,*.example.org sk-live-never-shown") {
		t.Errorf("the write must carry the form: %s", got)
	}
	if m.Capturing() {
		t.Errorf("the form must close once the write lands:\n%s", plain(m))
	}
}

func TestTheKeyIsNeverOnScreen(t *testing.T) {
	svc := &fakeService{snap: sampleSnapshot()}
	m := shown(t, svc)
	m = press(t, m, "c")
	m = press(t, m, "enter", "enter")
	m = paste(t, m, "sk-live-never-shown")
	if strings.Contains(plain(m), "sk-live-never-shown") {
		t.Errorf("the key is on screen:\n%s", plain(m))
	}
}

func TestAnEmptyKeyBlocksTheForm(t *testing.T) {
	svc := &fakeService{snap: sampleSnapshot()}
	m := shown(t, svc)
	m = press(t, m, "c")
	m = paste(t, m, "MY_KEY")
	m = press(t, m, "enter")
	m = paste(t, m, "api.example.com")
	m = press(t, m, "enter", "enter", "enter")
	if strings.Contains(svc.log(), "map ") {
		t.Errorf("an empty key must not be written: %s", svc.log())
	}
	if !strings.Contains(plain(m), "the real key is the point") {
		t.Errorf("the form must say why it stays open:\n%s", plain(m))
	}
	if !m.Capturing() {
		t.Error("the form must stay open")
	}
}

func TestRemovingACustomMappingAsksFirst(t *testing.T) {
	svc := &fakeService{snap: mappedSnapshot()}
	m := shown(t, svc)
	m = press(t, m, "G", "k", "x")
	view := plain(m)
	if !strings.Contains(view, "Remove the MY_OTHER_KEY mapping?") {
		t.Fatalf("the removal must ask first:\n%s", view)
	}
	if strings.Contains(svc.log(), "unmap") {
		t.Fatal("nothing may happen before the answer")
	}
	press(t, m, "y")
	if !strings.Contains(svc.log(), "unmap MY_OTHER_KEY") {
		t.Errorf("calls: %s", svc.log())
	}
}

func TestAccountKeysDoNothingOnAMapping(t *testing.T) {
	svc := &fakeService{snap: mappedSnapshot()}
	m := shown(t, svc)
	before := svc.log()
	press(t, m, "G", "u", "d", "t", "K", "J")
	if svc.log() != before {
		t.Errorf("account keys fired on a mapping: %s", svc.log())
	}
}

func TestThePortsRejectOverflowAndOutOfRange(t *testing.T) {
	for _, bad := range []string{"99999999999999999999", "70000", "0", "-1"} {
		ports, offender := parsePorts(bad)
		if len(ports) != 0 || offender == "" {
			t.Errorf("parsePorts(%q) = (%v, %q), want a rejection", bad, ports, offender)
		}
	}
	for _, good := range []string{"", "443", "80 443", "8443,9000"} {
		if _, offender := parsePorts(good); offender != "" {
			t.Errorf("parsePorts(%q) rejected with %q", good, offender)
		}
	}
}
