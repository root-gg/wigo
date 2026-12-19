package wigo

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Keeping what the probes measured.
//
// A probe reports a load average, a disk usage, a queue length. Until now all
// of it was thrown away the moment the next run replaced it, unless an OpenTSDB
// was configured -- which means the answer to "was it already climbing an hour
// ago" was no, and the only way to get one was to deploy a time series database
// next to a monitoring tool that already has one open.
//
// So it is written down, in the sqlite that is already there, bounded by a
// retention. Nothing about the monitoring depends on it : losing this table
// loses history and nothing else.
//
// A wigo keeps its own, and a master reads a polled remote's through that
// remote's api, the same way it reads its schedule. Storing the whole fleet's
// series on the master would write everything twice and make its database grow
// with the size of the fleet, which is exactly the thing that pushes people
// towards a separate stack.
//
// With one exception, and it is not a softening of that rule but the only place
// it cannot hold : a host that pushes cannot be asked anything, it sits behind
// a NAT. Its measurements arrive here with every push and used to be dropped,
// so half a fleet had no graphs at all and the screen said so in a 501. Those
// are kept, under the name of the host they came from. The growth is bounded by
// the number of pushing clients rather than by the fleet, and those clients are
// precisely the ones with no other way of being read.

const defaultMetricsRetentionDays = 7

// Points reference their series by id (repeating host, probe and tags cost 175
// bytes a row). Raw points for metricsRawRetention, rollups for the whole
// retention. Keyed on (series, at), so a window is one range of the table.
const createMetricsTable = `
    CREATE TABLE IF NOT EXISTS metric_series (
        id integer not null primary key,
        host text not null,
        probe text not null,
        tags text not null,
        UNIQUE (host, probe, tags)
    ) ;
    CREATE TABLE IF NOT EXISTS metric_points (
        series integer not null,
        at int not null,
        value real not null,
        PRIMARY KEY (series, at)
    ) WITHOUT ROWID ;
    CREATE TABLE IF NOT EXISTS metric_rollups (
        series integer not null,
        at int not null,
        count int not null,
        sum real not null,
        min real not null,
        max real not null,
        PRIMARY KEY (series, at)
    ) WITHOUT ROWID ;
    `

// Seconds a rollup covers
const metricsRollupStep = 300

// Raw points kept long enough to draw 24h from them, capped by the retention
const metricsRawRetention = 2 * 86400

// Known series ids, guarded by sqlLiteLock
var metricSeriesIds = make(map[string]int64)

func metricSeriesKey(hostname string, probe string, tags string) string {
	return hostname + "\x00" + probe + "\x00" + tags
}

// Legacy rows moved per transaction, each one holding sqlLiteLock briefly
const legacyMetricsBatch = 50000

// StartLegacyMetricsMigration moves the metrics table of 1.1.0 and before in the
// background: done at startup, 37 M rows kept the HTTP server down for minutes.
func StartLegacyMetricsMigration() {
	go func() {
		if err := migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname(), legacyMetricsBatch); err != nil {
			log.Printf("Fail to migrate the legacy metrics, resuming at next start : %s", err)
		}
	}()
}

