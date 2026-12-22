package domain

import (
	"sort"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

type span struct{ start, end time.Time }

// union sorts spans and joins those that touch or overlap.
func union(in []span) []span {
	sorted := append([]span(nil), in...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].start.Before(sorted[j].start) })
	var out []span
	for _, x := range sorted {
		if n := len(out); n > 0 && !x.start.After(out[n-1].end) {
			if x.end.After(out[n-1].end) {
				out[n-1].end = x.end
			}
			continue
		}
		out = append(out, x)
	}
	return out
}

// clip returns the parts of [start, end) that lie in spans made by union.
func clip(spans []span, start, end time.Time) []span {
	var out []span
	first := sort.Search(len(spans), func(i int) bool { return spans[i].end.After(start) })
	for _, x := range spans[first:] {
		if !x.start.Before(end) {
			break
		}
		if x.start.Before(start) {
			x.start = start
		}
		if x.end.After(end) {
			x.end = end
		}
		if x.end.After(x.start) {
			out = append(out, x)
		}
	}
	return out
}

func length(spans []span) time.Duration {
	var sum time.Duration
	for _, x := range spans {
		sum += x.end.Sub(x.start)
	}
	return sum
}

// Figures is how the time of a machine was spent.
//
//	measured    = running + idle + stopped
//	utilisation = running / measured x 100
//	coverage    = measured / (measured + no signal) x 100
//	mean time between stops = running / number of stops
//	mean stop time          = stopped / number of stops
//
// Planned time off is taken out of idle, stopped and no signal. Running time
// always counts. Sums are added up before any division, so totals of several
// machines or days are never averages of percentages.
type Figures struct {
	Label     string
	MachineID int64
	Running   time.Duration
	Idle      time.Duration
	Stopped   time.Duration
	Offline   time.Duration
	Planned   time.Duration
	Stops     int // stops that began in the time covered
	Parts     int64
}

func (f *Figures) add(o Figures) {
	f.Running += o.Running
	f.Idle += o.Idle
	f.Stopped += o.Stopped
	f.Offline += o.Offline
	f.Planned += o.Planned
	f.Stops += o.Stops
	f.Parts += o.Parts
}

func (f *Figures) addTime(state string, d time.Duration) {
	switch state {
	case Running:
		f.Running += d
	case Idle:
		f.Idle += d
	case Stopped:
		f.Stopped += d
	case Offline:
		f.Offline += d
	}
}

func percent(part, whole time.Duration) float64 {
	if whole <= 0 {
		return 0
	}
	return float64(part) / float64(whole) * 100
}

// Measured is the time with a known state.
func (f Figures) Measured() time.Duration { return f.Running + f.Idle + f.Stopped }

// Known reports whether there is any time to judge.
func (f Figures) Known() bool { return f.Measured() > 0 }

// Utilisation in percent of the measured time.
func (f Figures) Utilisation() float64 { return percent(f.Running, f.Measured()) }

// Coverage is how much of the time the state was known, in percent.
func (f Figures) Coverage() float64 { return percent(f.Measured(), f.Measured()+f.Offline) }

// Share is a time in percent of the measured time.
func (f Figures) Share(d time.Duration) float64 { return percent(d, f.Measured()) }

// BetweenStops is the mean running time between stops.
func (f Figures) BetweenStops() time.Duration {
	if f.Stops == 0 {
		return 0
	}
	return f.Running / time.Duration(f.Stops)
}

// MeanStop is the mean length of a stop.
func (f Figures) MeanStop() time.Duration {
	if f.Stops == 0 {
		return 0
	}
	return f.Stopped / time.Duration(f.Stops)
}

// measure sums the time of one machine inside the windows, which must come
// from union. each, if given, receives the time in pieces that never cross a
// clock hour.
func measure(periods []Period, holds []Hold, outputs []Output, windows []span, now time.Time, each func(hour time.Time, f Figures)) Figures {
	var total Figures
	off := make([]span, 0, len(holds))
	for _, h := range holds {
		off = append(off, span{h.StartAt, h.EndAt})
	}
	off = union(off)
	emit := func(at time.Time, f Figures) {
		total.add(f)
		if each != nil {
			each(hourOf(at), f)
		}
	}
	for _, p := range periods {
		end := endOr(p.EndAt, now)
		for _, w := range clip(windows, p.StartAt, end) {
			if p.State == Stopped && w.start.Equal(p.StartAt) && len(clip(off, w.start, w.start.Add(1))) == 0 {
				emit(w.start, Figures{Stops: 1})
			}
			for a := w.start; a.Before(w.end); {
				b := w.end
				if each != nil {
					if next := hourOf(a).Add(time.Hour); next.Before(b) {
						b = next
					}
				}
				var f Figures
				if p.State != Running {
					f.Planned = length(clip(off, a, b))
				}
				f.addTime(p.State, b.Sub(a)-f.Planned)
				emit(a, f)
				a = b
			}
		}
	}
	for _, o := range outputs {
		if len(clip(windows, o.Hour, o.Hour.Add(time.Hour))) > 0 {
			emit(o.Hour, Figures{Parts: o.Parts})
		}
	}
	return total
}

