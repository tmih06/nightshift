package dashboard

import (
	"time"

	tea "charm.land/bubbletea/v2"

	v1 "github.com/tmih06/nightshift/api/v1"
)

func (m model) Update(msg tea.Msg) (model, tea.Cmd) {
	if _, transient := msg.(tickMsg); transient {
		m.expireStatus()
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		if m.showingDocPane() {
			m.scrollInspect(0)
		}
	case tea.PasteMsg:
		m.selection = nil
		if m.destroy != nil {
			return m, nil
		}
		if m.focus == focusShell {
			return m.pasteIntoShell(msg.Content)
		}
	case tea.KeyPressMsg:
		m.selection = nil
		if m.destroy != nil {
			return m.updateDestroyKeys(msg)
		}
		switch m.focus {
		case focusShell:
			return m.updateShellKeys(msg)
		case focusInspect:
			return m.updateInspectKeys(msg)
		default:
			return m.updateKeyboard(msg)
		}
	case tea.MouseMsg:
		if m.destroy != nil {
			return m.destroyMouse(msg)
		}
		return m.updateMouse(msg)
	case tickMsg:
		cmd := tea.Batch(m.refresh(), tickCmd())
		return m, cmd
	case logsMsg:
		if m.loadingLogs == msg.pod {
			m.loadingLogs = ""
		}
		if m.logs == nil {
			m.logs = map[string]string{}
		}
		if m.logErr == nil {
			m.logErr = map[string]string{}
		}
		if msg.err != nil {
			m.logErr[msg.pod] = msg.err.Error()
		} else {
			delete(m.logErr, msg.pod)
			m.logs[msg.pod] = msg.out
		}
		return m, nil
	case shellTickMsg:
		watch := m.watchShell()
		return m, tea.Batch(shellTickCmd(), watch)
	case shellMsg:
		if msg.probe {
			m.scrollProbing = false
		} else {
			m.watchingShell = false
		}
		if m.applyShellMsg(msg) {
			return m, nil // the long poll retries on the next tick
		}
		// The long poll re-arms with the latest offset; while the screen does
		// not show what the scroll state wants, a probe asks for it at once.
		cmd := tea.Batch(m.watchShell(), m.watchScrollProbe())
		return m, cmd
	case loadedMsg:
		prev := m.selectedIndex()
		m.boxes, m.pools = msg.boxes, msg.pools
		m.windows = msg.windows
		if msg.sessions != nil {
			m.sessions = msg.sessions
		} else {
			m.sessions = map[string]bool{}
		}
		for pod, terms := range m.windows {
			if len(terms) > 0 {
				m.sessions[pod] = true
			}
		}
		if m.activeWindow == nil {
			m.activeWindow = map[string]string{}
		}
		for pod, cur := range m.activeWindow {
			wins := m.podWindows(pod)
			if len(wins) == 0 {
				delete(m.activeWindow, pod)
				continue
			}
			found := false
			for _, w := range wins {
				if w.Address == cur {
					found = true
					break
				}
			}
			if !found {
				m.activeWindow[pod] = wins[0].Address
				if pod == m.selected {
					m.shellLines, m.shellTerm = nil, ""
					m.shellW, m.shellH = 0, 0
				}
			}
		}
		m.metricsOK, m.err, m.loaded = msg.metricsOK, msg.err, true
		m.dataRev++
		m.updatedAt = time.Now()
		m.appendHistory()
		if order := m.navigationIndices(); m.selectedBox() == nil && len(order) > 0 {
			// The selection is gone (destroyed, say): take its neighbour in
			// the section, which may itself now be empty.
			m.selectPod(m.boxes[order[clamp(prev, 0, len(order)-1)]].Name)
		} else {
			m.selectPod(m.selected)
		}
		if m.pendingPod != "" {
			for _, b := range m.boxes {
				if b.Name != m.pendingPod {
					continue
				}
				m.selectPod(b.Name)
				m.pendingPod = ""
				if co := m.pendingCheckout; co != nil {
					m.pendingCheckout = nil
					if m.hasSession(b.Name) {
						return m.focusCheckout(*co)
					}
				}
				if m.hasSession(b.Name) {
					m.flash("bash ready in " + b.Name + " — enter attaches")
					return m, fetchCmd(m.api)
				}
				break
			}
		}
		if logCmd := m.maybeFetchLogs(); logCmd != nil {
			return m, logCmd
		}
	case claimMsg:
		if msg.err != nil {
			m.fail("claim failed: " + msg.err.Error())
			return m, nil
		}
		m.flash("claiming " + msg.name + ", waiting for a warm sandbox…")
		return m, waitClaimCmd(m.api, msg.name)
	case claimAdoptedMsg:
		if msg.err != nil {
			m.fail("claim failed: " + msg.err.Error())
			return m, fetchCmd(m.api)
		}
		m.pendingPod = msg.pod
		m.flash("bash ready in " + msg.pod)
		return m, fetchCmd(m.api)
	case deletedMsg:
		if msg.err != nil {
			m.fail("destroy failed: " + msg.err.Error())
			return m, nil
		}
		switch {
		case msg.volumeGone:
			m.flash("destroyed sandbox " + msg.sandbox + " and volume " + msg.volume)
		case msg.volume != "":
			m.flash("destroyed sandbox " + msg.sandbox + ", volume " + msg.volume + " kept")
		default:
			m.flash("destroyed claim " + msg.claim + ", pool is restocking")
		}
		m.confirmDestroy = false
		return m, fetchCmd(m.api)
	case attachReadyMsg:
		if msg.err != nil {
			m.fail("session failed: " + msg.err.Error())
			return m, nil
		}
		if m.sessions == nil {
			m.sessions = map[string]bool{}
		}
		m.sessions[msg.pod] = true
		if len(msg.terms) > 0 {
			if m.windows == nil {
				m.windows = map[string][]v1.Terminal{}
			}
			m.windows[msg.pod] = msg.terms
		}
		m.dataRev++
		if b := m.selectedBox(); b != nil && b.Name == msg.pod && b.Claimed() {
			m.sidebarMode = paneShell
			m.focus = focusShell
			m.prefix = false
			m.flash("bash ready — C-b q or click sidebar to leave")
			cmd := m.watchShell()
			return m, cmd
		}
		return m, nil
	case windowCreatedMsg:
		if msg.err != nil {
			m.fail("new window failed: " + msg.err.Error())
			return m, nil
		}
		if m.sessions == nil {
			m.sessions = map[string]bool{}
		}
		if m.windows == nil {
			m.windows = map[string][]v1.Terminal{}
		}
		if m.activeWindow == nil {
			m.activeWindow = map[string]string{}
		}
		m.sessions[msg.pod] = true
		wins := append([]v1.Terminal(nil), m.podWindows(msg.pod)...)
		exists := false
		for _, w := range wins {
			if w.Address == msg.term.Address {
				exists = true
				break
			}
		}
		if !exists {
			wins = append(wins, msg.term)
		}
		m.windows[msg.pod] = wins
		m.dataRev++
		m.flash("opened window " + msg.term.Label)
		cmd := m.selectWindow(msg.pod, msg.term.Address)
		if b := m.selectedBox(); b != nil && b.Name == msg.pod && b.Claimed() {
			m.focus = focusShell
			m.prefix = false
		}
		return m, tea.Batch(cmd, fetchCmd(m.api))
	case windowKilledMsg:
		if msg.err != nil {
			m.fail("close window failed: " + msg.err.Error())
			return m, nil
		}
		delete(m.shellScrolls, shellScrollKey{pod: msg.pod, term: msg.term})
		wins := m.podWindows(msg.pod)
		next := make([]v1.Terminal, 0, len(wins))
		removedIdx := 0
		for i, w := range wins {
			if w.Address == msg.term {
				removedIdx = i
				continue
			}
			next = append(next, w)
		}
		if m.windows == nil {
			m.windows = map[string][]v1.Terminal{}
		}
		if len(next) == 0 {
			delete(m.windows, msg.pod)
			delete(m.sessions, msg.pod)
			delete(m.activeWindow, msg.pod)
			if m.selected == msg.pod {
				m.shellLines, m.shellPod, m.shellTerm = nil, "", ""
				m.shellW, m.shellH = 0, 0
				if m.focus == focusShell {
					m.focus = focusNav
					m.prefix = false
				}
			}
			m.dataRev++
			m.flash("closed last window in " + msg.pod)
			return m, fetchCmd(m.api)
		}
		m.windows[msg.pod] = next
		m.dataRev++
		m.flash("closed window")
		pick := next[clamp(removedIdx, 0, len(next)-1)].Address
		if m.activeWindow[msg.pod] == msg.term || m.activeWindow[msg.pod] == "" {
			return m, tea.Batch(m.selectWindow(msg.pod, pick), fetchCmd(m.api))
		}
		return m, fetchCmd(m.api)
	case checkoutMsg:
		return m.checkoutEvent(msg)
	case sentMsg:
		m.sending = false
		if msg.err != nil {
			m.fail("send failed: " + msg.err.Error())
			m.pending = nil
			m.pendingTerm = ""
			return m, nil
		}
		cmd := m.startDrain()
		return m, cmd
	}
	return m, nil
}