// migrateLegacyMetrics moves the legacy table to the series storage, newest rows
// first, then drops it. Each batch deletes what it moved, so a restart resumes
// where it stopped. Rows without a host were measured here.
func migrateLegacyMetrics(db *sql.DB, hostname string, batch int64) error {
	var legacy int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'metrics';`).Scan(&legacy); err != nil {
		return err
	}
	if legacy == 0 {
		return nil
	}

	if metricsRetentionDays() == 0 {
		return withDatabaseLock(func() error {
			_, err := db.Exec(`DROP TABLE metrics;`)
			return err
		})
	}

	hasHost, err := tableHasColumn(db, "metrics", "host")
	if err != nil {
		return err
	}

	// No index left to maintain on every delete, and ADD COLUMN is instant
	err = withDatabaseLock(func() error {
		if _, err := db.Exec(`DROP INDEX IF EXISTS metrics_lookup;`); err != nil {
			return err
		}
		if !hasHost {
			_, err := db.Exec(`ALTER TABLE metrics ADD COLUMN host text not null default '';`)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	var low, high sql.NullInt64
	if err := db.QueryRow(`SELECT min(id), max(id) FROM metrics;`).Scan(&low, &high); err != nil {
		return err
	}

	started := time.Now()
	if low.Valid {
		log.Printf("Metrics : moving about %d legacy points to the series storage, newest first", high.Int64-low.Int64+1)
	}

	lastReport := time.Now()
	for top := high.Int64; low.Valid && top >= low.Int64; top -= batch {
		if err := withDatabaseLock(func() error {
			return moveLegacyMetrics(db, hostname, top-batch, top)
		}); err != nil {
			return err
		}

		if time.Since(lastReport) > 30*time.Second {
			log.Printf("Metrics : %d%% of the legacy points moved", (high.Int64-top)*100/(high.Int64-low.Int64+1))
			lastReport = time.Now()
		}
	}

	err = withDatabaseLock(func() error {
		_, err := db.Exec(`DROP TABLE metrics;`)
		return err
	})
	if err != nil {
		return err
	}

	log.Printf("Metrics : legacy points moved in %s, the space freed is reused rather than given back", time.Since(started).Round(time.Millisecond))

	return nil
}

// moveLegacyMetrics moves the legacy rows with bottom < id <= top. Rollups are
// added to, since a bucket can straddle two batches.
func moveLegacyMetrics(db *sql.DB, hostname string, bottom int64, top int64) error {
	now := time.Now().Unix()
	join := `FROM metrics m JOIN metric_series s
		  ON s.host = COALESCE(NULLIF(m.host, ''), ?) AND s.probe = m.probe AND s.tags = m.tags
		  WHERE m.id > ? AND m.id <= ?`

	statements := []struct {
		query string
		args  []interface{}
	}{
		{`INSERT OR IGNORE INTO metric_series(host, probe, tags)
		  SELECT DISTINCT COALESCE(NULLIF(host, ''), ?), probe, tags FROM metrics WHERE id > ? AND id <= ?;`,
			[]interface{}{hostname, bottom, top}},
		{`INSERT OR IGNORE INTO metric_points(series, at, value) SELECT s.id, m.at, m.value ` + join + ` AND m.at >= ?;`,
			[]interface{}{hostname, bottom, top, now - metricsRawRetentionSeconds()}},
		{`INSERT INTO metric_rollups(series, at, count, sum, min, max)
		  SELECT s.id, (m.at / ?) * ?, count(*), sum(m.value), min(m.value), max(m.value) ` + join + ` AND m.at >= ?
		  GROUP BY s.id, (m.at / ?) * ?
		  ON CONFLICT(series, at) DO UPDATE SET
		      count = count + excluded.count,
		      sum = sum + excluded.sum,
		      min = min(min, excluded.min),
		      max = max(max, excluded.max);`,
			[]interface{}{metricsRollupStep, metricsRollupStep, hostname, bottom, top,
				now - int64(metricsRetentionDays())*86400, metricsRollupStep, metricsRollupStep}},
		{`DELETE FROM metrics WHERE id > ? AND id <= ?;`, []interface{}{bottom, top}},
	}

	transaction, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = transaction.Rollback() }()

	for _, statement := range statements {
		if _, err := transaction.Exec(statement.query, statement.args...); err != nil {
			return err
		}
	}

	return transaction.Commit()
}

func withDatabaseLock(do func() error) error {
	LocalWigo.sqlLiteLock.Lock()
	defer LocalWigo.sqlLiteLock.Unlock()

	return do()
}

func tableHasColumn(db *sql.DB, table string, column string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?);`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}

	return false, rows.Err()
}

// MetricPoint is one measurement, or one bucket of them.
type MetricPoint struct {
	At int64

	// The average over the bucket, and what it hid. A graph drawn on averages
	// alone quietly erases the spike that woke somebody up.
	Value float64
	Min   float64
	Max   float64
}

// MetricSeries is one measured thing over time.
type MetricSeries struct {
	Probe string

	// The probe's own tags, as it reported them.
	Tags map[string]string

	Points []MetricPoint
}

func metricsRetentionDays() int {
	days := GetLocalWigo().GetConfig().Global.MetricsRetentionDays
	if days < 0 {
		return 0
	}

	return days
}

func metricsRawRetentionSeconds() int64 {
	retention := int64(metricsRetentionDays()) * 86400
	if retention < metricsRawRetention {
		return retention
	}

	return metricsRawRetention
}

// RecordProbeMetrics writes down what a probe just measured.
//
// Called for this host's probes only. Failing is logged and never propagated :
// the result is already computed, displayed and notified about, and losing a
// point of history is not a reason to fail any of that.
func RecordProbeMetrics(result *ProbeResult) {
	RecordProbeMetricsOf(GetLocalWigo().GetHostname(), result)
}

