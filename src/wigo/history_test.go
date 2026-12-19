package wigo

import (
	"strings"
	"testing"
	"time"
)

func setupHistoryTest(t *testing.T) {
	t.Helper()

	setupTestWigo(t, "databases")
	LocalWigo.config.Global.MetricsRetentionDays = 7

	// What was already pushed is remembered across a whole process, so one test
	// would otherwise decide what the next one is allowed to record.
	lastPushedMetric.Lock()
	lastPushedMetric.at = make(map[string]int64)
	lastPushedMetric.Unlock()
}

func recordAt(t *testing.T, probe string, at int64, metrics ...interface{}) {
	t.Helper()

	result := NewProbeResult(probe, 100, 0, "fine", "")
	result.Timestamp = at
	result.Metrics = metrics
	result.SetHost(LocalWigo.GetLocalHost())

	RecordProbeMetrics(result)
}

func metric(value float64, tags map[string]interface{}) interface{} {
	entry := map[string]interface{}{"Value": value}
	if tags != nil {
		entry["Tags"] = tags
	}
	return entry
}

// The point of the whole thing : the answer to "was it already climbing an hour
// ago" used to be no.
func TestWhatAProbeMeasuredIsKept(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	for i := int64(0); i < 5; i++ {
		recordAt(t, "load", now-300+i*60, metric(float64(i), map[string]interface{}{"load": "load1"}))
	}

	series, err := ProbeMetrics("load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 {
		t.Fatalf("Got %+v, expected one series", series)
	}
	if series[0].Tags["load"] != "load1" {
		t.Errorf("Got %+v, expected the probe's own tags", series[0].Tags)
	}
	if len(series[0].Points) != 5 {
		t.Errorf("Got %d points, expected 5", len(series[0].Points))
	}
}

// Two sets of tags are two lines on a graph, not one.
func TestTagsSeparateTheSeries(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	recordAt(t, "load", now-60,
		metric(1, map[string]interface{}{"load": "load1"}),
		metric(5, map[string]interface{}{"load": "load5"}))

	series, err := ProbeMetrics("load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 2 {
		t.Fatalf("Got %d series, expected one per tag set", len(series))
	}
	// Sorted, so two reads of the same window draw the same graph
	if series[0].Tags["load"] != "load1" || series[1].Tags["load"] != "load5" {
		t.Errorf("Got %+v and %+v, expected them in tag order", series[0].Tags, series[1].Tags)
	}
}

// Go map iteration is deliberately random. Unsorted, the same series would be
// split across as many rows as it has moods.
func TestTheSameTagsAlwaysProduceTheSameKey(t *testing.T) {
	first := encodeMetricTags(map[string]interface{}{"b": "2", "a": "1", "c": "3"})

	for i := 0; i < 20; i++ {
		if again := encodeMetricTags(map[string]interface{}{"c": "3", "a": "1", "b": "2"}); again != first {
			t.Fatalf("Got %q then %q for the same tags", first, again)
		}
	}
	if first != "a=1,b=2,c=3" {
		t.Errorf("Got %q", first)
	}

	if encodeMetricTags(nil) != "" || encodeMetricTags(map[string]interface{}{}) != "" {
		t.Errorf("No tags should encode to nothing")
	}
}

func TestDecodeMetricTags(t *testing.T) {
	tags := decodeMetricTags("a=1,b=2")
	if len(tags) != 2 || tags["a"] != "1" || tags["b"] != "2" {
		t.Errorf("Got %+v", tags)
	}

	if len(decodeMetricTags("")) != 0 {
		t.Errorf("Nothing should decode to no tags")
	}
}

