package domain

import (
	"sort"
	"strings"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/audit"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

// boardStrip is the length of the coloured strip on the board.
const boardStrip = 8 * time.Hour

// Seg is one coloured part of a time strip, in percent of its width.
type Seg struct {
	State string // a state, or "planned" for planned time off
	Left  float64
	Width float64
	Title string
}

// strip draws periods and planned time off between two moments.
func strip(periods []Period, holds []Hold, from, to, now time.Time) []Seg {
	total := to.Sub(from)
	if total <= 0 {
		return nil
	}
	var out []Seg
	add := func(state, title string, start, end time.Time) {
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if !end.After(start) {
			return
		}
		out = append(out, Seg{State: state, Title: title,
			Left: float64(start.Sub(from)) / float64(total) * 100, Width: float64(end.Sub(start)) / float64(total) * 100})
	}
	span := func(a, b time.Time) string {
		return a.Local().Format("15:04") + " to " + b.Local().Format("15:04")
	}
	for _, p := range periods {
		end := endOr(p.EndAt, now)
		title := p.StateText() + ", " + span(p.StartAt, end)
		if p.Message != "" {
			title += ", " + p.Message
		}
		add(p.State, title, p.StartAt, end)
	}
	for _, h := range holds {
		add("planned", "Planned time off, "+span(h.StartAt, h.EndAt)+", "+h.Reason, h.StartAt, h.EndAt)
	}
	return out
}

// Tile is one machine on the board.
type Tile struct {
	Machine   Machine
	Known     bool // at least one signal was received
	Now       Period
	Status    Status
	LastSeen  time.Time
	Hold      Hold // current planned time off
	Held      bool
	Attention bool
	Today     Figures // since midnight, all hours
	Strip     []Seg
}

// StateKey is the state for style classes.
func (t Tile) StateKey() string {
	switch {
	case !t.Known:
		return "new"
	case t.Held && t.Now.State != Running:
		return "planned"
	}
	return t.Now.State
}

// StateText is the state in words.
func (t Tile) StateText() string {
	if t.Held && t.Known && t.Now.State != Running {
		return "Planned off"
	}
	if !t.Known {
		return StateLabel("")
	}
	return t.Now.StateText()
}

// Taken reports whether somebody looks after the problem.
func (t Tile) Taken() bool { return t.Now.TakenBy != "" }

// Board is everything on the live board.
type Board struct {
	Site      string
	Tiles     []Tile
	Attention []Tile // longest first, problems nobody looks after before the others
	Running   int
	Idle      int
	Stopped   int
	Offline   int
	Planned   int
	New       int
}

// Percent is the share of machines that run now.
func (b Board) Percent() float64 {
	if len(b.Tiles) == 0 {
		return 0
	}
	return float64(b.Running) / float64(len(b.Tiles)) * 100
}

// history holds the periods, holds and output of machines since a moment.
type history struct {
	periods map[int64][]Period
	holds   map[int64][]Hold
	outputs map[int64][]Output
}

// history loads records that touch [from, to), sorted by start.
func (s *Service) history(tx *store.Tx, from, to time.Time, machineID int64) history {
	h := history{map[int64][]Period{}, map[int64][]Hold{}, map[int64][]Output{}}
	want := func(id int64) bool { return machineID == 0 || id == machineID }
	for _, p := range s.periods.List(tx, func(p Period) bool {
		return want(p.MachineID) && p.StartAt.Before(to) && (p.Open() || p.EndAt.After(from))
	}) {
		h.periods[p.MachineID] = append(h.periods[p.MachineID], p)
	}
	for _, list := range h.periods {
		sort.SliceStable(list, func(i, j int) bool { return list[i].StartAt.Before(list[j].StartAt) })
	}
	for _, x := range s.holds.List(tx, func(x Hold) bool { return want(x.MachineID) && x.StartAt.Before(to) && x.EndAt.After(from) }) {
		h.holds[x.MachineID] = append(h.holds[x.MachineID], x)
	}
	for _, o := range s.outputs.List(tx, func(o Output) bool {
		return want(o.MachineID) && o.Hour.Add(time.Hour).After(from) && o.Hour.Before(to)
	}) {
		h.outputs[o.MachineID] = append(h.outputs[o.MachineID], o)
	}
	return h
}

func midnight(t time.Time) time.Time {
	t = t.Local()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func (s *Service) tile(tx *store.Tx, m Machine, h history, now time.Time) Tile {
	t := Tile{Machine: m, Status: s.status(tx, m.ID)}
	t.LastSeen = s.lastSeen(t.Status)
	for _, p := range h.periods[m.ID] {
		if p.Open() {
			t.Known, t.Now = true, p
		}
	}
	for _, x := range h.holds[m.ID] {
		if x.ActiveAt(now) {
			t.Held, t.Hold = true, x
		}
	}
	if t.Known && !t.Held && t.Now.State != Running {
		t.Attention = now.Sub(t.Now.StartAt) >= m.limit(t.Now.State)
	}
	day := midnight(now)
	t.Today = measure(h.periods[m.ID], h.holds[m.ID], h.outputs[m.ID], []span{{day, now}}, now, nil)
	t.Strip = strip(h.periods[m.ID], h.holds[m.ID], now.Add(-boardStrip), now, now)
	return t
}

// Board returns every machine in use as it is now.
func (s *Service) Board(area string) (Board, error) {
	now := time.Now().UTC()
	var b Board
	err := s.db.View(func(tx *store.Tx) error {
		b.Site = s.rules(tx).Site
		from := now.Add(-boardStrip)
		if day := midnight(now); day.Before(from) {
			from = day
		}
		h := s.history(tx, from, now.Add(time.Second), 0)
		for _, m := range byCode(s.machines.List(tx, func(m Machine) bool { return m.Active && (area == "" || same(m.Area, area)) })) {
			t := s.tile(tx, m, h, now)
			switch t.StateKey() {
			case Running:
				b.Running++
			case Idle:
				b.Idle++
			case Stopped:
				b.Stopped++
			case Offline:
				b.Offline++
			case "planned":
				b.Planned++
			default:
				b.New++
			}
			b.Tiles = append(b.Tiles, t)
			if t.Attention {
				b.Attention = append(b.Attention, t)
			}
		}
		return nil
	})
	sort.SliceStable(b.Attention, func(i, j int) bool {
		x, y := b.Attention[i], b.Attention[j]
		if x.Taken() != y.Taken() {
			return !x.Taken()
		}
		return x.Now.StartAt.Before(y.Now.StartAt)
	})
	return b, err
}

// MachineView is everything on a machine page.
type MachineView struct {
	Tile
	Day     []Seg // last 24 hours
	DayFrom time.Time
	Recent  []Period // newest first
	Holds   []Hold   // current and coming
	History []audit.Entry
}

// MachineDetail loads a machine page.
func (s *Service) MachineDetail(id int64) (MachineView, error) {
	now := time.Now().UTC()
	var v MachineView
	err := s.db.View(func(tx *store.Tx) error {
		m, err := s.machines.Get(tx, id)
		if err != nil {
			return err
		}
		v.DayFrom = now.Add(-24 * time.Hour)
		h := s.history(tx, now.Add(-7*24*time.Hour), now.Add(time.Second), id)
		v.Tile = s.tile(tx, m, h, now)
		v.Day = strip(h.periods[id], h.holds[id], v.DayFrom, now, now)
		list := h.periods[id]
		for i := len(list) - 1; i >= 0 && len(v.Recent) < 20; i-- {
			v.Recent = append(v.Recent, list[i])
		}
		v.Holds = s.holds.List(tx, func(x Hold) bool { return x.MachineID == id && x.EndAt.After(now) })
		sort.SliceStable(v.Holds, func(i, j int) bool { return v.Holds[i].StartAt.Before(v.Holds[j].StartAt) })
		v.History = s.log.For(tx, "machine", id)
		if len(v.History) > 20 {
			v.History = v.History[:20]
		}
		return nil
	})
	return v, err
}

// PeriodRow is a period in the state log.
type PeriodRow struct {
	Period  Period
	Machine Machine
}

// LogFilter selects periods that touch [From, To).
type LogFilter struct {
	From, To  time.Time
	MachineID int64
	State     string
	Text      string
	MinLength time.Duration
}

// Log lists periods, newest first.
func (s *Service) Log(f LogFilter) ([]PeriodRow, error) {
	var out []PeriodRow
	text := strings.ToLower(f.Text)
	err := s.db.View(func(tx *store.Tx) error {
		machines := map[int64]Machine{}
		for _, m := range s.machines.List(tx, nil) {
			machines[m.ID] = m
		}
		for id, list := range s.history(tx, f.From, f.To, f.MachineID).periods {
			for _, p := range list {
				if (f.State != "" && p.State != f.State) || p.Length() < f.MinLength ||
					!strings.Contains(strings.ToLower(p.Message+" "+p.Program+" "+p.TakenNote+" "+p.ExplainNote), text) {
					continue
				}
				out = append(out, PeriodRow{p, machines[id]})
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Period, out[j].Period
		if !a.StartAt.Equal(b.StartAt) {
			return a.StartAt.After(b.StartAt)
		}
		return a.ID > b.ID
	})
	return out, err
}

// Period returns one period with its machine.
func (s *Service) Period(id int64) (PeriodRow, error) {
	var row PeriodRow
	err := s.db.View(func(tx *store.Tx) error {
		var err error
		if row.Period, err = s.periods.Get(tx, id); err != nil {
			return err
		}
		row.Machine, err = s.machines.Get(tx, row.Period.MachineID)
		return err
	})
	return row, err
}

// DayRow is one machine on the day chart.
type DayRow struct {
	Machine Machine
	Strip   []Seg
	Figures Figures
}

// Day draws one local calendar day of every machine.
func (s *Service) Day(day time.Time, area string) ([]DayRow, error) {
	now := time.Now().UTC()
	from := midnight(day)
	to := from.AddDate(0, 0, 1)
	var out []DayRow
	err := s.db.View(func(tx *store.Tx) error {
		h := s.history(tx, from, to, 0)
		for _, m := range byCode(s.machines.List(tx, func(m Machine) bool { return area == "" || same(m.Area, area) })) {
			if !m.Active && len(h.periods[m.ID]) == 0 {
				continue
			}
			out = append(out, DayRow{Machine: m, Strip: strip(h.periods[m.ID], h.holds[m.ID], from, to, now),
				Figures: measure(h.periods[m.ID], h.holds[m.ID], h.outputs[m.ID], []span{{from, to}}, now, nil)})
		}
		return nil
	})
	return out, err
}