// RecordProbeMetricsOf writes down what a probe measured on a named host.
//
// Used for this host, and for the ones that push to it : their measurements
// arrive with every push and there is nowhere else they could be read from.
func RecordProbeMetricsOf(hostname string, result *ProbeResult) {
	if hostname == "" || result == nil || metricsRetentionDays() == 0 {
		return
	}
	if LocalWigo == nil || LocalWigo.sqlLiteConn == nil {
		return
	}

	values, ok := result.Metrics.([]interface{})
	if !ok || len(values) == 0 {
		return
	}

	at := result.Timestamp
	if at == 0 {
		at = time.Now().Unix()
	}

	LocalWigo.sqlLiteLock.Lock()
	defer LocalWigo.sqlLiteLock.Unlock()

	// One transaction for the whole result : a probe reporting five metrics is
	// one thing that happened, and five fsyncs a minute per probe adds up.
	transaction, err := LocalWigo.sqlLiteConn.Begin()
	if err != nil {
		log.Printf("Unable to record the metrics of probe %s : %s", result.Name, err)
		return
	}

	// Ids created here only become known once committed
	created := make(map[string]int64)

	for _, entry := range values {
		metric, ok := entry.(map[string]interface{})
		if !ok {
			continue
		}

		value, ok := metric["Value"].(float64)
		if !ok {
			continue
		}

		tags := encodeMetricTags(metric["Tags"])
		key := metricSeriesKey(hostname, result.Name, tags)
		series, known := metricSeriesIds[key]
		if !known {
			series, known = created[key]
		}
		if !known {
			if series, err = metricSeriesId(transaction, hostname, result.Name, tags); err != nil {
				_ = transaction.Rollback()
				log.Printf("Unable to record the metrics of probe %s : %s", result.Name, err)
				return
			}
			created[key] = series
		}

		if err := recordMetricPoint(transaction, series, at, value); err != nil {
			_ = transaction.Rollback()
			log.Printf("Unable to record the metrics of probe %s : %s", result.Name, err)
			return
		}
	}

	if err := transaction.Commit(); err != nil {
		log.Printf("Unable to record the metrics of probe %s : %s", result.Name, err)
		return
	}

	for key, series := range created {
		metricSeriesIds[key] = series
	}
}

func metricSeriesId(transaction *sql.Tx, hostname string, probe string, tags string) (int64, error) {
	if _, err := transaction.Exec(
		`INSERT INTO metric_series(host, probe, tags) VALUES(?, ?, ?) ON CONFLICT(host, probe, tags) DO NOTHING;`,
		hostname, probe, tags); err != nil {
		return 0, err
	}

	var series int64
	err := transaction.QueryRow(
		`SELECT id FROM metric_series WHERE host = ? AND probe = ? AND tags = ?;`,
		hostname, probe, tags).Scan(&series)

	return series, err
}

// recordMetricPoint writes the point and folds it into its rollup, once only
func recordMetricPoint(transaction *sql.Tx, series int64, at int64, value float64) error {
	written, err := transaction.Exec(
		`INSERT INTO metric_points(series, at, value) VALUES(?, ?, ?) ON CONFLICT(series, at) DO NOTHING;`,
		series, at, value)
	if err != nil {
		return err
	}
	if count, err := written.RowsAffected(); err != nil || count == 0 {
		return err
	}

	_, err = transaction.Exec(
		`INSERT INTO metric_rollups(series, at, count, sum, min, max) VALUES(?, ?, 1, ?, ?, ?)
		 ON CONFLICT(series, at) DO UPDATE SET
		     count = count + 1,
		     sum = sum + excluded.sum,
		     min = min(min, excluded.min),
		     max = max(max, excluded.max);`,
		series, (at/metricsRollupStep)*metricsRollupStep, value, value, value)

	return err
}

// encodeMetricTags turns a probe's tags into the one string that identifies a
// series.
//
// Sorted, so the same set of tags always produces the same key : unsorted, the
// same series would be split in as many rows as go's map iteration has moods.
func encodeMetricTags(raw interface{}) string {
	values, ok := raw.(map[string]interface{})
	if !ok || len(values) == 0 {
		return ""
	}

	pairs := make([]string, 0, len(values))
	for key, value := range values {
		text, ok := value.(string)
		if !ok {
			text = fmt.Sprintf("%v", value)
		}
		pairs = append(pairs, fmt.Sprintf("%s=%s", key, text))
	}

	sort.Strings(pairs)

	return strings.Join(pairs, ",")
}

