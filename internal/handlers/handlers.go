// Package handlers connects HTTP routes to the monitoring service.
package handlers

import (
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/domain"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/auth"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/fault"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/web"
)

type handler struct{ svc *domain.Service }

// Register adds every route of the application.
func Register(app *web.App, svc *domain.Service) {
	h := &handler{svc: svc}

	app.Page("GET /dashboard", auth.Viewer, h.dashboard)
	app.Page("GET /wall", auth.Viewer, h.wall)
	app.Page("GET /day", auth.Viewer, h.day)
	app.Page("GET /log", auth.Viewer, h.log)
	app.Page("GET /log.csv", auth.Viewer, h.logCSV)
	app.Page("GET /reports", auth.Viewer, h.report)
	app.Page("GET /reports.csv", auth.Viewer, h.reportCSV)

	app.Page("GET /machines", auth.Viewer, h.machineList)
	app.Page("GET /machines/new", auth.Supervisor, h.machineNew)
	app.Page("POST /machines/new", auth.Supervisor, h.machineSave)
	app.Page("GET /machines/{id}", auth.Viewer, h.machineShow)
	app.Page("GET /machines/{id}/edit", auth.Supervisor, h.machineEdit)
	app.Page("POST /machines/{id}/edit", auth.Supervisor, h.machineSave)
	app.Page("GET /machines/{id}/probe", auth.Supervisor, h.probe)
	app.Page("POST /machines/{id}/state", auth.Operator, h.manualState)
	app.Page("POST /machines/{id}/take", auth.Operator, h.take)
	app.Page("GET /machines/{id}/hold", auth.Operator, h.holdForm)
	app.Page("POST /machines/{id}/hold", auth.Operator, h.holdSave)
	app.Page("POST /holds/{id}/end", auth.Operator, h.holdEnd)
	app.Page("GET /periods/{id}/explain", auth.Supervisor, h.explainForm)
	app.Page("POST /periods/{id}/explain", auth.Supervisor, h.explain)

	app.Page("GET /settings", auth.Supervisor, h.settingsForm)
	app.Page("POST /settings", auth.Supervisor, h.settingsSave)

	h.registerAPI(app)
}

func machinePath(id int64) string { return fmt.Sprintf("/machines/%d", id) }

// formFault turns the errors of a small form into one message.
func formFault(f *web.Form) error {
	msgs := make([]string, 0, len(f.Errors))
	for _, m := range f.Errors {
		msgs = append(msgs, m)
	}
	sort.Strings(msgs)
	return fault.Invalid("", "%s", strings.Join(msgs, " "))
}

func queryForm(c *web.Ctx, names ...string) *web.Form {
	values := make(map[string]string, len(names))
	for _, n := range names {
		values[n] = c.Query(n)
	}
	return web.NewForm(values)
}

func today() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
}

// period reads the from and to dates of a filter. Both days are included and
// the returned end is exclusive.
func period(f *web.Form, days int) (from, to time.Time) {
	from, to = f.Date("from", "From", false), f.Date("to", "To", false)
	if to.IsZero() {
		to = today()
	}
	if from.IsZero() {
		from = to.AddDate(0, 0, 1-days)
	}
	if to.Before(from) {
		f.Fail("to", "The end date is before the start date.")
		to = from
	}
	if from.Before(to.AddDate(-1, 0, 0)) {
		f.Fail("from", "Choose at most one year.")
		from = to.AddDate(-1, 0, 0)
	}
	f.Values.Set("from", web.FormatDate(from))
	f.Values.Set("to", web.FormatDate(to))
	return from, to.AddDate(0, 0, 1)
}

func (h *handler) areaOptions() ([]web.Option, error) {
	areas, err := h.svc.Areas()
	out := make([]web.Option, 0, len(areas))
	for _, a := range areas {
		out = append(out, web.Option{Value: a, Label: a})
	}
	return out, err
}

func (h *handler) machineOptions() ([]web.Option, error) {
	list, err := h.svc.Machines(false)
	out := make([]web.Option, 0, len(list))
	for _, m := range list {
		out = append(out, web.Option{Value: web.IDString(m.ID), Label: m.Label()})
	}
	return out, err
}

type boardData struct {
	domain.Board
	F     *web.Form
	Areas []web.Option
}

func (h *handler) board(c *web.Ctx) (boardData, error) {
	d := boardData{F: queryForm(c, "area")}
	var err error
	if d.Areas, err = h.areaOptions(); err != nil {
		return d, err
	}
	d.Board, err = h.svc.Board(d.F.Get("area"))
	return d, err
}

func (h *handler) dashboard(c *web.Ctx) error {
	d, err := h.board(c)
	if err != nil {
		return err
	}
	return c.Render("dashboard", "Live board", d)
}

