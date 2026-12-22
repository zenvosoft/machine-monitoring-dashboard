package handlers

import (
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/domain"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/web"
)

func (h *handler) machineList(c *web.Ctx) error {
	all, err := h.svc.Machines(false)
	if err != nil {
		return err
	}
	q := strings.ToLower(c.Query("q"))
	var list []domain.Machine
	for _, m := range all {
		if strings.Contains(strings.ToLower(m.Label()+" "+m.Area), q) {
			list = append(list, m)
		}
	}
	items, pager := web.Paginate(c, list, 50)
	return c.Render("machines", "Machines", struct {
		Q     string
		Rows  []domain.Machine
		Pager web.Pager
	}{c.Query("q"), items, pager})
}

var sourceOptions = []web.Option{
	{Value: domain.SourceSignals, Label: domain.SourceLabel(domain.SourceSignals)},
	{Value: domain.SourceCycles, Label: domain.SourceLabel(domain.SourceCycles)},
	{Value: domain.SourceMTC, Label: domain.SourceLabel(domain.SourceMTC)},
	{Value: domain.SourceManual, Label: domain.SourceLabel(domain.SourceManual)},
}

type machineForm struct {
	F       *web.Form
	ID      int64
	Sources []web.Option
}

func (h *handler) machineNew(c *web.Ctx) error {
	return c.Render("machine_form", "Add machine", machineForm{web.NewForm(map[string]string{
		"source": domain.SourceSignals, "silence_sec": "60", "idle_min": "10", "stop_min": "2", "active": "on"}), 0, sourceOptions})
}

func (h *handler) machineEdit(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	m, err := h.svc.Machine(id)
	if err != nil {
		return err
	}
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	cycle := ""
	if m.CycleSec > 0 {
		cycle = n(m.CycleSec)
	}
	f := web.NewForm(map[string]string{
		"version": n(m.Version), "code": m.Code, "name": m.Name, "area": m.Area, "source": m.Source, "silence_sec": n(m.SilenceSec),
		"cycle_sec": cycle, "idle_min": n(m.IdleMin), "stop_min": n(m.StopMin), "agent_url": m.AgentURL,
		"agent_name": m.AgentName, "active": web.Checked(m.Active),
	})
	return c.Render("machine_form", "Edit "+m.Code, machineForm{f, id, sourceOptions})
}

