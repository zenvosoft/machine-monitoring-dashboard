package domain

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"zenvosoft.com/machine-monitoring-dashboard/internal/platform/store"
)

const (
	agentTimeout = 4 * time.Second
	agentMaxBody = 8 << 20
	agentsAtOnce = 8
)

// The agent must answer itself: a redirect could lead to another computer.
var agentClient = &http.Client{
	Timeout:       agentTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Reading is what one MTConnect "current" document says about a device.
type Reading struct {
	Device       string
	Availability string
	Execution    string
	Mode         string
	Program      string
	EStop        string
	Faults       []string
	Counter      int64
	HasCounter   bool
}

// State translates a reading.
//
//	not available                    -> offline
//	emergency stop                   -> stopped
//	execution ACTIVE                 -> running
//	any condition reported as Fault  -> stopped
//	every other execution            -> idle
func (r Reading) State() string {
	switch {
	case !strings.EqualFold(r.Availability, "AVAILABLE") && r.Availability != "":
		return Offline
	case strings.EqualFold(r.EStop, "TRIGGERED"):
		return Stopped
	case strings.EqualFold(r.Execution, "ACTIVE"):
		return Running
	case len(r.Faults) > 0:
		return Stopped
	case r.Execution == "" || strings.EqualFold(r.Execution, "UNAVAILABLE"):
		return Offline
	}
	return Idle
}

// StateText names the state.
func (r Reading) StateText() string { return StateLabel(r.State()) }

// Message is the text shown with a stop.
func (r Reading) Message() string {
	if strings.EqualFold(r.EStop, "TRIGGERED") {
		return "Emergency stop"
	}
	return cut(strings.Join(r.Faults, "; "), 200)
}

func cut(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}

// parseCurrent reads an MTConnectStreams document. It goes by element names
// only, so it does not depend on the version of the schema. device selects a
// DeviceStream by name or UUID; empty takes the first one.
func parseCurrent(body io.Reader, device string) (Reading, error) {
	var r Reading
	d := xml.NewDecoder(body)
	inside, found, conditions := false, false, 0
	var name string // element being read
	var fault string
	var text strings.Builder
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return r, fmt.Errorf("the answer is not valid XML: %w", err)
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name = t.Name.Local
			text.Reset()
			attr := map[string]string{}
			for _, a := range t.Attr {
				attr[a.Name.Local] = a.Value
			}
			switch name {
			case "MTConnectError":
				return r, errors.New("the agent answered with an error document")
			case "DeviceStream":
				if !found && (device == "" || strings.EqualFold(attr["name"], device) || strings.EqualFold(attr["uuid"], device)) {
					inside, found, r.Device = true, true, attr["name"]
				}
			case "Condition":
				conditions++
			case "Fault":
				fault = attr["nativeCode"]
			}
		case xml.CharData:
			text.Write(t)
		case xml.EndElement:
			value := strings.TrimSpace(text.String())
			switch end := t.Name.Local; {
			case end == "DeviceStream":
				inside = false
			case end == "Condition":
				conditions--
			case !inside || end != name:
			case end == "Fault" && conditions > 0:
				if value = strings.TrimSpace(fault + " " + value); value == "" {
					value = "Fault without text"
				}
				r.Faults = append(r.Faults, value)
			case value == "":
			case end == "Availability" && r.Availability == "":
				r.Availability = value
			case end == "EmergencyStop":
				if !strings.EqualFold(r.EStop, "TRIGGERED") {
					r.EStop = value
				}
			case end == "Execution":
				// With several paths, the device runs when one of them does.
				if !strings.EqualFold(r.Execution, "ACTIVE") {
					r.Execution = value
				}
			case end == "ControllerMode" && r.Mode == "":
				r.Mode = value
			case end == "Program" && r.Program == "" && value != "UNAVAILABLE":
				r.Program = cut(value, 100)
			case end == "PartCount" && !r.HasCounter:
				if n, err := strconv.ParseFloat(value, 64); err == nil && n >= 0 && n < 1e12 {
					r.Counter, r.HasCounter = int64(n), true
				}
			}
			name = ""
		}
	}
	if !found {
		if device != "" {
			return r, fmt.Errorf("the agent has no device %q", device)
		}
		return r, errors.New("the answer contains no device")
	}
	return r, nil
}

// ReadAgent asks the agent of a machine for its current values.
func ReadAgent(ctx context.Context, m Machine) (Reading, error) {
	address := strings.TrimRight(m.AgentURL, "/")
	if !strings.HasSuffix(address, "/current") {
		address += "/current"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return Reading{}, err
	}
	req.Header.Set("Accept", "text/xml, application/xml")
	res, err := agentClient.Do(req)
	if err != nil {
		return Reading{}, fmt.Errorf("the agent cannot be reached: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Reading{}, fmt.Errorf("the agent answered with status %d", res.StatusCode)
	}
	return parseCurrent(io.LimitReader(res.Body, agentMaxBody), m.AgentName)
}

func (s *Service) pollAll(ctx context.Context, log *slog.Logger) {
	machines, err := s.Machines(true)
	if err != nil {
		log.Error("list machines to poll", "error", err)
		return
	}
	slots := make(chan struct{}, agentsAtOnce)
	var wg sync.WaitGroup
	for _, m := range machines {
		if m.Source != SourceMTC {
			continue
		}
		wg.Add(1)
		slots <- struct{}{}
		go func() {
			defer func() { <-slots; wg.Done() }()
			if err := s.poll(ctx, m); err != nil && ctx.Err() == nil {
				log.Warn("save agent reading", "machine", m.Code, "problem", err)
			}
		}()
	}
	wg.Wait()
}

// poll reads one agent. A failed reading is remembered for the machine page;
// the state changes only after the allowed silence.
func (s *Service) poll(ctx context.Context, m Machine) error {
	r, err := ReadAgent(ctx, m)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return s.pollFailed(m.ID, cut(err.Error(), 300))
	}
	sig := Signal{State: r.State(), Program: r.Program, Mode: r.Mode, Message: r.Message()}
	if r.HasCounter {
		sig.Counter = &r.Counter
	}
	_, err = s.signal(SourceMTC, func(tx *store.Tx) (Machine, error) { return s.machines.Get(tx, m.ID) }, sig)
	return err
}

// pollFailed remembers why an agent could not be read. An agent that never
// answered is shown without signal at once.
func (s *Service) pollFailed(machineID int64, problem string) error {
	s.signals.Lock()
	defer s.signals.Unlock()
	return s.db.Update(func(tx *store.Tx) error {
		m, err := s.machines.Get(tx, machineID)
		if err != nil || !m.Active || m.Source != SourceMTC {
			return err
		}
		if _, ok := s.openPeriod(tx, machineID); !ok {
			if _, err := s.transition(tx, machineID, Offline, time.Now().UTC(), "", ""); err != nil {
				return err
			}
		}
		st := s.status(tx, machineID)
		if st.PollError == problem {
			return nil
		}
		st.PollError = problem
		return s.saveStatus(tx, &st)
	})
}
