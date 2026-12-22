// Package domain turns machine signals into states and calculates how the time
// of each machine was spent.
package domain

import (
	"strconv"
	"strings"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

// Machine states.
const (
	Running = "running"
	Idle    = "idle"    // powered and healthy, but not producing
	Stopped = "stopped" // alarm, fault or emergency stop
	Offline = "offline" // no usable signal, so the real state is unknown
)

// States in the order used by every page.
var States = []string{Running, Idle, Stopped, Offline}

// StateLabel names a state for people.
func StateLabel(state string) string {
	switch state {
	case Running:
		return "Running"
	case Idle:
		return "Idle"
	case Stopped:
		return "Stopped"
	case Offline:
		return "No signal"
	}
	return "Waiting for first signal"
}

// ValidState reports whether a state may be reported from outside.
func ValidState(state string) bool {
	for _, s := range States {
		if s == state {
			return true
		}
	}
	return false
}

// Ways a machine reports its state.
const (
	SourceSignals  = "signals"   // a controller or gateway posts states to the API
	SourceCycles   = "cycles"    // one signal per finished cycle, state is derived
	SourceMTC      = "mtconnect" // this program polls an MTConnect agent
	SourceManual   = "manual"    // a person presses the state on the machine page
	maxSignalDrift = 2 * time.Minute
)

// SourceLabel names a source for people.
func SourceLabel(source string) string {
	switch source {
	case SourceSignals:
		return "State signals through the API"
	case SourceCycles:
		return "One signal per cycle through the API"
	case SourceMTC:
		return "MTConnect agent"
	case SourceManual:
		return "Entered by a person"
	}
	return source
}

// Machine is one monitored machine.
type Machine struct {
	store.Meta
	Code   string `json:"code"`
	Name   string `json:"name"`
	Area   string `json:"area"`
	Active bool   `json:"active"`
	Source string `json:"source"`
	// SilenceSec is the longest normal time between two signals. After it a
	// machine with state signals has no signal, and a machine with cycle
	// signals is idle. Zero means that silence is normal: only changes are sent.
	SilenceSec int64 `json:"silence_sec"`
	CycleSec   int64 `json:"cycle_sec"` // normal cycle, for cycle signals
	// Minutes after which a state needs attention. Zero means at once.
	IdleMin   int64  `json:"idle_min"`
	StopMin   int64  `json:"stop_min"`
	AgentURL  string `json:"agent_url"`
	AgentName string `json:"agent_name"` // device name or UUID, empty for the first device
}

// Label is the code with the name.
func (m Machine) Label() string { return strings.TrimSpace(m.Code + " " + m.Name) }

// SourceText names the source.
func (m Machine) SourceText() string { return SourceLabel(m.Source) }

// Silence is SilenceSec as a duration.
func (m Machine) Silence() time.Duration { return time.Duration(m.SilenceSec) * time.Second }

// limit is how long a state may last before it needs attention.
func (m Machine) limit(state string) time.Duration {
	switch state {
	case Idle:
		return time.Duration(m.IdleMin) * time.Minute
	case Stopped:
		return time.Duration(m.StopMin) * time.Minute
	}
	return 0
}

// Period is an unbroken time in one state. The latest period of a machine has
// no end. Periods of one machine never overlap and leave no gap.
type Period struct {
	store.Meta
	MachineID int64     `json:"machine_id"`
	State     string    `json:"state"`
	StartAt   time.Time `json:"start_at"`
	EndAt     time.Time `json:"end_at"`
	Program   string    `json:"program"`
	Message   string    `json:"message"` // first alarm text of a stop

	TakenBy   string    `json:"taken_by"` // who looks after the problem
	TakenAt   time.Time `json:"taken_at"`
	TakenNote string    `json:"taken_note"`

	// A time without signal that was explained afterwards.
	ExplainedBy string `json:"explained_by"`
	ExplainNote string `json:"explain_note"`
}

// Open reports whether the state still lasts.
func (p Period) Open() bool { return p.EndAt.IsZero() }

// StateText names the state.
func (p Period) StateText() string { return StateLabel(p.State) }

// Length is the duration up to now for an open period.
func (p Period) Length() time.Duration { return endOr(p.EndAt, time.Now()).Sub(p.StartAt) }

// Status is the last known signal of a machine. LastSeen is written at most
// once a minute while nothing else changes.
type Status struct {
	store.Meta
	MachineID  int64     `json:"machine_id"`
	LastSeen   time.Time `json:"last_seen"`
	Program    string    `json:"program"`
	Mode       string    `json:"mode"`
	Counter    int64     `json:"counter"` // last value of the part counter
	HasCounter bool      `json:"has_counter"`
	PollError  string    `json:"poll_error"`
}

// Output is the number of parts made in one clock hour.
type Output struct {
	store.Meta
	MachineID int64     `json:"machine_id"`
	Hour      time.Time `json:"hour"`
	Parts     int64     `json:"parts"`
}

// Hold is time a machine is not meant to run: no orders, maintenance, setup.
type Hold struct {
	store.Meta
	MachineID int64     `json:"machine_id"`
	StartAt   time.Time `json:"start_at"`
	EndAt     time.Time `json:"end_at"`
	Reason    string    `json:"reason"`
	By        string    `json:"by"`
}

// ActiveAt reports whether the hold covers a moment.
func (h Hold) ActiveAt(t time.Time) bool { return !t.Before(h.StartAt) && t.Before(h.EndAt) }

// Ended reports whether the hold is over.
func (h Hold) Ended() bool { return !time.Now().Before(h.EndAt) }

// Settings are the rules for the whole site.
type Settings struct {
	store.Meta
	Site     string   `json:"site"`
	Hours    []string `json:"hours"` // working hours by weekday, Sunday first
	PollSec  int64    `json:"poll_sec"`
	KeepDays int64    `json:"keep_days"`
}

func defaults() Settings {
	return Settings{
		Hours:   []string{"", "06:00-22:00", "06:00-22:00", "06:00-22:00", "06:00-22:00", "06:00-22:00", ""},
		PollSec: 5, KeepDays: 400,
	}
}

func same(a, b string) bool { return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b)) }

func endOr(t, now time.Time) time.Time {
	if t.IsZero() {
		return now
	}
	return t
}

// window is a working time that starts at a minute of the day. It may run
// past midnight.
type window struct{ start, length int }

// parseHours reads "06:00-14:00, 15:00-23:00". An end at or before the start
// is on the next day, so 00:00-00:00 is the whole day.
func parseHours(text string) ([]window, bool) {
	var out []window
	if strings.TrimSpace(text) == "" {
		return nil, true
	}
	for _, part := range strings.Split(text, ",") {
		a, b, ok := strings.Cut(strings.TrimSpace(part), "-")
		if !ok {
			return nil, false
		}
		start, ok1 := minuteOfDay(a)
		end, ok2 := minuteOfDay(b)
		if !ok1 || !ok2 {
			return nil, false
		}
		if end <= start {
			end += 24 * 60
		}
		out = append(out, window{start, end - start})
	}
	return out, true
}

func minuteOfDay(s string) (int, bool) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	if !ok || len(m) != 2 {
		return 0, false
	}
	hour, err1 := strconv.Atoi(h)
	minute, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}