// workWindows lists the working hours in [from, to).
func workWindows(rules Settings, from, to time.Time) []span {
	var out []span
	for day := midnight(from).AddDate(0, 0, -1); day.Before(to); day = day.AddDate(0, 0, 1) {
		windows, _ := parseHours(rules.Hours[int(day.Weekday())])
		for _, w := range windows {
			// time.Date gives the right wall clock when the clocks change.
			start := time.Date(day.Year(), day.Month(), day.Day(), 0, w.start, 0, 0, time.Local)
			end := time.Date(day.Year(), day.Month(), day.Day(), 0, w.start+w.length, 0, 0, time.Local)
			out = append(out, clip([]span{{start, end}}, from, to)...)
		}
	}
	return union(out)
}

// ReportFilter selects the days [From, To) and the machines of a report.
type ReportFilter struct {
	From, To  time.Time
	MachineID int64
	Area      string
	AllHours  bool // false counts working hours only
}

// Alarm sums the stops with one alarm text.
type Alarm struct {
	Text  string
	Stops int
	Time  time.Duration
}

// Report is the utilisation report.
type Report struct {
	Total    Figures
	Machines []Figures
	Days     []Figures
	Hours    []Figures     // by hour of the day, only hours with data
	Alarms   []Alarm       // longest total time first
	Outside  time.Duration // running outside working hours, not in the figures
}

// Report calculates the utilisation report.
func (s *Service) Report(f ReportFilter) (Report, error) {
	rep := Report{Total: Figures{Label: "Total"}}
	now := time.Now().UTC()
	err := s.db.View(func(tx *store.Tx) error {
		all := []span{{f.From, f.To}}
		windows := all
		if !f.AllHours {
			windows = workWindows(s.rules(tx), f.From, f.To)
		}
		h := s.history(tx, f.From, f.To, f.MachineID)
		days := map[string]*Figures{}
		var order []string
		hours := make([]Figures, 24)
		alarms := map[string]*Alarm{}
		for _, m := range byCode(s.machines.List(tx, func(m Machine) bool {
			return (f.MachineID == 0 || m.ID == f.MachineID) && (f.Area == "" || same(m.Area, f.Area))
		})) {
			fig := measure(h.periods[m.ID], h.holds[m.ID], h.outputs[m.ID], windows, now, func(hour time.Time, x Figures) {
				key := hour.Format("2006-01-02")
				if days[key] == nil {
					days[key] = &Figures{Label: hour.Format("Mon 2 Jan")}
					order = append(order, key)
				}
				days[key].add(x)
				hours[hour.Hour()].add(x)
			})
			if !f.AllHours {
				rep.Outside += measure(h.periods[m.ID], nil, nil, all, now, nil).Running - fig.Running
			}
			fig.Label, fig.MachineID = m.Label(), m.ID
			if fig.Measured()+fig.Offline+fig.Planned > 0 {
				rep.Machines = append(rep.Machines, fig)
				rep.Total.add(fig)
			}
			var off []span
			for _, x := range h.holds[m.ID] {
				off = append(off, span{x.StartAt, x.EndAt})
			}
			off = union(off)
			for _, p := range h.periods[m.ID] {
				if p.State != Stopped {
					continue
				}
				var d time.Duration
				for _, w := range clip(windows, p.StartAt, endOr(p.EndAt, now)) {
					d += w.end.Sub(w.start) - length(clip(off, w.start, w.end))
				}
				if d <= 0 {
					continue
				}
				text := p.Message
				if text == "" {
					text = "No alarm text"
				}
				if alarms[text] == nil {
					alarms[text] = &Alarm{Text: text}
				}
				alarms[text].Stops++
				alarms[text].Time += d
			}
		}
		sort.Strings(order)
		for _, key := range order {
			rep.Days = append(rep.Days, *days[key])
		}
		for hour, x := range hours {
			if x.Known() {
				x.Label = time.Date(2000, 1, 1, hour, 0, 0, 0, time.UTC).Format("15:04")
				rep.Hours = append(rep.Hours, x)
			}
		}
		for _, a := range alarms {
			rep.Alarms = append(rep.Alarms, *a)
		}
		return nil
	})
	sort.Slice(rep.Alarms, func(i, j int) bool {
		if rep.Alarms[i].Time != rep.Alarms[j].Time {
			return rep.Alarms[i].Time > rep.Alarms[j].Time
		}
		return rep.Alarms[i].Text < rep.Alarms[j].Text
	})
	return rep, err
}
