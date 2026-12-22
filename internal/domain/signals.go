package domain

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/fault"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

// saveSeenEvery limits how often an unchanged machine causes a disk write.
const saveSeenEvery = time.Minute

// Signal is one report of a machine state.
type Signal struct {
	State   string
	Lights  *Lights // used when State is empty
	Program string
	Mode    string
	Message string
	Counter *int64 // value of a part counter that only goes up, or restarts at 0
	At      time.Time
}

// Lights are the lamps of a signal tower.
type Lights struct {
	Red   bool `json:"red"`
	Amber bool `json:"amber"`
	Green bool `json:"green"`
}

// State reads a signal tower. The worst lamp wins, and no lamp means idle.
func (l Lights) State() string {
	switch {
	case l.Red:
		return Stopped
	case l.Amber:
		return Idle
	case l.Green:
		return Running
	}
	return Idle
}

// Outcome is the answer to a signal.
type Outcome struct {
	Machine Machine
	State   string
	Since   time.Time
	Changed bool
	Parts   int64 // parts added by this signal
}

func (s *Service) setSeen(machineID int64, at time.Time) {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	s.seen[machineID] = at
}

// lastSeen is the later of the stored time and the time in memory.
func (s *Service) lastSeen(st Status) time.Time {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if t := s.seen[st.MachineID]; t.After(st.LastSeen) {
		return t
	}
	return st.LastSeen
}

func (s *Service) status(tx *store.Tx, machineID int64) Status {
	st, ok := s.statuses.First(tx, func(x Status) bool { return x.MachineID == machineID })
	if !ok {
		st.MachineID = machineID
	}
	return st
}

// openPeriod returns the current period of a machine. The caller must hold
// s.signals. The remembered ID only saves a search through the history: it is
// checked on every use.
func (s *Service) openPeriod(tx *store.Tx, machineID int64) (Period, bool) {
	if p, err := s.periods.Get(tx, s.openID[machineID]); err == nil && p.Open() && p.MachineID == machineID {
		return p, true
	}
	p, ok := s.periods.First(tx, func(p Period) bool { return p.EndAt.IsZero() && p.MachineID == machineID })
	if ok {
		s.openID[machineID] = p.ID
	}
	return p, ok
}

// transition ends the open period at a moment and starts the next one. The
// moment is never before the start of the open period.
func (s *Service) transition(tx *store.Tx, machineID int64, state string, at time.Time, program, message string) (bool, error) {
	next := Period{MachineID: machineID, State: state, StartAt: at, Program: program}
	if state == Stopped || state == Offline {
		next.Message = message
	}
	p, ok := s.openPeriod(tx, machineID)
	if !ok {
		return true, s.periods.Insert(tx, &next)
	}
	if p.State == state {
		// The first alarm is usually the cause, so later texts do not replace it.
		if (p.Message == "" && next.Message != "") || (p.Program == "" && program != "") {
			if p.Message == "" {
				p.Message = next.Message
			}
			if p.Program == "" {
				p.Program = program
			}
			return false, s.periods.Update(tx, &p)
		}
		return false, nil
	}
	if at.After(p.StartAt) {
		p.EndAt = at
		if err := s.periods.Update(tx, &p); err != nil {
			return false, err
		}
		return true, s.periods.Insert(tx, &next)
	}
	// The open period had no length: replace it, and continue the one before
	// when that has the new state.
	if err := s.periods.Delete(tx, p.ID); err != nil {
		return false, err
	}
	next.StartAt = p.StartAt
	before, ok := s.periods.First(tx, func(x Period) bool {
		return x.MachineID == machineID && x.State == state && x.EndAt.Equal(p.StartAt)
	})
	if ok {
		before.EndAt = time.Time{}
		return true, s.periods.Update(tx, &before)
	}
	return true, s.periods.Insert(tx, &next)
}