// A week at one point a minute is ten thousand points, which no browser should
// be asked to draw. The bucket carries what the average hid.
func TestPointsAreBucketedAndKeepTheirRange(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	// Ten minutes of values, one a minute, with one spike
	for i := int64(0); i < 10; i++ {
		value := float64(1)
		if i == 4 {
			value = 100
		}
		recordAt(t, "load", now-600+i*60, metric(value, nil))
	}

	series, err := ProbeMetrics("load", now-600, now, 2)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 {
		t.Fatalf("Got %+v", series)
	}
	if len(series[0].Points) > 3 {
		t.Errorf("Got %d points, expected them bucketed", len(series[0].Points))
	}

	// The spike has to survive being averaged, or a graph quietly erases the
	// thing that woke somebody up
	highest := float64(0)
	for _, point := range series[0].Points {
		if point.Max > highest {
			highest = point.Max
		}
	}
	if highest != 100 {
		t.Errorf("Got a maximum of %v, expected the spike to still be visible", highest)
	}
}

func TestOnlyTheWindowAskedForIsRead(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	recordAt(t, "load", now-7200, metric(1, nil))
	recordAt(t, "load", now-60, metric(2, nil))

	series, err := ProbeMetrics("load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 || len(series[0].Points) != 1 {
		t.Fatalf("Got %+v, expected only the recent one", series)
	}
	if series[0].Points[0].Value != 2 {
		t.Errorf("Got %v, expected the value inside the window", series[0].Points[0].Value)
	}
}

