package domain

import (
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/audit"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/fault"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

// Service is the entry point to all monitoring operations.
type Service struct {
	db       *store.DB
	log      *audit.Log
	settings *store.Table[Settings, *Settings]
	machines *store.Table[Machine, *Machine]
	periods  *store.Table[Period, *Period]
	statuses *store.Table[Status, *Status]
	outputs  *store.Table[Output, *Output]
	holds    *store.Table[Hold, *Hold]

	// signals serialises everything that can change a machine state. Lock it
	// before opening a transaction, never inside one.
	signals  sync.Mutex
	openID   map[int64]int64 // last known open period by machine
	outputID map[int64]int64 // last used output hour by machine
	// seen holds the time of the last signal, which is written to disk only
	// now and then.
	seenMu sync.Mutex
	seen   map[int64]time.Time
}

// New registers the tables.
func New(db *store.DB, log *audit.Log) *Service {
	return &Service{
		db:       db,
		log:      log,
		settings: store.NewTable[Settings](db, "settings"),
		machines: store.NewTable[Machine](db, "machines"),
		periods:  store.NewTable[Period](db, "periods"),
		statuses: store.NewTable[Status](db, "statuses"),
		outputs:  store.NewTable[Output](db, "outputs"),
		holds:    store.NewTable[Hold](db, "holds"),
		openID:   make(map[int64]int64),
		outputID: make(map[int64]int64),
		seen:     make(map[int64]time.Time),
	}
}

func (s *Service) rules(tx *store.Tx) Settings {
	if v, ok := s.settings.First(tx, nil); ok {
		return v
	}
	return defaults()
}

// Settings returns the site rules.
func (s *Service) Settings() (Settings, error) {
	var v Settings
	err := s.db.View(func(tx *store.Tx) error {
		v = s.rules(tx)
		return nil
	})
	return v, err
}

// SaveSettings replaces the site rules.
func (s *Service) SaveSettings(actor string, v Settings) error {
	if len(v.Hours) != 7 {
		return fault.Invalid("", "Working hours need one entry per weekday.")
	}
	for day, text := range v.Hours {
		if _, ok := parseHours(text); !ok {
			return fault.Invalid(HoursField(day), "%s: write hours as 06:00-22:00, or several with commas. Leave the field empty for a day off.", time.Weekday(day))
		}
	}
	return s.db.Update(func(tx *store.Tx) error {
		old, exists := s.settings.First(tx, nil)
		var err error
		if exists {
			v.Meta = old.Meta
			err = s.settings.Update(tx, &v)
		} else {
			err = s.settings.Insert(tx, &v)
		}
		if err != nil {
			return err
		}
		return s.log.Add(tx, actor, "changed", "settings", v.ID, "Working hours and rules")
	})
}

// HoursField is the form field of a weekday.
func HoursField(day int) string { return "hours_" + strings.ToLower(time.Weekday(day).String()) }

// SaveMachine adds a machine when m.ID is zero and changes it otherwise.
func (s *Service) SaveMachine(actor string, m Machine) (int64, error) {
	switch m.Source {
	case SourceSignals:
		m.CycleSec, m.AgentURL, m.AgentName = 0, "", ""
	case SourceCycles:
		m.AgentURL, m.AgentName = "", ""
		if m.CycleSec < 1 {
			return 0, fault.Invalid("cycle_sec", "Enter the normal cycle time in seconds.")
		}
		if m.SilenceSec < m.CycleSec {
			return 0, fault.Invalid("silence_sec", "The longest normal silence cannot be shorter than one cycle.")
		}
	case SourceMTC:
		m.CycleSec = 0
		u, err := url.Parse(m.AgentURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return 0, fault.Invalid("agent_url", "Enter the address of the agent, for example http://192.168.1.20:5000.")
		}
		if m.SilenceSec < 15 {
			return 0, fault.Invalid("silence_sec", "Allow at least 15 seconds of silence for an agent that is polled.")
		}
	case SourceManual:
		m.CycleSec, m.SilenceSec, m.AgentURL, m.AgentName = 0, 0, "", ""
	default:
		return 0, fault.Invalid("source", "Choose how the machine reports its state.")
	}
	s.signals.Lock()
	defer s.signals.Unlock()
	now := time.Now().UTC()
	err := s.db.Update(func(tx *store.Tx) error {
		if _, dup := s.machines.First(tx, func(x Machine) bool { return x.ID != m.ID && same(x.Code, m.Code) }); dup {
			return fault.Invalid("code", "Machine %s already exists.", m.Code)
		}
		if m.ID == 0 {
			m.Active = true
			if err := s.machines.Insert(tx, &m); err != nil {
				return err
			}
			if err := s.statuses.Insert(tx, &Status{MachineID: m.ID}); err != nil {
				return err
			}
			return s.log.Add(tx, actor, "created", "machine", m.ID, m.Label()+", "+m.SourceText())
		}
		old, err := s.machines.Get(tx, m.ID)
		if err != nil {
			return err
		}
		// The state up to now belongs to the old rules.
		if err := s.settle(tx, old, now); err != nil {
			return err
		}
		m.Meta = old.Meta
		if err := s.machines.Update(tx, &m); err != nil {
			return err
		}
		detail := m.Label() + ", " + m.SourceText()
		if old.Active && !m.Active {
			detail += ", taken off the board"
			if err := s.endPeriod(tx, m.ID, now); err != nil {
				return err
			}
		}
		if m.Source != old.Source || m.SilenceSec != old.SilenceSec || m.Active != old.Active {
			// Give the new rules a fresh start instead of judging old silence.
			st := s.status(tx, m.ID)
			st.LastSeen = now
			if err := s.statuses.Update(tx, &st); err != nil {
				return err
			}
			s.setSeen(m.ID, now)
		}
		return s.log.Add(tx, actor, "changed", "machine", m.ID, detail)
	})
	return m.ID, err
}

func (s *Service) endPeriod(tx *store.Tx, machineID int64, at time.Time) error {
	p, ok := s.openPeriod(tx, machineID)
	if !ok {
		return nil
	}
	if !at.After(p.StartAt) {
		return s.periods.Delete(tx, p.ID)
	}
	p.EndAt = at
	return s.periods.Update(tx, &p)
}

func byCode(list []Machine) []Machine {
	sort.SliceStable(list, func(i, j int) bool { return strings.ToLower(list[i].Code) < strings.ToLower(list[j].Code) })
	return list
}

// Machines lists machines by code.
func (s *Service) Machines(activeOnly bool) ([]Machine, error) {
	var out []Machine
	err := s.db.View(func(tx *store.Tx) error {
		out = s.machines.List(tx, func(m Machine) bool { return !activeOnly || m.Active })
		return nil
	})
	return byCode(out), err
}

// Machine returns one machine.
func (s *Service) Machine(id int64) (Machine, error) {
	var m Machine
	err := s.db.View(func(tx *store.Tx) error {
		var err error
		m, err = s.machines.Get(tx, id)
		return err
	})
	return m, err
}

// Areas lists the areas in use.
func (s *Service) Areas() ([]string, error) {
	list, err := s.Machines(true)
	seen := map[string]bool{}
	var out []string
	for _, m := range list {
		if m.Area != "" && !seen[m.Area] {
			seen[m.Area] = true
			out = append(out, m.Area)
		}
	}
	sort.Strings(out)
	return out, err
}

// AddHold plans time in which a machine is not meant to run.
func (s *Service) AddHold(actor string, h Hold) error {
	if !h.EndAt.After(h.StartAt) {
		return fault.Invalid("end_at", "The end must be after the start.")
	}
	if h.EndAt.Sub(h.StartAt) > 60*24*time.Hour {
		return fault.Invalid("end_at", "Plan at most 60 days at once. Take a machine out of use instead.")
	}
	return s.db.Update(func(tx *store.Tx) error {
		m, err := s.machines.Get(tx, h.MachineID)
		if err != nil {
			return err
		}
		if !m.Active {
			return fault.Invalid("", "Machine %s is not in use.", m.Code)
		}
		if x, clash := s.holds.First(tx, func(x Hold) bool {
			return x.MachineID == h.MachineID && x.StartAt.Before(h.EndAt) && h.StartAt.Before(x.EndAt)
		}); clash {
			return fault.Invalid("start_at", "This overlaps the planned time off for %q.", x.Reason)
		}
		h.By = actor
		if err := s.holds.Insert(tx, &h); err != nil {
			return err
		}
		return s.log.Add(tx, actor, "planned time off", "machine", m.ID,
			h.StartAt.Local().Format("2006-01-02 15:04")+" to "+h.EndAt.Local().Format("2006-01-02 15:04")+": "+h.Reason)
	})
}

// EndHold ends planned time now, or removes it when it has not started.
func (s *Service) EndHold(actor string, id int64) (int64, error) {
	var machineID int64
	err := s.db.Update(func(tx *store.Tx) error {
		h, err := s.holds.Get(tx, id)
		if err != nil {
			return err
		}
		machineID = h.MachineID
		now := time.Now().UTC()
		if !now.Before(h.EndAt) {
			return fault.Invalid("", "This planned time off is already over.")
		}
		if now.After(h.StartAt) {
			h.EndAt = now
			err = s.holds.Update(tx, &h)
		} else {
			err = s.holds.Delete(tx, id)
		}
		if err != nil {
			return err
		}
		return s.log.Add(tx, actor, "ended time off", "machine", machineID, h.Reason)
	})
	return machineID, err
}

// Purge deletes history older than the retention time. It works in portions,
// so that signals are not held up.
func (s *Service) Purge() (int, error) {
	const portion = 2000
	n := 0
	err := s.db.Update(func(tx *store.Tx) error {
		limit := time.Now().AddDate(0, 0, -int(s.rules(tx).KeepDays))
		for _, p := range s.periods.List(tx, func(p Period) bool { return !p.Open() && p.EndAt.Before(limit) }) {
			if n >= portion {
				return nil
			}
			if err := s.periods.Delete(tx, p.ID); err != nil {
				return err
			}
			n++
		}
		for _, o := range s.outputs.List(tx, func(o Output) bool { return o.Hour.Before(limit) }) {
			if n >= portion {
				return nil
			}
			if err := s.outputs.Delete(tx, o.ID); err != nil {
				return err
			}
			n++
		}
		for _, h := range s.holds.List(tx, func(h Hold) bool { return h.EndAt.Before(limit) }) {
			if err := s.holds.Delete(tx, h.ID); err != nil {
				return err
			}
			n++
		}
		if n == 0 {
			return nil
		}
		return s.log.Add(tx, "system", "deleted", "history", 0, "Records older than "+limit.Local().Format("2006-01-02"))
	})
	return n, err
}