// applyShellMsg folds one screen answer into the shell's state. Rows are
// applied only when they are what the scroll state wants to show; the
// scrollback count is tracked either way. It reports an error answer, which
// leaves the retry to the next tick.
func (m *model) applyShellMsg(msg shellMsg) bool {
	if m.selected != msg.pod || (msg.term != "" && msg.term != m.activeTerm(msg.pod)) {
		return false
	}
	if msg.err != nil {
		if !msg.probe {
			m.dropShellRender()
		}
		return true
	}
	m.trackShellBack(msg)
	if !m.hidden && msg.lines != nil {
		m.showShellRender(msg)
	}
	return false
}

// dropShellRender forgets the screen on show.
func (m *model) dropShellRender() {
	m.shellLines, m.shellPod, m.shellTerm = nil, "", ""
	m.shellW, m.shellH = 0, 0
	m.shellShownPin = -1
}

// trackShellBack tracks the newest render's scrollback count so ED 3 (\x1b[3J)
// clears do not leave shellBack stuck above the server's actual scrollback.
func (m *model) trackShellBack(msg shellMsg) {
	if msg.lines == nil || msg.seq < m.shellBackSeq {
		return
	}
	m.shellBack = msg.back
	m.shellBackSeq = msg.seq
	if m.shellPinned && m.shellPin >= m.shellBack {
		m.shellPinned, m.shellPin = false, 0
		m.shellNeedRender = true
	}
}

// showShellRender puts a render on show if it answers where the view is.
func (m *model) showShellRender(msg shellMsg) {
	fresh := m.shellRenderFresh(msg.scroll, msg.back)
	// While a scroll move is pending, show a probe's scrolled rows right away
	// instead of freezing while live output grows scrollback; keep
	// shellNeedRender set so one follow-up probe locks onto the exact pin.
	pending := msg.probe && m.shellNeedRender && m.shellPinned && msg.scroll > 0
	if !fresh && !pending {
		return
	}
	m.shellLines, m.shellPod, m.shellTerm = msg.lines, msg.pod, msg.term
	m.shellShownPin = msg.back - msg.scroll
	if fresh {
		m.shellNeedRender = false
	}
}