// A store that never forgets is a disk that fills up.
func TestAgedMetricsAreDropped(t *testing.T) {
	setupHistoryTest(t)
	LocalWigo.config.Global.MetricsRetentionDays = 1

	now := time.Now().Unix()
	recordAt(t, "load", now-86400*3, metric(1, nil))
	recordAt(t, "load", now-60, metric(2, nil))

	dropAgedMetrics()

	series, err := ProbeMetrics("load", now-86400*7, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 || len(series[0].Points) != 1 {
		t.Fatalf("Got %+v, expected the old point to be gone", series)
	}
	if series[0].Points[0].Value != 2 {
		t.Errorf("Got %v, expected the recent one to have been kept", series[0].Points[0].Value)
	}
}

// Nothing about the monitoring depends on this, so turning it off has to be a
// real option rather than a slow leak.
func TestNothingIsKeptWhenRetentionIsZero(t *testing.T) {
	setupHistoryTest(t)
	LocalWigo.config.Global.MetricsRetentionDays = 0

	recordAt(t, "load", time.Now().Unix(), metric(1, nil))

	series, err := ProbeMetrics("load", time.Now().Unix()-3600, time.Now().Unix(), 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 0 {
		t.Errorf("Got %+v, expected nothing to have been kept", series)
	}
}

// A probe reporting something that is not a number must not derail the write,
// nor take the rest of the result down with it.
func TestWhatIsNotANumberIsSkipped(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	recordAt(t, "weird", now-60,
		map[string]interface{}{"Value": "not a number"},
		"not even a map",
		metric(7, nil))

	series, err := ProbeMetrics("weird", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 || len(series[0].Points) != 1 || series[0].Points[0].Value != 7 {
		t.Errorf("Got %+v, expected only the readable one", series)
	}
}

func TestProbeMetricsRefusesWhatItCannotAnswer(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()

	if _, err := ProbeMetrics("../../etc/passwd", now-3600, now, 300); err == nil {
		t.Errorf("A traversing probe name should be refused")
	}
	if _, err := ProbeMetrics("load", now, now-3600, 300); err == nil {
		t.Errorf("A window that ends before it starts should be refused")
	}
}

// A host that pushes cannot be asked anything, so the moment its measurements
// arrive is the only moment they can be written down. Half a fleet had no
// graphs at all before this, and the screen answered a 501 saying why.
func TestAPushingClientsMeasurementsAreKept(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	client := newTestRemoteWigo("uuid-push", "behind-nat", "frontend")

	// Oldest first, which is the order a client actually pushes them in
	for i := int64(4); i >= 0; i-- {
		probe := newTestProbe(client.LocalHost, "load", 100)
		probe.Timestamp = now - i*60
		probe.Metrics = []interface{}{metric(float64(i), map[string]interface{}{"metric": "load5"})}
		client.LocalHost.Probes.Set("load", probe)

		RecordPushedMetrics(client)
	}

	series, err := ProbeMetricsOf("behind-nat", "load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 {
		t.Fatalf("Got %+v, expected one series", series)
	}
	if len(series[0].Points) != 5 {
		t.Errorf("Got %d points, expected the five that were pushed", len(series[0].Points))
	}
}

// One host's measurements must not answer for another's : the graph would show
// a machine that was never asked about.
func TestOneHostsMeasurementsDoNotAnswerForAnother(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	recordAt(t, "load", now-60, metric(1, nil))

	client := newTestRemoteWigo("uuid-push", "behind-nat", "frontend")
	probe := newTestProbe(client.LocalHost, "load", 100)
	probe.Timestamp = now - 60
	probe.Metrics = []interface{}{metric(42, nil)}
	client.LocalHost.Probes.Set("load", probe)
	RecordPushedMetrics(client)

	local, err := ProbeMetricsOf(LocalWigo.GetHostname(), "load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(local) != 1 || len(local[0].Points) != 1 || local[0].Points[0].Value != 1 {
		t.Errorf("Got %+v, expected only what was measured here", local)
	}

	pushed, err := ProbeMetricsOf("behind-nat", "load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(pushed) != 1 || len(pushed[0].Points) != 1 || pushed[0].Points[0].Value != 42 {
		t.Errorf("Got %+v, expected only what the client sent", pushed)
	}

	// And a host nobody recorded anything for has nothing, rather than
	// everything.
	if other, err := ProbeMetricsOf("someone-else", "load", now-3600, now, 300); err != nil || len(other) != 0 {
		t.Errorf("Got %+v (%v), expected nothing", other, err)
	}
}

// The one-row-per-point table of 1.1.0 and before moves to the series storage :
// raw points while they are recent, rollups for all of it.
func TestALegacyMetricsTableIsMigrated(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()

	createLegacyMetrics(t, true)
	for _, row := range []struct {
		host  string
		value float64
		at    int64
	}{
		{LocalWigo.GetHostname(), 7, now - 60},
		{LocalWigo.GetHostname(), 3, now - 3*86400},
		{"behind-nat", 9, now - 60},
	} {
		if _, err := LocalWigo.sqlLiteConn.Exec(
			`INSERT INTO metrics(host,probe,tags,value,at) VALUES(?,'load','load=load1',?,?);`,
			row.host, row.value, row.at); err != nil {
			t.Fatalf("Unexpected error : %s", err)
		}
	}

	if err := migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 1); err != nil {
		t.Fatalf("The migration failed : %s", err)
	}

	recent, err := ProbeMetrics("load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(recent) != 1 || len(recent[0].Points) != 1 || recent[0].Points[0].Value != 7 || recent[0].Tags["load"] != "load1" {
		t.Errorf("Got %+v, expected the recent point of this host", recent)
	}

	// Older than the raw retention : only its rollup is left
	if rows := countMetricRows(t, LocalWigo.GetHostname(), "load"); rows != 1 {
		t.Errorf("Got %d raw points, expected only the recent one", rows)
	}
	week, err := ProbeMetrics("load", now-7*86400, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(week) != 1 || len(week[0].Points) != 2 {
		t.Errorf("Got %+v, expected both points over the week", week)
	}

	pushed, err := ProbeMetricsOf("behind-nat", "load", now-3600, now, 300)
	if err != nil || len(pushed) != 1 || pushed[0].Points[0].Value != 9 {
		t.Errorf("Got %+v (%v), expected the pushed host kept apart", pushed, err)
	}

	if hasLegacy, _ := tableHasColumn(LocalWigo.sqlLiteConn, "metrics", "host"); hasLegacy {
		t.Errorf("Expected the legacy table to be dropped")
	}

	// It runs at every startup
	if err := migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 1); err != nil {
		t.Errorf("Running it again failed : %s", err)
	}
}

// Older still, the table had no host : what it holds was measured here.
func TestALegacyTableWithoutHostIsAttributedToThisHost(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()

	createLegacyMetrics(t, false)
	if _, err := LocalWigo.sqlLiteConn.Exec(
		`INSERT INTO metrics(probe,tags,value,at) VALUES('load','',7,?);`, now-60); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}

	if err := migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 1); err != nil {
		t.Fatalf("The migration failed : %s", err)
	}

	series, err := ProbeMetrics("load", now-3600, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 || len(series[0].Points) != 1 || series[0].Points[0].Value != 7 {
		t.Errorf("Got %+v, expected the old row attributed to this host", series)
	}
}

// A bucket can straddle two batches : its rollup is added to, not overwritten.
// A restart resumes where it stopped, without counting a row twice.
func TestTheLegacyMigrationResumesAndAddsUpItsRollups(t *testing.T) {
	setupHistoryTest(t)

	bucket := (time.Now().Unix()/metricsRollupStep)*metricsRollupStep - 2*metricsRollupStep
	createLegacyMetrics(t, true)
	for i, value := range []float64{10, 20, 30} {
		if _, err := LocalWigo.sqlLiteConn.Exec(
			`INSERT INTO metrics(host,probe,tags,value,at) VALUES(?,'load','',?,?);`,
			LocalWigo.GetHostname(), value, bucket+int64(i)*60); err != nil {
			t.Fatalf("Unexpected error : %s", err)
		}
	}

	// The newest row only, then a restart
	if err := withDatabaseLock(func() error {
		return moveLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 2, 3)
	}); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if err := migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 1); err != nil {
		t.Fatalf("The migration failed : %s", err)
	}

	var count int
	var sum, low, high float64
	if err := LocalWigo.sqlLiteConn.QueryRow(`SELECT count, sum, min, max FROM metric_rollups;`).Scan(&count, &sum, &low, &high); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if count != 3 || sum != 60 || low != 10 || high != 30 {
		t.Errorf("Got count %d, sum %v, min %v, max %v, expected 3, 60, 10, 30", count, sum, low, high)
	}
	if rows := countMetricRows(t, LocalWigo.GetHostname(), "load"); rows != 3 {
		t.Errorf("Got %d raw points, expected 3", rows)
	}
}