func (h *handler) machineSave(c *web.Ctx) error {
	f := c.Form()
	m := domain.Machine{
		Code:       f.Text("code", "Code", 30, true),
		Name:       f.Text("name", "Name", 80, false),
		Area:       f.Text("area", "Area", 60, false),
		Source:     f.Choice("source", "Source", sourceOptions, true),
		SilenceSec: f.Int("silence_sec", "Longest normal silence", 0, 86400, false),
		CycleSec:   f.Int("cycle_sec", "Normal cycle time", 0, 86400, false),
		IdleMin:    f.Int("idle_min", "Idle limit", 0, 1440, false),
		StopMin:    f.Int("stop_min", "Stop limit", 0, 1440, false),
		AgentURL:   f.Text("agent_url", "Agent address", 300, false),
		AgentName:  f.Text("agent_name", "Device name", 100, false),
		Active:     f.Bool("active"),
	}
	title := "Add machine"
	if c.R.PathValue("id") != "" {
		id, err := c.PathID()
		if err != nil {
			return err
		}
		old, err := h.svc.Machine(id)
		if err != nil {
			return err
		}
		m.ID, title = id, "Edit "+old.Code
		if f.Int("version", "Version", 1, 1<<60, true) != old.Version {
			f.Fail("version", "Someone else changed this machine. Reload the page and try again.")
		}
	}
	if strings.ContainsAny(m.Code, "/?#%") {
		f.Fail("code", "The code is part of web addresses, so it cannot contain / ? # or %.")
	}
	if f.OK() {
		id, err := h.svc.SaveMachine(c.Actor(), m)
		if err == nil {
			return c.Redirect(machinePath(id), "ok", "Machine saved.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("machine_form", title, machineForm{f, m.ID, sourceOptions})
}

func (h *handler) machineShow(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	v, err := h.svc.MachineDetail(id)
	if err != nil {
		return err
	}
	return c.Render("machine", v.Machine.Label(), struct {
		domain.MachineView
		Known3 []web.Option
	}{v, known})
}

// probe reads the MTConnect agent once and shows what it said. It changes
// nothing.
func (h *handler) probe(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	m, err := h.svc.Machine(id)
	if err != nil {
		return err
	}
	d := struct {
		Machine domain.Machine
		Polled  bool
		Reading domain.Reading
		Problem string
	}{Machine: m, Polled: m.Source == domain.SourceMTC}
	if d.Polled {
		if d.Reading, err = domain.ReadAgent(c.R.Context(), m); err != nil {
			d.Problem = err.Error()
		}
	}
	return c.Render("probe", "Test connection of "+m.Code, d)
}

// act runs an action from a small form on the machine page.
func (h *handler) act(c *web.Ctx, message string, do func(id int64, f *web.Form) error) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	if err := do(id, c.Form()); err != nil {
		return err
	}
	return c.Redirect(machinePath(id), "ok", message)
}

func (h *handler) manualState(c *web.Ctx) error {
	return h.act(c, "State recorded.", func(id int64, f *web.Form) error {
		state := f.Choice("state", "State", known, true)
		note := f.Text("note", "Note", 200, false)
		if !f.OK() {
			return formFault(f)
		}
		return h.svc.SetManual(c.Actor(), id, state, note)
	})
}

func (h *handler) take(c *web.Ctx) error {
	return h.act(c, "Everybody can now see that you look after this machine.", func(id int64, f *web.Form) error {
		note := f.Text("note", "Note", 200, false)
		if !f.OK() {
			return formFault(f)
		}
		return h.svc.Take(c.Actor(), id, note)
	})
}

type holdData struct {
	F       *web.Form
	Machine domain.Machine
}

func (h *handler) holdMachine(c *web.Ctx) (domain.Machine, error) {
	id, err := c.PathID()
	if err != nil {
		return domain.Machine{}, err
	}
	return h.svc.Machine(id)
}

func (h *handler) holdForm(c *web.Ctx) error {
	m, err := h.holdMachine(c)
	if err != nil {
		return err
	}
	now := time.Now()
	return c.Render("hold_form", "Plan time off for "+m.Code, holdData{web.NewForm(map[string]string{
		"start_at": web.FormatDateTime(now), "end_at": web.FormatDateTime(now.Add(2 * time.Hour))}), m})
}

func (h *handler) holdSave(c *web.Ctx) error {
	m, err := h.holdMachine(c)
	if err != nil {
		return err
	}
	f := c.Form()
	x := domain.Hold{
		MachineID: m.ID,
		StartAt:   f.DateTime("start_at", "Start", true).UTC(),
		EndAt:     f.DateTime("end_at", "End", true).UTC(),
		Reason:    f.Text("reason", "Reason", 100, true),
	}
	if f.OK() {
		err := h.svc.AddHold(c.Actor(), x)
		if err == nil {
			return c.Redirect(machinePath(m.ID), "ok", "Time off planned. It does not count in the utilisation.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("hold_form", "Plan time off for "+m.Code, holdData{f, m})
}

func (h *handler) holdEnd(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	machineID, err := h.svc.EndHold(c.Actor(), id)
	if err != nil {
		return err
	}
	return c.Redirect(machinePath(machineID), "ok", "Planned time off ended.")
}

type explainData struct {
	F      *web.Form
	Row    domain.PeriodRow
	States []web.Option
}

func (h *handler) explainForm(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	row, err := h.svc.Period(id)
	if err != nil {
		return err
	}
	return c.Render("explain", "Explain lost signal", explainData{web.NewForm(nil), row, known})
}

func (h *handler) explain(c *web.Ctx) error {
	id, err := c.PathID()
	if err != nil {
		return err
	}
	row, err := h.svc.Period(id)
	if err != nil {
		return err
	}
	f := c.Form()
	state := f.Choice("state", "State", known, true)
	note := f.Text("note", "How you know", 200, true)
	if f.OK() {
		machineID, err := h.svc.Explain(c.Actor(), id, state, note)
		if err == nil {
			return c.Redirect(machinePath(machineID), "ok", "Explanation saved. Reports now count this time.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("explain", "Explain lost signal", explainData{f, row, known})
}