func (h *handler) wall(c *web.Ctx) error {
	d, err := h.board(c)
	if err != nil {
		return err
	}
	return c.Render("wall", "Wall view", d)
}

func (h *handler) day(c *web.Ctx) error {
	f := queryForm(c, "date", "area")
	day := f.Date("date", "Day", false)
	if day.IsZero() {
		day = today()
		f.Values.Set("date", web.FormatDate(day))
	}
	areas, err := h.areaOptions()
	if err != nil {
		return err
	}
	rows, err := h.svc.Day(day, f.Get("area"))
	if err != nil {
		return err
	}
	link := func(d time.Time) string {
		return "/day?" + url.Values{"date": {web.FormatDate(d)}, "area": {f.Get("area")}}.Encode()
	}
	next := ""
	if day.Before(today()) {
		next = link(day.AddDate(0, 0, 1))
	}
	return c.Render("day", "Day chart", struct {
		F        *web.Form
		Day      time.Time
		Areas    []web.Option
		Rows     []domain.DayRow
		Previous string
		Next     string
		Hours    []int
	}{f, day, areas, rows, link(day.AddDate(0, 0, -1)), next, []int{0, 3, 6, 9, 12, 15, 18, 21}})
}

var stateOptions = func() []web.Option {
	var out []web.Option
	for _, s := range domain.States {
		out = append(out, web.Option{Value: s, Label: domain.StateLabel(s)})
	}
	return out
}()

// known are the states a person may enter.
var known = []web.Option{
	{Value: domain.Running, Label: domain.StateLabel(domain.Running)},
	{Value: domain.Idle, Label: domain.StateLabel(domain.Idle)},
	{Value: domain.Stopped, Label: domain.StateLabel(domain.Stopped)},
}

type logData struct {
	F        *web.Form
	Machines []web.Option
	States   []web.Option
	Rows     []domain.PeriodRow
	Pager    web.Pager
	Export   string
}

func (h *handler) logRows(c *web.Ctx) (logData, error) {
	f := queryForm(c, "from", "to", "machine", "state", "q", "min")
	d := logData{F: f, States: stateOptions, Export: "/log.csv?" + c.R.URL.RawQuery}
	var err error
	if d.Machines, err = h.machineOptions(); err != nil {
		return d, err
	}
	var filter domain.LogFilter
	filter.From, filter.To = period(f, 2)
	filter.MachineID = f.ID("machine", "Machine", false)
	filter.State = f.Choice("state", "State", stateOptions, false)
	filter.Text = f.Text("q", "Text", 100, false)
	filter.MinLength = time.Duration(f.Int("min", "Minutes", 0, 100000, false)) * time.Minute
	d.Rows, err = h.svc.Log(filter)
	return d, err
}

func (h *handler) log(c *web.Ctx) error {
	d, err := h.logRows(c)
	if err != nil {
		return err
	}
	d.Rows, d.Pager = web.Paginate(c, d.Rows, 50)
	return c.Render("log", "State log", d)
}

const csvTime = "2006-01-02 15:04:05"

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(csvTime)
}

func minutes(d time.Duration) string {
	return web.FormatFloat(math.Round(d.Minutes()*100) / 100)
}

func (h *handler) logCSV(c *web.Ctx) error {
	d, err := h.logRows(c)
	if err != nil {
		return err
	}
	rows := make([][]string, 0, len(d.Rows))
	for _, r := range d.Rows {
		p := r.Period
		rows = append(rows, []string{r.Machine.Code, r.Machine.Name, r.Machine.Area, p.StateText(), stamp(p.StartAt), stamp(p.EndAt),
			minutes(p.Length()), p.Program, p.Message, p.TakenBy, stamp(p.TakenAt), p.TakenNote, p.ExplainedBy, p.ExplainNote})
	}
	return c.CSV("state-log.csv", []string{"Machine", "Name", "Area", "State", "Start", "End", "Minutes", "Program", "Alarm text",
		"Taken by", "Taken at", "Note", "Explained by", "Explanation"}, rows)
}

type reportData struct {
	F        *web.Form
	Areas    []web.Option
	Machines []web.Option
	Scopes   []web.Option
	R        domain.Report
	Days     []web.Point
	Hours    []web.Point
	Alarms   []web.Point
	Export   string
}

func figurePoints(list []domain.Figures) []web.Point {
	out := make([]web.Point, 0, len(list))
	for _, f := range list {
		if !f.Known() {
			out = append(out, web.Point{Label: f.Label, Text: "no data"})
			continue
		}
		out = append(out, web.Point{Label: f.Label, Value: f.Utilisation(), Text: web.FormatFloat(math.Round(f.Utilisation()*10)/10) + "%"})
	}
	return out
}