// Starting must not wait for the legacy rows : 37 M of them kept the HTTP server
// down for minutes. Reads answer meanwhile, from what is already moved.
func TestReadsAnswerDuringTheLegacyMigration(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	createLegacyMetrics(t, true)
	if _, err := LocalWigo.sqlLiteConn.Exec(
		`INSERT INTO metrics(host,probe,tags,value,at) VALUES(?,'load','',1,?);`, LocalWigo.GetHostname(), now-60); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}

	// The migration waits on the lock, as it would behind a long write
	LocalWigo.sqlLiteLock.Lock()
	done := make(chan error, 1)
	go func() { done <- migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), 1) }()

	if _, err := ProbeMetrics("load", now-3600, now, 300); err != nil {
		t.Errorf("Unexpected error : %s", err)
	}
	LocalWigo.sqlLiteLock.Unlock()

	if err := <-done; err != nil {
		t.Fatalf("The migration failed : %s", err)
	}
	if series, err := ProbeMetrics("load", now-3600, now, 300); err != nil || len(series) != 1 {
		t.Errorf("Got %+v (%v), expected the moved point", series, err)
	}
}

func createLegacyMetrics(t *testing.T, withHost bool) {
	t.Helper()

	host := ""
	if withHost {
		host = "host text not null default '',"
	}

	if _, err := LocalWigo.sqlLiteConn.Exec(`
		CREATE TABLE metrics (
			id integer not null primary key,
			` + host + `
			probe text not null,
			tags text not null,
			value real not null,
			at int not null
		) ;
		CREATE INDEX metrics_lookup ON metrics(probe, tags, at) ;`); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	t.Cleanup(func() { _, _ = LocalWigo.sqlLiteConn.Exec(`DROP TABLE IF EXISTS metrics;`) })
}