func decodeMetricTags(encoded string) map[string]string {
	tags := make(map[string]string)
	if encoded == "" {
		return tags
	}

	for _, pair := range strings.Split(encoded, ",") {
		key, value, found := strings.Cut(pair, "=")
		if found {
			tags[key] = value
		}
	}

	return tags
}

// ProbeMetrics reads the history of one probe, bucketed to at most that many
// points per series.
//
// Bucketing is what makes this usable : a week at one point a minute is ten
// thousand points per series, which no browser should be asked to draw and no
// eye can read. Each bucket carries its average and the range it covers, so the
// spike that woke somebody up is still visible after being averaged.
func ProbeMetrics(probe string, since int64, until int64, points int) ([]MetricSeries, error) {
	return ProbeMetricsOf(GetLocalWigo().GetHostname(), probe, since, until, points)
}

// ProbeMetricsOf is the same question asked about a named host, which is how a
// master answers for a client that pushes to it.
func ProbeMetricsOf(hostname string, probe string, since int64, until int64, points int) ([]MetricSeries, error) {
	return probeMetricsContext(context.Background(), hostname, probe, since, until, points)
}

// probeMetricsContext reads without sqlLiteLock, WAL keeps reads and writes
// apart. Holding it used to freeze pushes and graphs during a long read.
func probeMetricsContext(ctx context.Context, hostname string, probe string, since int64, until int64, points int) ([]MetricSeries, error) {
	if LocalWigo == nil || LocalWigo.sqlLiteConn == nil {
		return nil, fmt.Errorf("no database to read metrics from")
	}
	if !IsValidProbeName(probe) {
		return nil, fmt.Errorf("invalid probe name %q", probe)
	}

	if until <= 0 {
		until = time.Now().Unix()
	}
	if since <= 0 || since >= until {
		return nil, fmt.Errorf("the window has to start before it ends")
	}
	if points < 1 {
		points = 1
	}

	bucket := (until - since) / int64(points)
	if bucket < 1 {
		bucket = 1
	}

	// Rollups once a bucket spans one, or once the raw points are gone
	query := `SELECT s.tags, (p.at / ?) * ? AS bucket, avg(p.value), min(p.value), max(p.value)
		 FROM metric_series s JOIN metric_points p ON p.series = s.id
		 WHERE s.host = ? AND s.probe = ? AND p.at >= ? AND p.at <= ?
		 GROUP BY s.tags, bucket
		 ORDER BY s.tags, bucket;`
	from := since

	if bucket >= metricsRollupStep || since < time.Now().Unix()-metricsRawRetentionSeconds() {
		if bucket < metricsRollupStep {
			bucket = metricsRollupStep
		}

		query = `SELECT s.tags, (r.at / ?) * ? AS bucket, sum(r.sum) / sum(r.count), min(r.min), max(r.max)
		 FROM metric_series s JOIN metric_rollups r ON r.series = s.id
		 WHERE s.host = ? AND s.probe = ? AND r.at >= ? AND r.at <= ?
		 GROUP BY s.tags, bucket
		 ORDER BY s.tags, bucket;`

		// The rollup the window starts in
		from = (since / metricsRollupStep) * metricsRollupStep
	}

	rows, err := LocalWigo.sqlLiteConn.QueryContext(ctx, query, bucket, bucket, hostname, probe, from, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byTags := make(map[string]*MetricSeries)
	order := make([]string, 0)

	for rows.Next() {
		var tags string
		var point MetricPoint

		if err := rows.Scan(&tags, &point.At, &point.Value, &point.Min, &point.Max); err != nil {
			continue
		}

		series, known := byTags[tags]
		if !known {
			series = &MetricSeries{
				Probe:  probe,
				Tags:   decodeMetricTags(tags),
				Points: make([]MetricPoint, 0),
			}
			byTags[tags] = series
			order = append(order, tags)
		}

		series.Points = append(series.Points, point)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// In tag order, so two reads of the same window draw the same graph
	sort.Strings(order)

	all := make([]MetricSeries, 0, len(order))
	for _, tags := range order {
		all = append(all, *byTags[tags])
	}

	return all, nil
}

// StartMetricsRetention drops what has aged out.
//
// Hourly rather than continuously : this is a bounded store, not a precise one,
// and an hour of extra rows costs nothing next to waking the disk every minute.
func StartMetricsRetention() {
	days := metricsRetentionDays()
	if days == 0 {
		log.Printf("Metrics : nothing is kept, set MetricsRetentionDays to keep a history")
		return
	}

	log.Printf("Metrics : keeping %d days of what the probes measure", days)

	go func() {
		for {
			dropAgedMetrics()
			time.Sleep(time.Hour)
		}
	}()
}

func dropAgedMetrics() {
	days := metricsRetentionDays()
	if days == 0 || LocalWigo == nil || LocalWigo.sqlLiteConn == nil {
		return
	}

	now := time.Now().Unix()
	oldest := now - int64(days)*86400

	// Rows dated ahead too, which a push client could write before its dates
	// were checked. A day of margin for this host's own clock going back.
	newest := now + 86400

	LocalWigo.sqlLiteLock.Lock()
	defer LocalWigo.sqlLiteLock.Unlock()

	// Through the series, each delete is a range of the key, not a table scan
	statements := []struct {
		query string
		limit int64
	}{
		{`DELETE FROM metric_points WHERE series IN (SELECT id FROM metric_series) AND at < ?;`, now - metricsRawRetentionSeconds()},
		{`DELETE FROM metric_points WHERE series IN (SELECT id FROM metric_series) AND at > ?;`, newest},
		{`DELETE FROM metric_rollups WHERE series IN (SELECT id FROM metric_series) AND at < ?;`, oldest},
		{`DELETE FROM metric_rollups WHERE series IN (SELECT id FROM metric_series) AND at > ?;`, newest},
	}

	for _, statement := range statements {
		if _, err := LocalWigo.sqlLiteConn.Exec(statement.query, statement.limit); err != nil {
			log.Printf("Fail to drop the aged metrics : %s", err)
			return
		}
	}

	// A series nothing is left of, a probe or a host gone
	if _, err := LocalWigo.sqlLiteConn.Exec(
		`DELETE FROM metric_series
		 WHERE NOT EXISTS (SELECT 1 FROM metric_rollups r WHERE r.series = metric_series.id)
		   AND NOT EXISTS (SELECT 1 FROM metric_points p WHERE p.series = metric_series.id);`); err != nil {
		log.Printf("Fail to drop the aged metric series : %s", err)
	}

	metricSeriesIds = make(map[string]int64)
}

// ProbeHistory is what the metrics endpoint answers.
type ProbeHistory struct {
	Hostname string
	Probe    string

	// The window actually read, which is not always the one asked for : a
	// graph has to be able to say what it is showing.
	Since int64
	Until int64

	// How many days this host keeps. Zero means it keeps none, which is why an
	// empty answer is not the same as a probe that measured nothing.
	RetentionDays int

	Series []MetricSeries
}

// HttpProbeMetricsHandler answers the history of one probe of this host.
func HttpProbeMetricsHandler(w http.ResponseWriter, r *http.Request) (int, string) {
	return localMetricsFor(GetLocalWigo().GetHostname(), r)
}

// localMetricsFor answers from this database, for whichever host the series
// were recorded under : this one, or a client that pushes to it.
func localMetricsFor(hostname string, r *http.Request) (int, string) {

	probe := r.PathValue("probe")
	if probe == "" {
		return 404, "No probe name set in url"
	}

	since, until, points, err := parseMetricsWindow(r)
	if err != nil {
		return 400, err.Error()
	}

	series, err := probeMetricsContext(r.Context(), hostname, probe, since, until, points)
	if err != nil {
		return 400, err.Error()
	}

	body, err := json.Marshal(ProbeHistory{
		Hostname:      hostname,
		Probe:         probe,
		Since:         since,
		Until:         until,
		RetentionDays: metricsRetentionDays(),
		Series:        series,
	})
	if err != nil {
		return 500, fmt.Sprintf("Fail to encode the metrics : %s", err)
	}

	return 200, string(body)
}

// HttpHostProbeMetricsHandler answers for any host of the tree.
//
// A remote's history lives on that remote, so this forwards rather than looking
// in a local store that would only ever hold this host's own measurements.
func HttpHostProbeMetricsHandler(w http.ResponseWriter, r *http.Request) (int, string) {

	hostname := r.PathValue("hostname")
	if hostname == "" {
		return 404, "No wigo name set in url"
	}

	if hostname == GetLocalWigo().GetHostname() {
		return HttpProbeMetricsHandler(w, r)
	}

	if !IsValidProbeName(r.PathValue("probe")) {
		return 400, fmt.Sprintf("invalid probe name %q", r.PathValue("probe"))
	}

	// A host that pushes to us cannot be asked, so we answer from what it sent.
	// Nothing is relayed for it : this master is where its history lives.
	if remote := GetLocalWigo().FindRemoteWigoByHostname(hostname); remote != nil {
		if _, polled := remoteEndpointFor(remote.Uuid); !polled {
			return localMetricsFor(hostname, r)
		}
	}

	path := "/api/probes/" + url.PathEscape(r.PathValue("probe")) + "/metrics"

	return forwardToRemote(hostname, "GET", path, r.URL.Query())
}

// parseMetricsWindow reads what to look at, with defaults that draw something
// useful for somebody who just asked for a graph.
func parseMetricsWindow(r *http.Request) (int64, int64, int, error) {
	now := time.Now().Unix()

	since := now - 3600
	if raw := r.URL.Query().Get("since"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid since %q, expected a unix timestamp", raw)
		}
		since = value
	}

	until := now
	if raw := r.URL.Query().Get("until"); raw != "" {
		value, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("invalid until %q, expected a unix timestamp", raw)
		}
		until = value
	}

	// Enough to draw a line, few enough that a browser can. Asking for more is
	// asking for points no screen has pixels for.
	points := 300
	if raw := r.URL.Query().Get("points"); raw != "" {
		value, err := strconv.Atoi(raw)
		if err != nil || value < 1 || value > maxMetricsPoints {
			return 0, 0, 0, fmt.Errorf("invalid points %q, expected between 1 and %d", raw, maxMetricsPoints)
		}
		points = value
	}

	return since, until, points, nil
}

