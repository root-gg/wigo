package wigo

import (
	"strings"
	"testing"
)

func TestNewProbeResult(t *testing.T) {

	wigo := setupTestWigo(t, "databases")

	probe := NewProbeResult("load", 300, 1, "load too high", "detail")

	if probe.Name != "load" || probe.Status != 300 || probe.ExitCode != 1 {
		t.Errorf("Got %+v, expected the load probe in status 300 with exit code 1", probe)
	}
	if probe.Message != "load too high" || probe.Detail != "detail" {
		t.Errorf("Got message %q and detail %v", probe.Message, probe.Detail)
	}
	if probe.GetHost() != wigo.GetLocalHost() {
		t.Errorf("The probe is not attached to the local host")
	}
	if probe.ProbeDate == "" || probe.Timestamp == 0 {
		t.Errorf("The probe execution date has not been set")
	}
}

func TestNewProbeResultFromJson(t *testing.T) {

	wigo := setupTestWigo(t, "databases")

	payload := []byte(`{"Status":250,"Message":"disk almost full","Detail":{"used":"91%"},"Version":"1.0"}`)
	probe := NewProbeResultFromJson("disk", payload)

	if probe.Name != "disk" {
		t.Errorf("Name = %s, expected the name given to the constructor", probe.Name)
	}
	if probe.Status != 250 || probe.Message != "disk almost full" || probe.Version != "1.0" {
		t.Errorf("Got %+v, expected the payload values", probe)
	}
	if probe.Detail == nil {
		t.Errorf("The probe detail has been dropped")
	}
	// The exit code is reset, it is only meaningful for probes that crashed
	if probe.ExitCode != 0 {
		t.Errorf("ExitCode = %d, expected 0", probe.ExitCode)
	}
	if probe.GetHost() != wigo.GetLocalHost() {
		t.Errorf("The probe is not attached to the local host")
	}
}

// A probe printing garbage must not crash the collector, and must not read as
// better than OK either : it is an error.
func TestNewProbeResultFromInvalidJson(t *testing.T) {

	setupTestWigo(t, "databases")

	probe := NewProbeResultFromJson("broken", []byte("this is not json"))

	if probe == nil {
		t.Fatalf("Expected a probe result even for an invalid payload")
	}
	if probe.Name != "broken" {
		t.Errorf("Name = %s, expected broken", probe.Name)
	}
	if probe.Status != 500 {
		t.Errorf("Status = %d, expected 500", probe.Status)
	}
	if probe.Detail != "this is not json" {
		t.Errorf("Detail = %v, expected the raw output", probe.Detail)
	}
}

// A critical result followed by a warning on stderr used to decode as status 0,
// which every worst-status computation reads as a recovery.
func TestNewProbeResultNeverBelowTheScale(t *testing.T) {

	setupTestWigo(t, "databases")

	cases := map[string][]byte{
		"stderr appended": []byte(`{"Status":300,"Message":"tsd-b DOWN"}` + "\nWide character in print\n"),
		"empty":           []byte(""),
		"no status":       []byte(`{"Message":"forgot the status"}`),
		"status zero":     []byte(`{"Status":0}`),
	}

	for name, payload := range cases {
		if probe := NewProbeResultFromJson("opentsdb", payload); probe.Status != 500 {
			t.Errorf("%s : status = %d, expected 500", name, probe.Status)
		}
	}
}

func TestProbeResultSummary(t *testing.T) {

	setupTestWigo(t, "databases")

	probe := NewProbeResult("load", 300, 0, "load too high", "")
	probe.Detail = map[string]interface{}{"load1": 12.5}

	summary := probe.Summary()

	for _, expected := range []string{"load", "300", "load too high", "load1"} {
		if !strings.Contains(summary, expected) {
			t.Errorf("The summary does not mention %q :\n%s", expected, summary)
		}
	}
}

func TestProbeResultSummaryWithoutDetail(t *testing.T) {

	setupTestWigo(t, "databases")

	probe := NewProbeResult("load", 100, 0, "everything is fine", "")
	probe.Detail = nil

	if summary := probe.Summary(); strings.Contains(summary, "Detail") {
		t.Errorf("The summary should not have a detail section :\n%s", summary)
	}
}

// Metrics are only pushed when OpenTSDB is enabled, and the call must stay
// harmless otherwise.
func TestProbeResultGraphMetricsWithoutOpenTSDB(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	wigo.GetConfig().OpenTSDB.Enabled = false

	probe := NewProbeResult("load", 100, 0, "ok", "")
	probe.Metrics = []interface{}{map[string]interface{}{"Value": 1.0}}

	probe.GraphMetrics()
}

// Names and tags come from remote hosts : none of them may add a field or a
// line to what is written on the OpenTSDB telnet connection.
func TestOpenTsdbPutsCannotBeInjected(t *testing.T) {

	wigo := setupTestWigo(t, "data bases")
	wigo.GetConfig().OpenTSDB.MetricPrefix = "wigo"
	wigo.GetConfig().OpenTSDB.Tags = map[string]string{"dc": "par1"}

	probe := newTestProbe(wigo.GetLocalHost(), "a\ndiediedie", 100)
	probe.Metrics = []interface{}{
		map[string]interface{}{
			"Value": 1.0,
			"Tags": map[string]interface{}{
				"k":  "v\nput forged.metric 1700000000 42 hostname=victim",
				"dc": "other",
				"%s": "x",
			},
		},
	}

	puts := probe.openTsdbPuts()
	if len(puts) != 1 {
		t.Fatalf("Got %d puts, expected one", len(puts))
	}

	line := puts[0].ToString()
	if strings.ContainsAny(line, "\n\r%") {
		t.Errorf("Got %q, expected a single line with no format verb", line)
	}
	if !strings.HasPrefix(line, "put wigo.a_diediedie ") {
		t.Errorf("Got %q, expected the metric name to be sanitised", line)
	}
	for _, expected := range []string{" dc=par1 ", " group=data_bases ", " k=v_put_forged.metric_1700000000_42_hostname_victim "} {
		if !strings.Contains(line, expected) {
			t.Errorf("Got %q, expected it to contain %q", line, expected)
		}
	}
}

// A custom probe sending a field of another type keeps its status
func TestNewProbeResultSkipsAFieldOfTheWrongType(t *testing.T) {
	result := NewProbeResultFromJson("custom", []byte(`{"Status": 200, "Message": "fine", "Version": 1.2}`))
	if result.Status != 200 || result.Message != "fine" {
		t.Errorf("Got %d %q, expected 200 \"fine\"", result.Status, result.Message)
	}

	result = NewProbeResultFromJson("custom", []byte(`{"Status": "200"}`))
	if result.Status != 500 {
		t.Errorf("Got %d for a status that is not a number, expected 500", result.Status)
	}
}
