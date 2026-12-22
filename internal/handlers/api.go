package handlers

import (
	"math"
	"net/http"
	"time"
	"unicode/utf8"

	"zenvosoft.com/machine-monitoring-dashboard/internal/domain"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/auth"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/fault"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/web"
)

func (h *handler) registerAPI(app *web.App) {
	app.API("POST /api/v1/signals", auth.Operator, h.apiSignal)
	app.API("POST /api/v1/cycles", auth.Operator, h.apiCycle)
	app.API("GET /api/v1/machines", auth.Viewer, h.apiMachines)
	app.API("GET /api/v1/machines/{code}/log", auth.Viewer, h.apiLog)
	app.API("GET /api/v1/utilisation", auth.Viewer, h.apiUtilisation)
}

func outcome(c *web.Ctx, o domain.Outcome) error {
	return c.JSON(http.StatusOK, map[string]any{
		"machine": o.Machine.Code, "state": o.State, "since": o.Since, "changed": o.Changed, "parts_added": o.Parts})
}

// apiSignal receives the state of a machine.
func (h *handler) apiSignal(c *web.Ctx) error {
	var in struct {
		Machine string         `json:"machine"`
		State   string         `json:"state"`
		Lights  *domain.Lights `json:"lights"`
		Program string         `json:"program"`
		Mode    string         `json:"mode"`
		Message string         `json:"message"`
		Counter *int64         `json:"counter"`
		At      time.Time      `json:"at"`
	}
	if err := c.ReadJSON(&in); err != nil {
		return err
	}
	if utf8.RuneCountInString(in.Program) > 100 || utf8.RuneCountInString(in.Mode) > 40 || utf8.RuneCountInString(in.Message) > 200 {
		return fault.Invalid("", "program may have 100 characters, mode 40 and message 200.")
	}
	o, err := h.svc.Signal(in.Machine, domain.Signal{State: in.State, Lights: in.Lights, Program: in.Program, Mode: in.Mode,
		Message: in.Message, Counter: in.Counter, At: in.At})
	if err != nil {
		return err
	}
	return outcome(c, o)
}

// apiCycle receives the end of a cycle.
func (h *handler) apiCycle(c *web.Ctx) error {
	in := struct {
		Machine string    `json:"machine"`
		Parts   int64     `json:"parts"`
		At      time.Time `json:"at"`
	}{Parts: 1}
	if err := c.ReadJSON(&in); err != nil {
		return err
	}
	o, err := h.svc.Cycle(in.Machine, in.Parts, in.At)
	if err != nil {
		return err
	}
	return outcome(c, o)
}

type figuresJSON struct {
	Name            string   `json:"name,omitempty"`
	RunningSeconds  int64    `json:"running_seconds"`
	IdleSeconds     int64    `json:"idle_seconds"`
	StoppedSeconds  int64    `json:"stopped_seconds"`
	NoSignalSeconds int64    `json:"no_signal_seconds"`
	PlannedSeconds  int64    `json:"planned_off_seconds"`
	Utilisation     *float64 `json:"utilisation"` // null without measured time
	Stops           int      `json:"stops"`
	Parts           int64    `json:"parts"`
}

func toJSON(f domain.Figures) figuresJSON {
	out := figuresJSON{Name: f.Label, RunningSeconds: int64(f.Running.Seconds()), IdleSeconds: int64(f.Idle.Seconds()),
		StoppedSeconds: int64(f.Stopped.Seconds()), NoSignalSeconds: int64(f.Offline.Seconds()), PlannedSeconds: int64(f.Planned.Seconds()),
		Stops: f.Stops, Parts: f.Parts}
	if f.Known() {
		v := math.Round(f.Utilisation()*10) / 10
		out.Utilisation = &v
	}
	return out
}