// settle draws the conclusion from silence up to a moment. A machine with
// cycle signals became idle when its last cycle ended. For the others the
// last state is trusted for the allowed silence and is unknown after that.
func (s *Service) settle(tx *store.Tx, m Machine, until time.Time) error {
	seen := s.lastSeen(s.status(tx, m.ID))
	if !m.Active || m.SilenceSec == 0 || seen.IsZero() || until.Sub(seen) <= m.Silence() {
		return nil
	}
	p, ok := s.openPeriod(tx, m.ID)
	if !ok {
		return nil
	}
	var err error
	switch {
	case m.Source == SourceCycles && p.State == Running:
		_, err = s.transition(tx, m.ID, Idle, seen, p.Program, "")
	case m.Source != SourceCycles && p.State != Offline:
		_, err = s.transition(tx, m.ID, Offline, seen.Add(m.Silence()), p.Program, "")
	}
	return err
}

// Sweep looks for machines that have been silent for too long.
func (s *Service) Sweep(now time.Time) error {
	s.signals.Lock()
	defer s.signals.Unlock()
	return s.db.Update(func(tx *store.Tx) error {
		for _, m := range s.machines.List(tx, func(m Machine) bool { return m.Active && m.SilenceSec > 0 }) {
			if err := s.settle(tx, m, now); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) byCode(tx *store.Tx, code string) (Machine, error) {
	m, ok := s.machines.First(tx, func(m Machine) bool { return same(m.Code, code) })
	if !ok {
		return m, store.ErrNotFound
	}
	if !m.Active {
		return m, fault.Invalid("machine", "Machine %s is not in use.", m.Code)
	}
	return m, nil
}

// moment checks the time of a signal against the clock and the last signal.
func (s *Service) moment(tx *store.Tx, m Machine, at time.Time) (time.Time, error) {
	now := time.Now().UTC()
	seen := s.lastSeen(s.status(tx, m.ID))
	if at.IsZero() {
		if now.Before(seen) { // the clock of this computer was set back
			return seen, nil
		}
		return now, nil
	}
	if at.After(now.Add(maxSignalDrift)) {
		return at, fault.Invalid("at", "The time of the signal is in the future. Check the clock of the sender.")
	}
	if at.After(now) {
		at = now
	}
	if at.Before(seen) {
		return at, fault.Invalid("at", "The signal is older than the last one from %s, so it was not used.", seen.Local().Format("2006-01-02 15:04:05"))
	}
	return at.UTC(), nil
}

// Signal records the state of a machine that reports states.
func (s *Service) Signal(code string, sig Signal) (Outcome, error) {
	return s.signal(SourceSignals, func(tx *store.Tx) (Machine, error) { return s.byCode(tx, code) }, sig)
}

func (s *Service) signal(source string, find func(tx *store.Tx) (Machine, error), sig Signal) (Outcome, error) {
	if sig.State == "" && sig.Lights != nil {
		sig.State = sig.Lights.State()
	}
	if !ValidState(sig.State) {
		return Outcome{}, fault.Invalid("state", "state must be running, idle, stopped or offline, or send the lights of a signal tower.")
	}
	if sig.Counter != nil && (*sig.Counter < 0 || *sig.Counter > 1e12) {
		return Outcome{}, fault.Invalid("counter", "counter must be zero or more.")
	}
	s.signals.Lock()
	defer s.signals.Unlock()
	var out Outcome
	var at time.Time
	err := s.db.Update(func(tx *store.Tx) error {
		m, err := find(tx)
		if err != nil {
			return err
		}
		if m.Source != source {
			return fault.Invalid("machine", "Machine %s is set to %q, so this signal was not used.", m.Code, m.SourceText())
		}
		if at, err = s.moment(tx, m, sig.At); err != nil {
			return err
		}
		if err := s.settle(tx, m, at); err != nil {
			return err
		}
		if out.Changed, err = s.transition(tx, m.ID, sig.State, at, sig.Program, sig.Message); err != nil {
			return err
		}
		st := s.status(tx, m.ID)
		dirty := out.Changed || at.Sub(st.LastSeen) >= saveSeenEvery || st.Program != sig.Program || st.Mode != sig.Mode || st.PollError != ""
		if sig.Counter != nil {
			switch {
			case !st.HasCounter: // nothing to compare with yet
			case *sig.Counter >= st.Counter:
				out.Parts = *sig.Counter - st.Counter
			default: // the counter was reset since the last signal
				out.Parts = *sig.Counter
			}
			dirty = dirty || !st.HasCounter || st.Counter != *sig.Counter
			st.Counter, st.HasCounter = *sig.Counter, true
		}
		if dirty {
			st.LastSeen, st.Program, st.Mode, st.PollError = at, sig.Program, sig.Mode, ""
			if err := s.saveStatus(tx, &st); err != nil {
				return err
			}
		}
		if err := s.addOutput(tx, m.ID, at, out.Parts); err != nil {
			return err
		}
		return s.fill(tx, m, &out)
	})
	if err == nil {
		s.setSeen(out.Machine.ID, at)
	}
	return out, err
}

func (s *Service) saveStatus(tx *store.Tx, st *Status) error {
	if st.ID == 0 {
		return s.statuses.Insert(tx, st)
	}
	return s.statuses.Update(tx, st)
}

func (s *Service) fill(tx *store.Tx, m Machine, out *Outcome) error {
	out.Machine = m
	if p, ok := s.openPeriod(tx, m.ID); ok {
		out.State, out.Since = p.State, p.StartAt
	}
	return nil
}

// Cycle records finished cycles of a machine that sends one signal per cycle.
// A repeated signal with the same time is ignored, so a sender may retry.
func (s *Service) Cycle(code string, parts int64, at time.Time) (Outcome, error) {
	if parts < 1 || parts > 10000 {
		return Outcome{}, fault.Invalid("parts", "parts must be between 1 and 10000.")
	}
	s.signals.Lock()
	defer s.signals.Unlock()
	var out Outcome
	given := !at.IsZero()
	err := s.db.Update(func(tx *store.Tx) error {
		m, err := s.byCode(tx, code)
		if err != nil {
			return err
		}
		if m.Source != SourceCycles {
			return fault.Invalid("machine", "Machine %s is set to %q, so this signal was not used.", m.Code, m.SourceText())
		}
		if at, err = s.moment(tx, m, at); err != nil {
			return err
		}
		if given && at.Equal(s.lastSeen(s.status(tx, m.ID))) {
			return s.fill(tx, m, &out)
		}
		if err := s.settle(tx, m, at); err != nil {
			return err
		}
		// The signal comes at the end of the cycle, so the machine has been
		// running since one cycle earlier.
		begin := at.Add(-time.Duration(m.CycleSec) * time.Second)
		if out.Changed, err = s.transition(tx, m.ID, Running, begin, "", ""); err != nil {
			return err
		}
		st := s.status(tx, m.ID)
		st.LastSeen = at
		if err := s.saveStatus(tx, &st); err != nil {
			return err
		}
		out.Parts = parts
		if err := s.addOutput(tx, m.ID, at, parts); err != nil {
			return err
		}
		return s.fill(tx, m, &out)
	})
	if err == nil {
		s.setSeen(out.Machine.ID, at)
	}
	return out, err
}

// hourOf is the start of the clock hour in local time.
func hourOf(t time.Time) time.Time {
	t = t.Local()
	return t.Add(-time.Duration(t.Minute())*time.Minute - time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
}

func (s *Service) addOutput(tx *store.Tx, machineID int64, at time.Time, parts int64) error {
	if parts == 0 {
		return nil
	}
	hour := hourOf(at)
	match := func(o Output) bool { return o.MachineID == machineID && o.Hour.Equal(hour) }
	o, err := s.outputs.Get(tx, s.outputID[machineID])
	ok := err == nil && match(o)
	if !ok {
		o, ok = s.outputs.First(tx, match)
	}
	if ok {
		s.outputID[machineID] = o.ID
		o.Parts += parts
		return s.outputs.Update(tx, &o)
	}
	return s.outputs.Insert(tx, &Output{MachineID: machineID, Hour: hour.UTC(), Parts: parts})
}

// SetManual records the state of a machine without a connection.
func (s *Service) SetManual(actor string, id int64, state, note string) error {
	if state == Offline || !ValidState(state) {
		return fault.Invalid("state", "Choose running, idle or stopped.")
	}
	s.signals.Lock()
	defer s.signals.Unlock()
	now := time.Now().UTC()
	return s.db.Update(func(tx *store.Tx) error {
		m, err := s.machines.Get(tx, id)
		if err != nil {
			return err
		}
		if !m.Active || m.Source != SourceManual {
			return fault.Invalid("", "The state of %s comes from the machine and cannot be entered by hand.", m.Code)
		}
		changed, err := s.transition(tx, id, state, now, "", note)
		if err != nil {
			return err
		}
		if !changed {
			return fault.Invalid("", "%s is already %s.", m.Code, strings.ToLower(StateLabel(state)))
		}
		return s.log.Add(tx, actor, "set to "+strings.ToLower(StateLabel(state)), "machine", id, note)
	})
}

// Take records who looks after a machine that is not running.
func (s *Service) Take(actor string, machineID int64, note string) error {
	s.signals.Lock()
	defer s.signals.Unlock()
	return s.db.Update(func(tx *store.Tx) error {
		m, err := s.machines.Get(tx, machineID)
		if err != nil {
			return err
		}
		p, ok := s.openPeriod(tx, machineID)
		if !ok || p.State == Running {
			return fault.Invalid("", "%s has no problem to look after now.", m.Code)
		}
		p.TakenBy, p.TakenAt, p.TakenNote = actor, time.Now().UTC(), note
		if err := s.periods.Update(tx, &p); err != nil {
			return err
		}
		return s.log.Add(tx, actor, "took over", "machine", machineID, strings.TrimSpace(StateLabel(p.State)+". "+note))
	})
}

// Explain replaces an ended time without signal by the state that a person
// knows it was. Every other state was measured and cannot be changed.
func (s *Service) Explain(actor string, periodID int64, state, note string) (int64, error) {
	if state == Offline || !ValidState(state) {
		return 0, fault.Invalid("state", "Choose running, idle or stopped.")
	}
	s.signals.Lock()
	defer s.signals.Unlock()
	var machineID int64
	err := s.db.Update(func(tx *store.Tx) error {
		p, err := s.periods.Get(tx, periodID)
		if err != nil {
			return err
		}
		machineID = p.MachineID
		if p.State != Offline || p.Open() {
			return fault.Invalid("", "Only a time without signal that has ended can be explained.")
		}
		p.State, p.ExplainedBy, p.ExplainNote = state, actor, note
		if err := s.periods.Update(tx, &p); err != nil {
			return err
		}
		return s.log.Add(tx, actor, "explained lost signal", "machine", machineID,
			p.StartAt.Local().Format("2006-01-02 15:04")+" to "+p.EndAt.Local().Format("15:04")+" was "+strings.ToLower(StateLabel(state))+": "+note)
	})
	return machineID, err
}

// Start runs the watch for silence, the polling and the clean-up until ctx
// ends.
func (s *Service) Start(ctx context.Context, log *slog.Logger) {
	every := func(wait func() time.Duration, do func()) {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait()):
				do()
			}
		}
	}
	go every(func() time.Duration { return 2 * time.Second }, func() {
		if err := s.Sweep(time.Now().UTC()); err != nil {
			log.Error("look for silent machines", "error", err)
		}
	})
	go every(s.pollEvery, func() { s.pollAll(ctx, log) })
	go every(func() time.Duration { return time.Hour }, func() {
		for ctx.Err() == nil {
			n, err := s.Purge()
			if err != nil {
				log.Error("delete old history", "error", err)
			}
			if n == 0 || err != nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
}

func (s *Service) pollEvery() time.Duration {
	v, err := s.Settings()
	if err != nil || v.PollSec < 2 {
		return 5 * time.Second
	}
	return time.Duration(v.PollSec) * time.Second
}