func (h *handler) reportPage(c *web.Ctx) (reportData, error) {
	f := queryForm(c, "from", "to", "machine", "area", "hours")
	d := reportData{F: f, Export: "/reports.csv?" + c.R.URL.RawQuery, Scopes: []web.Option{
		{Value: "work", Label: "Working hours"}, {Value: "all", Label: "All 24 hours"}}}
	var err error
	if d.Areas, err = h.areaOptions(); err != nil {
		return d, err
	}
	if d.Machines, err = h.machineOptions(); err != nil {
		return d, err
	}
	if f.Get("hours") == "" {
		f.Values.Set("hours", "work")
	}
	var filter domain.ReportFilter
	filter.From, filter.To = period(f, 7)
	filter.MachineID = f.ID("machine", "Machine", false)
	filter.Area = f.Get("area")
	filter.AllHours = f.Choice("hours", "Hours", d.Scopes, true) == "all"
	if d.R, err = h.svc.Report(filter); err != nil {
		return d, err
	}
	d.Days, d.Hours = figurePoints(d.R.Days), figurePoints(d.R.Hours)
	for i, a := range d.R.Alarms {
		if i == 10 {
			break
		}
		d.Alarms = append(d.Alarms, web.Point{Label: a.Text, Value: a.Time.Minutes(), Text: fmt.Sprintf("%s (%d)", web.Duration(a.Time), a.Stops)})
	}
	return d, nil
}

func (h *handler) report(c *web.Ctx) error {
	d, err := h.reportPage(c)
	if err != nil {
		return err
	}
	return c.Render("reports", "Utilisation report", d)
}

func (h *handler) reportCSV(c *web.Ctx) error {
	d, err := h.reportPage(c)
	if err != nil {
		return err
	}
	var rows [][]string
	add := func(kind string, list []domain.Figures) {
		for _, f := range list {
			util, cover := "", ""
			if f.Known() {
				util = web.FormatFloat(math.Round(f.Utilisation()*10) / 10)
			}
			if f.Measured()+f.Offline > 0 {
				cover = web.FormatFloat(math.Round(f.Coverage()*10) / 10)
			}
			rows = append(rows, []string{kind, f.Label, minutes(f.Running), minutes(f.Idle), minutes(f.Stopped), minutes(f.Offline),
				minutes(f.Planned), util, cover, strconv.Itoa(f.Stops), minutes(f.BetweenStops()), minutes(f.MeanStop()), strconv.FormatInt(f.Parts, 10)})
		}
	}
	add("Total", []domain.Figures{d.R.Total})
	add("Machine", d.R.Machines)
	add("Day", d.R.Days)
	add("Hour", d.R.Hours)
	return c.CSV("utilisation.csv", []string{"Group", "Name", "Running min", "Idle min", "Stopped min", "No signal min", "Planned off min",
		"Utilisation %", "Coverage %", "Stops", "Mean time between stops min", "Mean stop min", "Parts"}, rows)
}

var weekdays = []int{1, 2, 3, 4, 5, 6, 0}

type hourField struct{ Name, Label string }

type settingsData struct {
	F    *web.Form
	Days []hourField
}

func newSettingsData(f *web.Form) settingsData {
	d := settingsData{F: f}
	for _, day := range weekdays {
		d.Days = append(d.Days, hourField{domain.HoursField(day), time.Weekday(day).String()})
	}
	return d
}

func (h *handler) settingsForm(c *web.Ctx) error {
	v, err := h.svc.Settings()
	if err != nil {
		return err
	}
	values := map[string]string{"site": v.Site, "poll_sec": strconv.FormatInt(v.PollSec, 10), "keep_days": strconv.FormatInt(v.KeepDays, 10)}
	for day, text := range v.Hours {
		values[domain.HoursField(day)] = text
	}
	return c.Render("settings", "Working hours and rules", newSettingsData(web.NewForm(values)))
}

func (h *handler) settingsSave(c *web.Ctx) error {
	f := c.Form()
	v := domain.Settings{
		Site:     f.Text("site", "Site name", 80, false),
		PollSec:  f.Int("poll_sec", "Seconds between readings", 2, 60, true),
		KeepDays: f.Int("keep_days", "Days of history", 31, 1100, true),
		Hours:    make([]string, 7),
	}
	for day := range v.Hours {
		v.Hours[day] = f.Text(domain.HoursField(day), time.Weekday(day).String(), 100, false)
	}
	if f.OK() {
		err := h.svc.SaveSettings(c.Actor(), v)
		if err == nil {
			return c.Redirect("/settings", "ok", "Saved. Reports now use these working hours, also for past days.")
		}
		if !f.Absorb(err) {
			return err
		}
	}
	return c.RenderInvalid("settings", "Working hours and rules", newSettingsData(f))
}