func moment(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// apiMachines returns the live board.
func (h *handler) apiMachines(c *web.Ctx) error {
	b, err := h.svc.Board(c.Query("area"))
	if err != nil {
		return err
	}
	type row struct {
		Machine   string      `json:"machine"`
		Name      string      `json:"name"`
		Area      string      `json:"area"`
		State     string      `json:"state"` // empty before the first signal
		Since     *time.Time  `json:"since"`
		LastSeen  *time.Time  `json:"last_signal"`
		Program   string      `json:"program"`
		Message   string      `json:"message"`
		Planned   string      `json:"planned_off"`
		Attention bool        `json:"needs_attention"`
		TakenBy   string      `json:"taken_by"`
		Today     figuresJSON `json:"today"`
	}
	out := make([]row, 0, len(b.Tiles))
	for _, t := range b.Tiles {
		out = append(out, row{Machine: t.Machine.Code, Name: t.Machine.Name, Area: t.Machine.Area, State: t.Now.State, Since: moment(t.Now.StartAt),
			LastSeen: moment(t.LastSeen), Program: t.Status.Program, Message: t.Now.Message, Planned: t.Hold.Reason,
			Attention: t.Attention, TakenBy: t.Now.TakenBy, Today: toJSON(t.Today)})
	}
	return c.JSON(http.StatusOK, map[string]any{"machines": out})
}

// apiPeriod reads from and to as dates. Both days are included.
func apiPeriod(c *web.Ctx, days int) (from, to time.Time, err error) {
	f := queryForm(c, "from", "to")
	if from, to = period(f, days); !f.OK() {
		err = formFault(f)
	}
	return from, to, err
}

// apiLog returns the periods of one machine, newest first.
func (h *handler) apiLog(c *web.Ctx) error {
	from, to, err := apiPeriod(c, 1)
	if err != nil {
		return err
	}
	m, err := h.machineByCode(c.R.PathValue("code"))
	if err != nil {
		return err
	}
	rows, err := h.svc.Log(domain.LogFilter{From: from, To: to, MachineID: m.ID})
	if err != nil {
		return err
	}
	type entry struct {
		State     string     `json:"state"`
		Start     time.Time  `json:"start"`
		End       *time.Time `json:"end"` // null while the state lasts
		Seconds   int64      `json:"seconds"`
		Program   string     `json:"program"`
		Message   string     `json:"message"`
		Explained bool       `json:"explained"`
	}
	out := make([]entry, 0, len(rows))
	for _, r := range rows {
		p := r.Period
		out = append(out, entry{p.State, p.StartAt, moment(p.EndAt), int64(p.Length().Seconds()), p.Program, p.Message, p.ExplainedBy != ""})
	}
	return c.JSON(http.StatusOK, map[string]any{"machine": m.Code, "periods": out})
}

func (h *handler) machineByCode(code string) (domain.Machine, error) {
	list, err := h.svc.Machines(false)
	if err != nil {
		return domain.Machine{}, err
	}
	for _, m := range list {
		if m.Code == code {
			return m, nil
		}
	}
	return domain.Machine{}, store.ErrNotFound
}

// apiUtilisation returns the report. hours=all counts all 24 hours.
func (h *handler) apiUtilisation(c *web.Ctx) error {
	from, to, err := apiPeriod(c, 7)
	if err != nil {
		return err
	}
	rep, err := h.svc.Report(domain.ReportFilter{From: from, To: to, Area: c.Query("area"), AllHours: c.Query("hours") == "all"})
	if err != nil {
		return err
	}
	all := func(list []domain.Figures) []figuresJSON {
		out := make([]figuresJSON, 0, len(list))
		for _, f := range list {
			out = append(out, toJSON(f))
		}
		return out
	}
	return c.JSON(http.StatusOK, map[string]any{"from": web.FormatDate(from), "to": web.FormatDate(to.AddDate(0, 0, -1)),
		"total": toJSON(rep.Total), "machines": all(rep.Machines), "days": all(rep.Days)})
}