// Past the raw retention a week is still there, folded in rollups that keep the
// spike the average hides.
func TestOlderPointsAreReadFromTheRollups(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	old := now - 4*86400
	for i, value := range []float64{1, 100, 1} {
		recordAt(t, "load", old+int64(i)*60, metric(value, nil))
	}
	recordAt(t, "load", now-60, metric(2, nil))

	dropAgedMetrics()

	if rows := countMetricRows(t, LocalWigo.GetHostname(), "load"); rows != 1 {
		t.Errorf("Got %d raw points, expected the old ones folded away", rows)
	}

	series, err := ProbeMetrics("load", now-7*86400, now, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 {
		t.Fatalf("Got %+v", series)
	}

	highest := float64(0)
	for _, point := range series[0].Points {
		if point.Max > highest {
			highest = point.Max
		}
	}
	if highest != 100 {
		t.Errorf("Got %+v, expected the spike in the rollups", series[0].Points)
	}

	// A window that old has nothing raw left to read, even with fine buckets
	window, err := ProbeMetrics("load", old-60, old+3600, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(window) != 1 || len(window[0].Points) == 0 {
		t.Errorf("Got %+v, expected the rollups to answer", window)
	}
}

// The same measurement written twice, after a restart forgot it was seen, is
// not counted twice in its rollup.
func TestARepeatedPointIsNotCountedTwice(t *testing.T) {
	setupHistoryTest(t)

	at := (time.Now().Unix()/metricsRollupStep)*metricsRollupStep - metricsRollupStep
	recordAt(t, "load", at, metric(10, nil))
	recordAt(t, "load", at, metric(10, nil))
	recordAt(t, "load", at+60, metric(20, nil))

	var count int
	var sum float64
	if err := LocalWigo.sqlLiteConn.QueryRow(`SELECT count, sum FROM metric_rollups;`).Scan(&count, &sum); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if count != 2 || sum != 30 {
		t.Errorf("Got count %d and sum %v, expected 2 and 30", count, sum)
	}
}

// A graph used to hold the database lock for as long as it read, and a week of
// a busy probe stopped every push and every other graph meanwhile.
func TestAReadDoesNotWaitForTheWriteLock(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	recordAt(t, "load", now-60, metric(1, nil))

	LocalWigo.sqlLiteLock.Lock()
	defer LocalWigo.sqlLiteLock.Unlock()

	done := make(chan error, 1)
	go func() {
		_, err := ProbeMetrics("load", now-3600, now, 300)
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Unexpected error : %s", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("The read waited for the write lock")
	}
}

// A window of a series has to be one range of the key, never a scan of a probe
// across every host : that scan is what froze the graphs on a master.
func TestReadsAreRangesOfTheKey(t *testing.T) {
	setupHistoryTest(t)

	for _, table := range []string{"metric_points", "metric_rollups"} {
		rows, err := LocalWigo.sqlLiteConn.Query(
			`EXPLAIN QUERY PLAN SELECT s.tags, count(*) FROM metric_series s JOIN ` + table + ` x ON x.series = s.id
			 WHERE s.host = 'h' AND s.probe = 'p' AND x.at >= 1 AND x.at <= 2 GROUP BY s.tags;`)
		if err != nil {
			t.Fatalf("Unexpected error : %s", err)
		}

		plan := ""
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatalf("Unexpected error : %s", err)
			}
			plan += detail + "\n"
		}
		rows.Close()

		if !strings.Contains(plan, "PRIMARY KEY (series=? AND at>? AND at<?)") || !strings.Contains(plan, "(host=? AND probe=?)") {
			t.Errorf("Got plan %q for %s, expected a range of the key", plan, table)
		}
	}
}

// A client pushes far more often than its probes run, and each push carries the
// same result again. Writing it every time stored one measurement a dozen times
// -- the master's database growing for nothing, which is the cost the whole
// choice was weighed against.
func TestTheSameMeasurementPushedTwiceIsWrittenOnce(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	client := newTestRemoteWigo("uuid-push", "behind-nat", "frontend")

	probe := newTestProbe(client.LocalHost, "load", 100)
	probe.Timestamp = now - 60
	probe.Metrics = []interface{}{metric(3, nil)}
	client.LocalHost.Probes.Set("load", probe)

	// Twelve pushes between two runs of the probe, which is what a five second
	// interval against a minute one gives.
	for i := 0; i < 12; i++ {
		RecordPushedMetrics(client)
	}

	if rows := countMetricRows(t, "behind-nat", "load"); rows != 1 {
		t.Errorf("Got %d rows, expected the measurement to be written once", rows)
	}

	// And the next run is written, since it is a different measurement
	next := newTestProbe(client.LocalHost, "load", 100)
	next.Timestamp = now
	next.Metrics = []interface{}{metric(4, nil)}
	client.LocalHost.Probes.Set("load", next)
	RecordPushedMetrics(client)

	if rows := countMetricRows(t, "behind-nat", "load"); rows != 2 {
		t.Errorf("Got %d rows, expected the newer measurement to be kept too", rows)
	}

	series, err := ProbeMetricsOf("behind-nat", "load", now-3600, now+60, 300)
	if err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}
	if len(series) != 1 || len(series[0].Points) != 2 {
		t.Errorf("Got %+v, expected the two measurements", series)
	}
}

