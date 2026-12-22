package domain

import (
	"testing"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/audit"
	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

func newService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := New(db, audit.New(db))
	if err := db.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return s
}

func total(t *testing.T, s *Service, from, to time.Time) Figures {
	t.Helper()
	r, err := s.Report(ReportFilter{From: from, To: to, AllHours: true})
	if err != nil {
		t.Fatal(err)
	}
	return r.Total
}

// A sender that goes silent is trusted for the allowed time and unknown after.
func TestSilence(t *testing.T) {
	s := newService(t)
	if _, err := s.SaveMachine("x", Machine{Code: "M1", Source: SourceSignals, SilenceSec: 60}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for _, x := range []struct {
		after time.Duration
		state string
	}{{0, Running}, {time.Minute, Running}, {10 * time.Minute, Running}, {11 * time.Minute, Stopped}} {
		if _, err := s.Signal("m1", Signal{State: x.state, At: start.Add(x.after)}); err != nil {
			t.Fatal(err)
		}
	}
	f := total(t, s, start, start.Add(12*time.Minute))
	// Running 0-2 and 10-11, no signal 2-10, stopped 11-12.
	if f.Running != 3*time.Minute || f.Offline != 8*time.Minute || f.Stopped != time.Minute || f.Stops != 1 {
		t.Errorf("got %+v", f)
	}
	if _, err := s.Signal("M1", Signal{State: Idle, At: start}); err == nil {
		t.Error("an old signal was accepted")
	}
	if err := s.Sweep(time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	b, err := s.Board("")
	if err != nil || b.Offline != 1 || len(b.Attention) != 1 {
		t.Errorf("board after silence: %+v %v", b, err)
	}
}

// Cycle signals: running from one cycle before the first signal to the last.
func TestCycles(t *testing.T) {
	s := newService(t)
	if _, err := s.SaveMachine("x", Machine{Code: "P1", Source: SourceCycles, CycleSec: 30, SilenceSec: 60}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	for _, sec := range []int{30, 60, 90, 90, 600, 630} { // 90 is sent twice
		if _, err := s.Cycle("P1", 2, start.Add(time.Duration(sec)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	f := total(t, s, start, start.Add(630*time.Second))
	if f.Running != 150*time.Second || f.Idle != 480*time.Second || f.Parts != 10 {
		t.Errorf("got %+v", f)
	}
}

func TestCounterReset(t *testing.T) {
	s := newService(t)
	if _, err := s.SaveMachine("x", Machine{Code: "M1", Source: SourceSignals}); err != nil {
		t.Fatal(err)
	}
	var sum int64
	for _, n := range []int64{500, 510, 510, 3} { // the first value only sets the start
		o, err := s.Signal("M1", Signal{State: Running, Counter: &n})
		if err != nil {
			t.Fatal(err)
		}
		sum += o.Parts
	}
	if sum != 13 {
		t.Errorf("counted %d parts, want 13", sum)
	}
}

func TestWorkWindows(t *testing.T) {
	rules := defaults()
	rules.Hours = []string{"", "22:00-06:00", "", "00:00-00:00", "", "", ""}
	monday := time.Date(2026, 6, 1, 0, 0, 0, 0, time.Local)
	for _, x := range []struct {
		day  int
		want time.Duration
	}{{0, 2 * time.Hour}, {1, 6 * time.Hour}, {2, 24 * time.Hour}, {3, 0}, {6, 0}} {
		from := monday.AddDate(0, 0, x.day)
		if got := length(workWindows(rules, from, from.AddDate(0, 0, 1))); got != x.want {
			t.Errorf("%s: got %s, want %s", from.Weekday(), got, x.want)
		}
	}
	if _, ok := parseHours("25:00-26:00"); ok {
		t.Error("an impossible time was accepted")
	}
}

func TestPlannedTime(t *testing.T) {
	at := func(m int) time.Time { return time.Date(2026, 6, 1, 8, m, 0, 0, time.UTC) }
	periods := []Period{{State: Running, StartAt: at(0), EndAt: at(10)}, {State: Stopped, StartAt: at(10), EndAt: at(40)}, {State: Idle, StartAt: at(40)}}
	holds := []Hold{{StartAt: at(5), EndAt: at(30)}}
	f := measure(periods, holds, nil, []span{{at(0), at(50)}}, at(50), nil)
	if f.Running != 10*time.Minute || f.Planned != 20*time.Minute || f.Stopped != 10*time.Minute || f.Idle != 10*time.Minute || f.Stops != 0 {
		t.Errorf("got %+v", f)
	}
}
