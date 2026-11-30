package accountsview

import (
	"context"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
	"github.com/tmih06/nightshift/internal/tui/dialog"
)

// keyTab, keyDown, and keyShiftTab move between the form's fields.
const (
	keyTab      = "tab"
	keyDown     = "down"
	keyShiftTab = "shift+tab"
)

// The custom-mapping form: a name, its hosts, the real key, and optionally
// the ports. The key is never shown. Enter walks the fields and sends the
// last one.
const (
	fieldName = iota
	fieldHosts
	fieldValue
	fieldPorts
	mappingFields
)

// mappingForm is the add-a-custom-mapping dialog's state.
type mappingForm struct {
	inputs [mappingFields]textinput.Model
	focus  int
}

// openMappingForm opens the empty form.
func (m Model) openMappingForm() Model {
	var form mappingForm
	form.inputs[fieldName] = dialog.TextInput(m.theme, "▸ ", "NIGHTSHIFT_TEST_API_KEY", 128)
	form.inputs[fieldHosts] = dialog.TextInput(m.theme, "▸ ", "api.example.com, or api.example.com, *.example.org", 512)
	form.inputs[fieldValue] = dialog.TextInput(m.theme, "▸ ", "the real key; it never shows again", 1<<14)
	form.inputs[fieldValue].EchoMode = textinput.EchoPassword
	form.inputs[fieldPorts] = dialog.TextInput(m.theme, "▸ ", "80 443 when empty", 64)
	width := min(70, max(24, m.width-16))
	for i := range form.inputs {
		form.inputs[i].SetWidth(width)
	}
	form.inputs[fieldName].Focus()
	m.modal = modal{kind: modalMapping, form: form}
	return m
}

// keyMapping answers the form's keys.
func (m Model) keyMapping(msg tea.KeyPressMsg) (Model, tea.Cmd) {
	if m.modal.busy {
		return m, nil
	}
	form := &m.modal.form
	switch msg.String() {
	case keyEsc, keyCtrlC:
		m.modal = modal{}
		return m, nil
	case keyTab, keyDown:
		return m.focusMappingField((form.focus + 1) % mappingFields), nil
	case keyShiftTab, "up":
		return m.focusMappingField((form.focus + mappingFields - 1) % mappingFields), nil
	case keyEnter:
		if form.focus < mappingFields-1 {
			return m.focusMappingField(form.focus + 1), nil
		}
		return m.submitMapping()
	}
	var cmd tea.Cmd
	form.inputs[form.focus], cmd = form.inputs[form.focus].Update(msg)
	return m, cmd
}

// focusMappingField moves the form's cursor to field i.
func (m Model) focusMappingField(i int) Model {
	for j := range m.modal.form.inputs {
		if j == i {
			m.modal.form.inputs[j].Focus()
		} else {
			m.modal.form.inputs[j].Blur()
		}
	}
	m.modal.form.focus = i
	return m
}

// pasteMapping pastes into the focused field.
func (m Model) pasteMapping(msg tea.PasteMsg) (Model, tea.Cmd) {
	form := &m.modal.form
	var cmd tea.Cmd
	form.inputs[form.focus], cmd = form.inputs[form.focus].Update(msg)
	return m, cmd
}

// submitMapping sends the form. The service validates everything the form
// does not; its reason comes back in the dialog.
func (m Model) submitMapping() (Model, tea.Cmd) {
	form := &m.modal.form
	name := strings.TrimSpace(form.inputs[fieldName].Value())
	hosts := splitList(form.inputs[fieldHosts].Value())
	value := strings.TrimSpace(form.inputs[fieldValue].Value())
	ports, badPort := parsePorts(form.inputs[fieldPorts].Value())
	switch {
	case name == "":
		m.modal.err = "the credential needs a name"
		return m.focusMappingField(fieldName), nil
	case len(hosts) == 0:
		m.modal.err = "name at least one host the key belongs to"
		return m.focusMappingField(fieldHosts), nil
	case value == "":
		m.modal.err = "the real key is the point of the mapping"
		return m.focusMappingField(fieldValue), nil
	case badPort != "":
		m.modal.err = badPort + " is not a port"
		return m.focusMappingField(fieldPorts), nil
	}
	m.modal.busy, m.modal.err = true, ""
	svc := m.svc
	run := func(ctx context.Context) error {
		return svc.SetMapping(ctx, name, v1.CustomMappingInput{Hosts: hosts, Value: value, Ports: ports})
	}
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), fetchWindow)
		defer cancel()
		if err := run(ctx); err != nil {
			return mappingDoneMsg{err: err}
		}
		return mappingDoneMsg{name: name}
	}
}

