package tui

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/attrition-tech/arkex/internal/config"
	"github.com/attrition-tech/arkex/internal/provider"
)

func (m *model) effortLabel() string {
	if m.connection.Agent == nil || m.connection.Agent.Model == nil {
		return ""
	}
	level := m.connection.Agent.Model.Ref.Thinking
	if level == "" {
		return "Default"
	}
	return strings.ToUpper(level[:1]) + level[1:]
}

func effortItems(m *model) []paletteItem {
	if m.connection.Agent == nil || m.connection.Agent.Model == nil {
		return []paletteItem{{title: "Connect a model first", cmd: "/connections"}}
	}
	ref := m.connection.Agent.Model.Ref
	levels, def, source := provider.ReasoningControls(ref)
	detail := source
	if def != "" {
		detail = "default: " + def + " · " + detail
	}
	if len(levels) > 0 && !slices.Contains(levels, "off") && !ref.Model.ReasoningChecked {
		detail = "always on · " + detail
	}
	items := []paletteItem{{title: "Default", cmd: "/effort default", detail: detail}}
	for _, level := range levels {
		items = append(items, paletteItem{title: strings.ToUpper(level[:1]) + level[1:], cmd: "/effort " + level})
	}
	for i := range items {
		if (i == 0 && ref.Thinking == "") || (i > 0 && levels[i-1] == ref.Thinking) {
			items[i].hint = "selected"
		}
	}
	if m.reasoningJobs[ref.ConnID] != nil {
		items[0].detail = "Discovering options automatically · keep chatting"
	}
	if m.running {
		items[0].detail = "Stop the current run before changing reasoning."
	}
	return items
}

func (m *model) setEffort(level string) {
	if m.running {
		m.appendSystem("cannot change reasoning while working; stop the run first")
	} else if m.connection.Agent == nil || m.connection.Agent.Model == nil {
		m.appendSystem("connect a model first with /connections")
	} else {
		if level == "default" {
			level = ""
		}
		if err := m.connection.Agent.Model.SetThinking(level); err != nil {
			m.appendSystem(err.Error())
		} else {
			m.connection.Name = m.connection.Agent.Model.Ref.String()
			if level != "" {
				m.connection.Name += ":" + level
			}
			m.saveSession()
			m.flash("reasoning: " + m.effortLabel() + " · applies to the next request")
		}
	}
	m.refresh()
}

type reasoningJob struct{ cancel context.CancelFunc }

type reasoningUpdatedMsg struct {
	job      *reasoningJob
	previous config.ModelRef
	model    config.Model
}

type reasoningDoneMsg struct {
	id      string
	job     *reasoningJob
	updates []reasoningUpdatedMsg
	err     error
}

// An empty id refreshes the active connection. Saving another connection
// passes its id explicitly, so discovery covers all its models, not just the
// one currently selected. The worker only touches snapshots and the config.
func (m *model) refreshReasoning(id string) tea.Cmd {
	if id == "" && m.connection.Agent != nil && m.connection.Agent.Model != nil {
		if m.connection.Agent.Model.Ref.Conn.Kind == config.KindSubscription {
			return nil
		}
		id = m.connection.Agent.Model.Ref.ConnID
	}
	if id == "" || m.o.ConfigPath == "" || m.reasoningJobs[id] != nil {
		return nil
	}
	if m.reasoningJobs == nil {
		m.reasoningJobs = map[string]*reasoningJob{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &reasoningJob{cancel: cancel}
	m.reasoningJobs[id] = job
	path, send := m.o.ConfigPath, m.send
	return func() tea.Msg {
		defer cancel()
		var updates []reasoningUpdatedMsg
		err := provider.RefreshReasoning(ctx, path, id, "", func(ref config.ModelRef, md config.Model) {
			msg := reasoningUpdatedMsg{job: job, previous: ref, model: md}
			updates = append(updates, msg)
			if send != nil {
				send(msg)
			}
		})
		return reasoningDoneMsg{id: id, job: job, updates: updates, err: err}
	}
}

func (m *model) cancelReasoning(id string) {
	if job := m.reasoningJobs[id]; job != nil {
		job.cancel()
		delete(m.reasoningJobs, id)
	}
	m.pendingReasoning = slices.DeleteFunc(m.pendingReasoning, func(msg reasoningUpdatedMsg) bool {
		return msg.previous.ConnID == id
	})
}

func (m *model) reasoningUpdated(msg reasoningUpdatedMsg) {
	if m.running {
		m.pendingReasoning = append(m.pendingReasoning, msg)
		return
	}
	if m.connection.Agent == nil || m.connection.Agent.Model == nil {
		return
	}
	mdl := m.connection.Agent.Model
	if mdl.Ref.String() != msg.previous.String() {
		return
	}
	previous, current := msg.previous.Conn, mdl.Ref.Conn
	previous.Models, current.Models = nil, nil
	if !reflect.DeepEqual(previous, current) || !reflect.DeepEqual(msg.previous.Model.Compat.ExtraBody, mdl.Ref.Model.Compat.ExtraBody) {
		return // reconnect before applying metadata from different request settings
	}
	next := *mdl
	// Keep context limits learned by the active agent while discovery ran.
	next.Ref.Model.ReasoningLevels = msg.model.ReasoningLevels
	next.Ref.Model.ReasoningDefault = msg.model.ReasoningDefault
	next.Ref.Model.ReasoningChecked = msg.model.ReasoningChecked
	next.Ref.Model.ReasoningRefreshAfter = msg.model.ReasoningRefreshAfter
	next.Ref.Model.ReasoningFingerprint = msg.model.ReasoningFingerprint
	next.Ref.Model.Compat.Thinking = msg.model.Compat.Thinking
	if err := next.SetThinking(mdl.Ref.Thinking); err != nil {
		if err := next.SetThinking(""); err != nil {
			return
		}
		m.flash("Previous effort is no longer available · using provider default")
	}
	changed := next.Ref.Thinking != mdl.Ref.Thinking
	mdl.Ref, mdl.Opts = next.Ref, next.Opts
	if changed {
		m.connection.Name = next.Ref.String()
		m.saveSession()
	}
	m.refreshEffortPalette()
	m.refresh()
}

func (m *model) finishPendingReasoning() {
	updates := m.pendingReasoning
	m.pendingReasoning = nil
	for _, msg := range updates {
		m.reasoningUpdated(msg)
	}
}

func (m *model) reasoningDone(msg reasoningDoneMsg) {
	if m.reasoningJobs[msg.id] != msg.job {
		return
	}
	delete(m.reasoningJobs, msg.id)
	for _, update := range msg.updates {
		m.reasoningUpdated(update)
	}
	if msg.err != nil && !errors.Is(msg.err, context.Canceled) {
		m.flash("Reasoning discovery unavailable · kept settings; will retry automatically")
	}
	m.refreshEffortPalette()
}

func (m *model) refreshEffortPalette() {
	if m.pal == nil || m.pal.level().title != "Reasoning effort" {
		return
	}
	p := m.pal
	selected := ""
	if p.sel < len(p.view) {
		selected = p.view[p.sel].cmd
	}
	p.levels[len(p.levels)-1].items = effortItems(m)
	p.filter()
	p.sel = 0
	for i, item := range p.view {
		if item.cmd == selected {
			p.sel = i
		}
	}
}