// A result older than the last one seen is not a new measurement : it is the
// same push arriving out of order, or a client whose clock went back.
func TestAnOlderMeasurementDoesNotReopenTheDoor(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	client := newTestRemoteWigo("uuid-push", "behind-nat", "frontend")

	for _, at := range []int64{now, now - 120} {
		probe := newTestProbe(client.LocalHost, "load", 100)
		probe.Timestamp = at
		probe.Metrics = []interface{}{metric(1, nil)}
		client.LocalHost.Probes.Set("load", probe)
		RecordPushedMetrics(client)
	}

	if rows := countMetricRows(t, "behind-nat", "load"); rows != 1 {
		t.Errorf("Got %d rows, expected only the newest to have been kept", rows)
	}
}

// A client dates its own measurements. One dated far ahead is not kept : it
// would outlive the retention and block every honest one after it.
func TestAMeasurementDatedAheadIsRefused(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	client := newTestRemoteWigo("uuid-push", "behind-nat", "frontend")

	for _, at := range []int64{now + 10*365*86400, now - 60, now + 120} {
		probe := newTestProbe(client.LocalHost, "load", 100)
		probe.Timestamp = at
		probe.Metrics = []interface{}{metric(1, nil)}
		client.LocalHost.Probes.Set("load", probe)
		RecordPushedMetrics(client)
	}

	if rows := countMetricRows(t, "behind-nat", "load"); rows != 2 {
		t.Errorf("Got %d rows, expected the two honest measurements alone", rows)
	}
}

// Rows written ahead before dates were checked are dropped by the retention
func TestMetricsDatedAheadAreDropped(t *testing.T) {
	setupHistoryTest(t)

	now := time.Now().Unix()
	RecordProbeMetricsOf("behind-nat", pushedResult("load", now+10*365*86400))
	RecordProbeMetricsOf("behind-nat", pushedResult("load", now+3600))

	dropAgedMetrics()

	if rows := countMetricRows(t, "behind-nat", "load"); rows != 1 {
		t.Errorf("Got %d rows, expected only the one within a day ahead to be kept", rows)
	}
}

// Revoking a client forgets the last measurement seen from it
func TestRevokingAClientForgetsItsMeasurements(t *testing.T) {
	setupHistoryTest(t)
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "behind-nat")
	authority.AllowClient(testClientUuid)
	alreadyRecorded("behind-nat", "load", time.Now().Unix())

	authority.RevokeClient(testClientUuid)

	lastPushedMetric.Lock()
	defer lastPushedMetric.Unlock()
	if len(lastPushedMetric.at) != 0 {
		t.Errorf("Got %v, expected nothing remembered", lastPushedMetric.at)
	}
}

func pushedResult(probe string, at int64) *ProbeResult {
	result := NewProbeResult(probe, 100, 0, "fine", "")
	result.Timestamp = at
	result.Metrics = []interface{}{metric(1, nil)}
	return result
}

func countMetricRows(t *testing.T, hostname string, probe string) int {
	t.Helper()

	var count int
	row := LocalWigo.sqlLiteConn.QueryRow(
		`SELECT count(*) FROM metric_points p JOIN metric_series s ON s.id = p.series
		 WHERE s.host = ? AND s.probe = ?;`, hostname, probe)
	if err := row.Scan(&count); err != nil {
		t.Fatalf("Unexpected error : %s", err)
	}

	return count
}