// splitList reads a comma-or-space separated list.
func splitList(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// parsePorts reads space-or-comma separated ports, naming the first offender.
// Anything over 65535 while accumulating is rejected rather than wrapping
// around into a plausible small port.
func parsePorts(s string) (ports []int, bad string) {
	var out []int
	for _, part := range splitList(s) {
		n := 0
		for _, r := range part {
			if r < '0' || r > '9' {
				return nil, part
			}
			n = n*10 + int(r-'0')
			if n > 65535 {
				return nil, part
			}
		}
		if n == 0 {
			return nil, part
		}
		out = append(out, n)
	}
	return out, ""
}

// askRemoveMapping confirms removing the selected custom mapping.
func (m Model) askRemoveMapping() Model {
	mp, ok := m.selectedMapping()
	if !ok {
		return m
	}
	body := []string{
		"This deletes the real key from the vault.",
		"Sandboxes lose egress to " + strings.Join(mp.Hosts, ", ") + " unless the",
		"shipped policy already allows them.",
	}
	svc := m.svc
	run := m.change("Removed the "+mp.Name+" mapping", func(ctx context.Context) error {
		return svc.RemoveMapping(ctx, mp.Name)
	})
	return m.confirm("Remove the "+mp.Name+" mapping?", body, "remove", "Removing "+mp.Name+"…", run)
}

// mappingBox is the form's dialog.
func (m Model) mappingBox() string {
	s := m.st
	inner := m.modalInner()
	form := &m.modal.form
	label := func(text string, field int) string {
		style := s.faint
		if form.focus == field {
			style = s.key
		}
		return style.Render(text)
	}
	lines := []string{
		s.title.Render("Map a credential of your own"), "",
	}
	for _, l := range wrap("Outbound requests to the hosts that carry nightshift:secret:<name> have it swapped for the real key, and the key is scrubbed from every reply. The hosts open for egress while the mapping exists.", inner) {
		lines = append(lines, s.text.Render(l))
	}
	lines = append(lines, "",
		label("Name", fieldName), form.inputs[fieldName].View(), "",
		label("Hosts", fieldHosts), form.inputs[fieldHosts].View(), "",
		label("Key", fieldValue), form.inputs[fieldValue].View(), "",
		label("Ports (optional)", fieldPorts), form.inputs[fieldPorts].View(), "",
	)
	switch {
	case m.modal.busy:
		lines = append(lines, s.faint.Render("publishing…"))
	case m.modal.err != "":
		for _, l := range wrap(m.modal.err, inner) {
			lines = append(lines, s.bad.Render(l))
		}
		lines = append(lines, "", s.faint.Render("⏎ fix • esc cancel"))
	default:
		lines = append(lines, s.faint.Render("⏎ next field, save on the last • tab moves • esc cancel"))
	}
	return dialog.Box(m.theme, lines)
}

// mappingDetail is everything about one custom mapping in the detail pane.
func (m Model) mappingDetail(mp v1.CustomMapping, width, height int) []string {
	s := m.st
	out := []string{
		s.title.Render(mp.Name) + "  " + s.ok.Render("custom mapping"),
		s.faint.Render("swapped on " + strings.Join(mp.Hosts, ", ")),
		"",
	}
	ports := "80, 443"
	if len(mp.Ports) > 0 {
		parts := make([]string, len(mp.Ports))
		for i, p := range mp.Ports {
			parts[i] = strconv.Itoa(p)
		}
		ports = strings.Join(parts, ", ")
	}
	rows := [][2]string{
		{"Placeholder", "nightshift:secret:" + mp.Name},
		{"Hosts", strings.Join(mp.Hosts, ", ")},
		{"Ports", ports},
		{"Key", "in the vault; never shown"},
	}
	w := 0
	for _, r := range rows {
		w = max(w, len(r[0]))
	}
	for _, r := range rows {
		out = append(out, s.faint.Render(pad(r[0], w))+"  "+s.text.Render(r[1]))
	}
	out = append(out, "")
	for _, l := range wrap("In a sandbox, export the placeholder as your credential. The proxy swaps in the real key on the hosts above, wherever the request carries it.", max(24, width-2)) {
		out = append(out, s.faint.Render(l))
	}
	out = append(out, "", s.ok.Render("export "+mp.Name+"=nightshift:secret:"+mp.Name), "", s.faint.Render("x remove • c add another"))
	if len(out) > height {
		out = out[:height]
	}
	return out
}
