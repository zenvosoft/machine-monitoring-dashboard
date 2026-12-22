package domain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The documents are written by hand after the MTConnect Streams schema. They
// were not recorded from a real machine.
const sampleStreams = `<?xml version="1.0" encoding="UTF-8"?>
<MTConnectStreams xmlns="urn:mtconnect.org:MTConnectStreams:1.3">
 <Header instanceId="1" nextSequence="20" sender="test"/>
 <Streams>
  <DeviceStream name="LATHE" uuid="u-1">
   <ComponentStream component="Device"><Events><Availability dataItemId="a" sequence="1">AVAILABLE</Availability></Events></ComponentStream>
   <ComponentStream component="Path"><Events><Execution dataItemId="b">READY</Execution></Events></ComponentStream>
  </DeviceStream>
  <DeviceStream name="MILL" uuid="u-2">
   <ComponentStream component="Device"><Events><Availability dataItemId="a">AVAILABLE</Availability><EmergencyStop dataItemId="e">ARMED</EmergencyStop></Events></ComponentStream>
   <ComponentStream component="Path">
    <Events><Execution dataItemId="b">EXEC</Execution><ControllerMode dataItemId="m">AUTOMATIC</ControllerMode><Program dataItemId="p">O1234</Program><PartCount dataItemId="c">41</PartCount></Events>
    <Condition>COND</Condition>
   </ComponentStream>
  </DeviceStream>
 </Streams>
</MTConnectStreams>`

func sample(execution, condition string) string {
	return strings.NewReplacer("EXEC", execution, "COND", condition).Replace(sampleStreams)
}

func TestReadingState(t *testing.T) {
	fault := `<Normal type="LOAD"/><Fault type="SYSTEM" nativeCode="1010">Spindle overload</Fault>`
	for _, x := range []struct{ name, doc, device, state, message string }{
		{"running", sample("ACTIVE", "<Normal/>"), "MILL", Running, ""},
		{"by uuid", sample("ACTIVE", ""), "u-2", Running, ""},
		{"first device", sample("ACTIVE", ""), "", Idle, ""},
		{"feed hold", sample("FEED_HOLD", "<Warning>Door</Warning>"), "MILL", Idle, ""},
		{"alarm", sample("STOPPED", fault), "MILL", Stopped, "1010 Spindle overload"},
		{"running with a fault elsewhere", sample("ACTIVE", fault), "MILL", Running, "1010 Spindle overload"},
		{"unavailable", strings.ReplaceAll(sample("UNAVAILABLE", ""), "AVAILABLE</Av", "UNAVAILABLE</Av"), "MILL", Offline, ""},
		{"emergency stop", strings.Replace(sample("ACTIVE", ""), "ARMED", "TRIGGERED", 1), "MILL", Stopped, "Emergency stop"},
	} {
		r, err := parseCurrent(strings.NewReader(x.doc), x.device)
		if err != nil {
			t.Fatalf("%s: %v", x.name, err)
		}
		if r.State() != x.state || r.Message() != x.message {
			t.Errorf("%s: got %s %q, want %s %q", x.name, r.State(), r.Message(), x.state, x.message)
		}
	}
	r, err := parseCurrent(strings.NewReader(sample("ACTIVE", "")), "MILL")
	if err != nil || r.Program != "O1234" || r.Mode != "AUTOMATIC" || !r.HasCounter || r.Counter != 41 {
		t.Errorf("details: %+v %v", r, err)
	}
	if _, err := parseCurrent(strings.NewReader(sample("ACTIVE", "")), "PRESS"); err == nil {
		t.Error("an unknown device was accepted")
	}
	if _, err := parseCurrent(strings.NewReader("<html>"), ""); err == nil {
		t.Error("a broken document was accepted")
	}
}

func TestReadAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/current" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(sample("ACTIVE", "")))
	}))
	defer srv.Close()
	r, err := ReadAgent(context.Background(), Machine{AgentURL: srv.URL + "/", AgentName: "mill"})
	if err != nil || r.State() != Running {
		t.Fatalf("got %+v %v", r, err)
	}
	if _, err := ReadAgent(context.Background(), Machine{AgentURL: srv.URL + "/wrong"}); err == nil {
		t.Error("status 404 was accepted")
	}
}