// A cap, because the number of buckets is the number of rows the answer holds
// and a caller should not be able to ask for a million of them.
const maxMetricsPoints = 2000

// The last measurement written down for a host and a probe.
//
// A client pushes far more often than its probes run -- every five seconds
// against every minute is a normal pairing -- and each push carries the same
// result again. Writing it every time stores one measurement a dozen times,
// which is the master's database growing for nothing : the very cost the choice
// of keeping these series here was weighed against.
//
// Kept in memory rather than asked of the database : it is one comparison per
// push against a query per push, and the worst a restart can cost is one
// measurement written twice, which the reading averages away.
var lastPushedMetric = struct {
	sync.Mutex
	at map[string]int64
}{at: make(map[string]int64)}

// alreadyRecorded reports whether this measurement has been seen, and remembers
// it when it has not.
func alreadyRecorded(hostname string, probe string, at int64) bool {
	if at == 0 {
		return false
	}

	lastPushedMetric.Lock()
	defer lastPushedMetric.Unlock()

	key := hostname + "\x00" + probe

	if last, known := lastPushedMetric.at[key]; known && at <= last {
		return true
	}

	lastPushedMetric.at[key] = at

	return false
}

// ForgetPushedMetrics drops what is remembered about a host, so a client that
// goes away does not hold a key forever.
func ForgetPushedMetrics(hostname string) {
	lastPushedMetric.Lock()
	defer lastPushedMetric.Unlock()

	for key := range lastPushedMetric.at {
		if strings.HasPrefix(key, hostname+"\x00") {
			delete(lastPushedMetric.at, key)
		}
	}
}

// How far ahead of this host's clock a pushed measurement may be dated, in seconds
const maxPushedMetricSkew = 600

// RecordPushedMetrics keeps what a pushing client just measured.
//
// A client cannot be asked anything -- it sits behind a NAT -- so the only
// moment its measurements can be written down is the moment they arrive. What
// it sends is the same probe results a polled remote would answer with, so
// nothing new travels : this is a place to put them, not a new thing to send.
func RecordPushedMetrics(remote *Wigo) {
	if remote == nil || remote.LocalHost == nil {
		return
	}

	hostname := remote.GetHostname()
	if hostname == "" || hostname == GetLocalWigo().GetHostname() {
		return
	}

	newest := time.Now().Unix() + maxPushedMetricSkew

	for item := range remote.LocalHost.Probes.IterBuffered() {
		probe, ok := item.Val.(*ProbeResult)
		if !ok {
			continue
		}

		// The client dates its own measurements : one far ahead would outlive
		// the retention and, as the last one seen, block the series
		if probe.Timestamp > newest {
			continue
		}

		// The same result arrives on every push until the probe runs again
		if alreadyRecorded(hostname, probe.Name, probe.Timestamp) {
			continue
		}

		RecordProbeMetricsOf(hostname, probe)
	}
}
