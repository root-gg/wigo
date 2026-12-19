package wigo

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"errors"
	"runtime"
	"sort"
	"strings"

	"github.com/Masterminds/squirrel"
	"github.com/docopt/docopt-go"
	"github.com/fatih/color"
	uuid "github.com/nu7hatch/gouuid"
	"github.com/root-gg/gopentsdb"
	_ "modernc.org/sqlite"
)

// Static global object
var LocalWigo *Wigo

type Wigo struct {
	Uuid    string
	Version string
	IsAlive bool

	GlobalStatus  int
	GlobalMessage string

	LocalHost   *Host
	RemoteWigos *concurrentMapWigos

	Hostname           string
	config             *Config
	locker             *sync.RWMutex
	logfilehandle      *os.File
	gopentsdb          *gopentsdb.OpenTsdb
	disabledProbes     map[string]bool
	disabledProbesLock *sync.RWMutex
	uuidObj            *uuid.UUID
	sqlLiteConn        *sql.DB
	sqlLiteLock        *sync.Mutex

	push       *PushServer
	LastUpdate int64

	// A stand-in for a host not heard of since this wigo started
	stub bool
}

var Version = "##VERSION##"

func NewWigo(config *Config) (this *Wigo, err error) {
	this = new(Wigo)

	this.config = config

	this.IsAlive = true
	this.Version = Version
	this.GlobalStatus = 100
	this.GlobalMessage = "OK"
	log.Printf("Wigo version is : %s", this.Version)

	// Load uuid
	if _, err = os.Stat(this.config.Global.UuidFile); err == nil {
		if uuidBytes, err := os.ReadFile(this.config.Global.UuidFile); err == nil {
			this.Uuid = string(uuidBytes)
		} else {
			log.Fatalf("Unable to read uuid file : %s", err)
		}
	} else {
		// Create UUID
		this.uuidObj, err = uuid.NewV4()
		if err != nil {
			log.Fatalf("Failed to create uuid : %s", err)
		} else {
			this.Uuid = this.uuidObj.String()
			log.Printf("Wigo uuid is : %s", this.Uuid)
		}

		// Save UUID
		uuidFile, err := os.OpenFile(this.config.Global.UuidFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err == nil {
			uuidFile.Write([]byte(this.Uuid))
			uuidFile.Close()
		} else {
			log.Fatalf("Failed to create uuid file : %s", err)
		}
	}

	// Get hostname
	if this.config.Global.Hostname == "" {
		// Get hostname
		localHostname, err := os.Hostname()
		if err == nil {
			this.config.Global.Hostname = localHostname
		} else {
			log.Println("Couldn't get hostname for local machine, using localhost")
			this.config.Global.Hostname = "localhost"
		}
	}

	// Get groupname
	if this.config.Global.Group == "" {
		this.config.Global.Group = "local"
	}

	// Init LocalHost
	this.Hostname = this.config.Global.Hostname
	this.LocalHost = NewHost()
	this.LocalHost.Name = this.config.Global.Hostname
	this.LocalHost.Group = this.config.Global.Group
	this.LocalHost.Labels = UsableLabels(this.config.Labels)
	this.LocalHost.parentWigo = this

	// Init RemoteWigos list
	this.RemoteWigos = NewConcurrentMapWigos()

	// Private vars
	this.locker = new(sync.RWMutex)
	this.disabledProbes = make(map[string]bool)
	this.disabledProbesLock = new(sync.RWMutex)

	return
}

// sqliteDSN sets the pragmas on every pooled connection; WAL lets reads run
// alongside writes.
func sqliteDSN(path string) string {
	if path == ":memory:" || strings.Contains(path, "_journal_mode") {
		return path
	}

	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}

	return path + separator + "_busy_timeout=5000&_journal_mode=WAL&_synchronous=NORMAL"
}

func InitWigo() (err error) {
	// Args
	usage := fmt.Sprintf(`wigo %s

Usage:
	wigo
	wigo [options]

Options:
	-h 	--help
	-v 	--version
	-c, --config CONFIG		Specify config file
`, Version)

	// Parse args
	configFile := "/etc/wigo/wigo.conf"

	arguments, _ := docopt.ParseArgs(usage, os.Args[1:], Version)

	for key, value := range arguments {
		if _, ok := value.(string); ok {
			if key == "--config" {
				configFile = value.(string)
			}
		}
	}

	loaded, err := LoadConfig(configFile)
	if err != nil {
		return err
	}

	LocalWigo, err = NewWigo(loaded)
	if err != nil {
		return err
	}

	config := LocalWigo.GetConfig()

	// Log file
	LocalWigo.InitOrReloadLogger()

	// Test probes directory
	_, err = os.Stat(config.Global.ProbesDirectory)
	if err != nil {
		return err
	}

	if err = prepareProbesStateDirectory(config.Global.ProbesStatePath()); err != nil {
		return err
	}

	// Init channels
	InitChannels()

	// Rpc
	if LocalWigo.config.PushServer.Enabled {
		runtime.GOMAXPROCS(runtime.NumCPU())
		LocalWigo.push = NewPushServer(LocalWigo.config.PushServer)
	}

	// OpenTSDB
	if LocalWigo.config.OpenTSDB.Enabled {
		if LocalWigo.gopentsdb, err = gopentsdb.NewOpenTsdb(config.OpenTSDB.Address, config.OpenTSDB.SslEnabled, config.OpenTSDB.Deduplication, config.OpenTSDB.BufferSize); err != nil {
			log.Fatal(err)
		}
		gopentsdb.Verbose(config.Global.Debug)
	}

	// SqlLite
	LocalWigo.sqlLiteLock = new(sync.Mutex)
	LocalWigo.sqlLiteConn, err = sql.Open("sqlite", sqliteDSN(LocalWigo.config.Global.Database))
	if err != nil {
		log.Fatalf("Fail to init sqllite database %s : %s", LocalWigo.config.Global.Database, err)
	}

	sqlStmt := `
    CREATE TABLE IF NOT EXISTS logs (id integer not null primary key, date timestamp, level int, grp text, host text, probe text, message text) ;
    `
	_, err = LocalWigo.sqlLiteConn.Exec(sqlStmt)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	_, err = LocalWigo.sqlLiteConn.Exec(createDisabledProbesTable)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	_, err = LocalWigo.sqlLiteConn.Exec(createSuppressionsTable)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	err = prepareApiTokensTable(LocalWigo.sqlLiteConn)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	_, err = LocalWigo.sqlLiteConn.Exec(createMetricsTable)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	if err = migrateLegacyMetrics(LocalWigo.sqlLiteConn, LocalWigo.GetHostname()); err != nil {
		log.Fatalf("Fail to migrate the metrics table : %s\n", err)
	}

	_, err = LocalWigo.sqlLiteConn.Exec(createStatusChangesTable)
	if err != nil {
		log.Fatalf("Fail to create table in sqlite database : %s\n", err)
	}

	// Launch cleaning routing
	go func() {
		for {
			ts := time.Now().Unix() - 86400*30
			sqlStmt := `DELETE FROM logs WHERE date < ?;`

			maxRetries := 3
			backoffDelays := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond}

			var err error
			for attempt := 0; attempt < maxRetries; attempt++ {
				LocalWigo.sqlLiteLock.Lock()
				_, err = LocalWigo.sqlLiteConn.Exec(sqlStmt, ts)
				LocalWigo.sqlLiteLock.Unlock()

				if err == nil {
					break
				}

				// Check if error is SQLITE_BUSY or database locked
				errStr := err.Error()
				isBusyError := strings.Contains(errStr, "SQLITE_BUSY")

				if !isBusyError || attempt == maxRetries-1 {
					// Not a busy error or last attempt, log and break
					log.Printf("Fail to clean logs in database : %s\n", err)
					break
				}

				// Wait before retry
				time.Sleep(backoffDelays[attempt])
			}

			time.Sleep(time.Hour)
		}
	}()

	// UP / DOWN
	go func() {
		for {
			checkRemotesAlive(time.Now().Unix(), int64(config.Global.AliveTimeout))
			time.Sleep(time.Second)
		}
	}()

	return nil
}

// checkRemotesAlive is one pass of the UP / DOWN loop
func checkRemotesAlive(now int64, aliveTimeout int64) {
	for item := range LocalWigo.RemoteWigos.IterBuffered() {
		host := item.Val.(*Wigo)
		stale := host.LastUpdate < now-aliveTimeout

		// An answer waiting behind another remote's merge is still an answer
		if stale && host.IsAlive && !mergePending(item.Key) {
			host.Down()
		} else if !stale && !host.IsAlive {
			host.Up()
		}
	}
}

// Factory

func GetLocalWigo() *Wigo {
	return LocalWigo
}

// Constructors

func NewWigoFromJson(ba []byte, checkRemotesDepth int) (this *Wigo, e error) {

	this = new(Wigo)
	this.RemoteWigos = NewConcurrentMapWigos()

	err := json.Unmarshal(ba, this)
	if err != nil {
		return nil, err
	}

	// Sent by another machine : anything below may be missing
	budget := maxRemoteTreeSize
	if err := this.checkTree(&budget); err != nil {
		return nil, err
	}

	if checkRemotesDepth != 0 {
		this = this.EraseRemoteWigos(checkRemotesDepth)
	}

	this.SetParentHostsInProbes()

	// For backward compatibility
	if this.Hostname == "" {
		this.Hostname = this.LocalHost.Name
	}

	return
}

// Hosts and probes one remote's answer may carry. Its merge runs under the
// global lock and writes a row per changed probe, so it has to stay bounded.
const maxRemoteTreeSize = 100000

// checkTree refuses a decoded tree with a missing host or a null entry, or more
// than budget hosts and probes, and links every host to its wigo, nested ones
// included.
func (this *Wigo) checkTree(budget *int) error {
	if this == nil || this.LocalHost == nil {
		return errors.New("not a wigo : no LocalHost")
	}

	// Null is what an older wigo may send for an empty map
	if this.LocalHost.Probes == nil {
		this.LocalHost.Probes = NewConcurrentMapProbes()
	}
	if this.RemoteWigos == nil {
		this.RemoteWigos = NewConcurrentMapWigos()
	}
	// Left without shards when the value was not an object
	if len(this.LocalHost.Probes.ConcurrentMap) == 0 || len(this.RemoteWigos.ConcurrentMap) == 0 {
		return fmt.Errorf("wigo %q : Probes or RemoteWigos is not an object", this.Hostname)
	}

	if *budget -= 1 + this.LocalHost.Probes.Count(); *budget < 0 {
		return fmt.Errorf("more than %d hosts and probes in one answer", maxRemoteTreeSize)
	}

	this.LocalHost.SetParentWigo(this)

	for item := range this.LocalHost.Probes.IterBuffered() {
		if probe, ok := item.Val.(*ProbeResult); !ok || probe == nil {
			return fmt.Errorf("wigo %q : probe %q is null", this.Hostname, item.Key)
		}
	}

	for item := range this.RemoteWigos.IterBuffered() {
		remote, _ := item.Val.(*Wigo)
		if err := remote.checkTree(budget); err != nil {
			return err
		}
	}

	return nil
}

// Status setters
func (this *Wigo) Down() {
	this.GlobalStatus = 999
	this.LocalHost.Status = 999
	this.GlobalMessage = "DOWN"
	this.IsAlive = false

	// Send notification
	PublishEvent(LiveEvent{Type: EventHost, Host: this.Hostname, Status: 500})
	RecordStatusTransition(StatusChange{
		Host: this.Hostname, Group: this.GetGroup(),
		Was: 100, Now: 500, Message: "the host stopped answering",
	})

	// A host that is gone is as bad as it gets : an ack taken while it was
	// merely critical does not cover it going away entirely.
	SendNotification(NewNotificationFromMessageForHost(
		fmt.Sprintf("Host %s DOWN", this.Hostname), this.Hostname, this.GetGroup()).SetStatus(500))

	// Add a log
	LocalWigo.AddLog(this, CRITICAL, fmt.Sprintf("Wigo %s DOWN", this.Hostname))
}

func (this *Wigo) Up() {
	this.GlobalMessage = "UP"
	this.IsAlive = true

	// Send notification
	PublishEvent(LiveEvent{Type: EventHost, Host: this.Hostname, Status: 100})
	RecordStatusTransition(StatusChange{
		Host: this.Hostname, Group: this.GetGroup(),
		Was: 500, Now: 100, Message: "the host is answering again",
	})

	// Back up, which clears whatever was acknowledged about it being down
	SendNotification(NewNotificationFromMessageForHost(
		fmt.Sprintf("Host %s UP", this.Hostname), this.Hostname, this.GetGroup()).SetStatus(100))

	// Add a log
	LocalWigo.AddLog(this, INFO, fmt.Sprintf("Wigo %s UP", this.Hostname))
}

// Recompute statuses
func (this *Wigo) RecomputeGlobalStatus() {

	this.GlobalStatus = 0
	hasProbe := false

	// Local probes
	for item := range this.LocalHost.Probes.IterBuffered() {
		probe := item.Val.(*ProbeResult)
		hasProbe = true

		if probe.Status > this.GlobalStatus {
			this.GlobalStatus = probe.Status
		}
	}

	// Same as Host.RecomputeStatus : no probe is not an error. A master that
	// only aggregates remotes and runs none of its own is a normal setup, and
	// it used to report itself as being in error.
	if !hasProbe {
		this.GlobalStatus = 100
	}

	return
}

// Getters
func (this *Wigo) GetLocalHost() *Host {
	return this.LocalHost
}

// Group of the host represented by this wigo instance
func (this *Wigo) GetGroup() string {
	if this.LocalHost == nil {
		return ""
	}

	return this.LocalHost.Group
}

func (this *Wigo) GetConfig() *Config {
	return this.config
}

func (this *Wigo) GetHostname() string {
	return this.Hostname
}

func (this *Wigo) GetOpenTsdb() *gopentsdb.OpenTsdb {
	return this.gopentsdb
}

func (this *Wigo) Deduplicate(remoteWigo *Wigo) (err error) {

	for item := range remoteWigo.RemoteWigos.IterBuffered() {
		uuid := item.Key
		wigo := item.Val.(*Wigo)
		if uuid != wigo.Uuid {
			return errors.New(fmt.Sprintf("Remote wigo %s uuid mismatch ...", wigo.GetHostname()))
		}
		if wigo.Uuid != "" && this.Uuid == wigo.Uuid {
			log.Printf("Try to add a remote wigo %s with same uuid as me, Discarding.", wigo.GetHostname())
			remoteWigo.RemoteWigos.Remove(uuid)
		}
		if _, ok := this.RemoteWigos.Get(uuid); ok {
			log.Printf("Found a duplicate wigo %s, Discarding.", wigo.GetHostname())
			remoteWigo.RemoteWigos.Remove(uuid)
		}
		if err := this.Deduplicate(wigo); err != nil {
			return err
		}
	}
	return
}

// hostnamesIn maps the name of every host of a tree to its uuid
func hostnamesIn(root *Wigo, into map[string]string) {
	if root.GetHostname() != "" {
		into[root.GetHostname()] = root.Uuid
	}
	for item := range root.RemoteWigos.IterBuffered() {
		hostnamesIn(item.Val.(*Wigo), into)
	}
}

// claimHostnames keeps one host per name. Alerting state is keyed by name, so
// a second host using it would count towards, or mute, the first one's.
// A tree whose top host takes a held name is refused, nested hosts that do are
// dropped. A stand-in never heard of since start gives way to a live host.
func (this *Wigo) claimHostnames(remoteWigo *Wigo) bool {
	name := remoteWigo.GetHostname()

	for item := range this.RemoteWigos.IterBuffered() {
		other := item.Val.(*Wigo)
		if item.Key != remoteWigo.Uuid && other.stub && name != "" && other.GetHostname() == name {
			log.Printf("Remote wigo %q takes the name %q from wigo %s, not heard of since start", remoteWigo.Uuid, name, item.Key)
			this.RemoteWigos.Remove(item.Key)
		}
	}

	// The host itself, polled or pushing, wins over a copy nested elsewhere
	if remoteWigo.Uuid != "" {
		for item := range this.RemoteWigos.IterBuffered() {
			if item.Key != remoteWigo.Uuid {
				removeNestedUuid(item.Val.(*Wigo), remoteWigo.Uuid)
			}
		}
	}

	held := map[string]string{this.GetHostname(): this.Uuid}
	for item := range this.RemoteWigos.IterBuffered() {
		if item.Key != remoteWigo.Uuid {
			hostnamesIn(item.Val.(*Wigo), held)
		}
	}

	if holder, taken := held[name]; taken && holder != remoteWigo.Uuid {
		log.Printf("Remote wigo %q reports the name %q, already used by wigo %s. Discarding. "+
			"If that host was reinstalled, remove the old one.", remoteWigo.Uuid, name, holder)
		return false
	}
	if name != "" {
		held[name] = remoteWigo.Uuid
	}

	dropNestedNameClashes(remoteWigo, held)

	return true
}

func removeNestedUuid(parent *Wigo, uuid string) {
	for item := range parent.RemoteWigos.IterBuffered() {
		if item.Key == uuid {
			log.Printf("Wigo %s is watched directly, dropping the copy nested under %q", uuid, parent.GetHostname())
			parent.RemoteWigos.Remove(item.Key)
			continue
		}
		removeNestedUuid(item.Val.(*Wigo), uuid)
	}
}

// dropNestedNameClashes drops a nested host whose name is already taken, even
// by its own uuid elsewhere : a copy could vouch for a parent it invented.
// Alive and recently updated hosts are kept first, so the choice is stable.
func dropNestedNameClashes(parent *Wigo, held map[string]string) {
	nested := make([]*Wigo, 0, parent.RemoteWigos.Count())
	for item := range parent.RemoteWigos.IterBuffered() {
		nested = append(nested, item.Val.(*Wigo))
	}
	sort.SliceStable(nested, func(i, j int) bool {
		if nested[i].IsAlive != nested[j].IsAlive {
			return nested[i].IsAlive
		}
		if nested[i].LastUpdate != nested[j].LastUpdate {
			return nested[i].LastUpdate > nested[j].LastUpdate
		}
		return nested[i].Uuid < nested[j].Uuid
	})

	for _, host := range nested {
		name := host.GetHostname()

		if holder, taken := held[name]; taken && name != "" {
			log.Printf("Remote wigo %q reports a host named %q, already used by wigo %s. Discarding it.",
				parent.GetHostname(), name, holder)
			parent.RemoteWigos.Remove(host.Uuid)
			continue
		}
		if name != "" {
			held[name] = host.Uuid
		}
	}

	for _, host := range nested {
		if _, kept := parent.RemoteWigos.Get(host.Uuid); kept {
			dropNestedNameClashes(host, held)
		}
	}
}

// Answers waiting for or inside AddOrUpdateRemoteWigo, by uuid
var pendingMerges = struct {
	sync.Mutex
	byUuid map[string]int
}{byUuid: make(map[string]int)}

func markMergePending(uuid string, delta int) {
	pendingMerges.Lock()
	defer pendingMerges.Unlock()

	if pendingMerges.byUuid[uuid] += delta; pendingMerges.byUuid[uuid] <= 0 {
		delete(pendingMerges.byUuid, uuid)
	}
}

func mergePending(uuid string) bool {
	pendingMerges.Lock()
	defer pendingMerges.Unlock()

	return pendingMerges.byUuid[uuid] > 0
}

// AddOrUpdateRemoteWigo merges the state a remote sent, and reports whether it
// was accepted.
func (this *Wigo) AddOrUpdateRemoteWigo(remoteWigo *Wigo) bool {

	markMergePending(remoteWigo.Uuid, 1)
	defer markMergePending(remoteWigo.Uuid, -1)

	this.Lock()
	defer this.Unlock()

	// Test if remote is not me :D
	if remoteWigo.Uuid != "" && this.Uuid == remoteWigo.Uuid {
		log.Printf("Try to add a remote wigo %s with same uuid as me.. Discarding..", remoteWigo.GetHostname())
		return false
	}
	if err := this.Deduplicate(remoteWigo); err != nil {
		log.Println(err)
		return false
	}
	if !this.claimHostnames(remoteWigo) {
		return false
	}

	// Whether a remote answers is for this wigo to say, never the remote
	remoteWigo.IsAlive = true
	if tmp, ok := this.RemoteWigos.Get(remoteWigo.Uuid); ok {
		oldWigo := tmp.(*Wigo)
		remoteWigo.IsAlive = oldWigo.IsAlive
		this.CompareTwoWigosAndRaiseNotifications(oldWigo, remoteWigo)
	}

	if this.push != nil {
		this.push.authority.UpdateAllowedHostname(remoteWigo.Uuid, remoteWigo.Hostname)
	}

	_remoteWigo := remoteWigo
	_remoteWigo.LastUpdate = time.Now().Unix()
	this.RemoteWigos.Set(remoteWigo.Uuid, _remoteWigo)
	this.RecomputeGlobalStatus()

	// The whole subtree, not just this host : a master of masters sees the
	// hosts two levels down only inside this one, and their timelines are kept
	// here. See RecordHostStatuses.
	RecordHostStatuses(_remoteWigo)

	return true
}

// ForgetRemoteWigo drops a polled remote that now answers under another uuid,
// a reinstall, so the new one can take its name.
func (this *Wigo) ForgetRemoteWigo(uuid string) {
	this.Lock()
	defer this.Unlock()

	this.RemoteWigos.Remove(uuid)
	forgetRemoteEndpoint(uuid)
}

// HoldPlaceForRemote stands in for a polled remote that has not answered since
// this wigo started, so the health loop reports it down like any other. The
// push server does the same for its clients.
func (this *Wigo) HoldPlaceForRemote(key string, name string, since int64) {
	this.Lock()
	defer this.Unlock()

	if _, held := this.RemoteWigos.Get(key); held {
		return
	}

	stub := new(Wigo)
	stub.stub = true
	stub.Uuid = key
	stub.Hostname = name
	stub.IsAlive = true
	stub.GlobalStatus = 100
	stub.LocalHost = NewHost()
	stub.LocalHost.Name = name
	stub.LocalHost.SetParentWigo(stub)
	stub.RemoteWigos = NewConcurrentMapWigos()
	stub.LastUpdate = since
	this.RemoteWigos.Set(key, stub)
}

// ReleasePlaceForRemote drops the stand-in once the remote answered, saying it
// is back when it had been reported down.
func (this *Wigo) ReleasePlaceForRemote(key string) {
	this.Lock()
	tmp, held := this.RemoteWigos.Get(key)
	if held {
		this.RemoteWigos.Remove(key)
	}
	this.Unlock()

	if held && !tmp.(*Wigo).IsAlive {
		tmp.(*Wigo).Up()
	}
}

func (this *Wigo) CompareTwoWigosAndRaiseNotifications(oldWigo *Wigo, newWigo *Wigo) {
	// Detect changes and deleted probes
	if oldWigo.LocalHost != nil {

		for item := range oldWigo.LocalHost.Probes.IterBuffered() {
			probeName := item.Key
			oldProbe := item.Val.(*ProbeResult)

			if tmp, ok := newWigo.LocalHost.Probes.Get(probeName); ok {
				probeWhichStillExistInNew := tmp.(*ProbeResult)

				// Probe still exist in new
				newWigo.LocalHost.SetParentWigo(newWigo)

				// Graph
				probeWhichStillExistInNew.GraphMetrics()

				// Status has changed ? -> Notification
				if oldProbe.Status != probeWhichStillExistInNew.Status {
					NewNotificationProbe(oldProbe, probeWhichStillExistInNew)
				}
			} else {

				// Prob disappeard !
				if newWigo.IsAlive {
					NewNotificationProbe(oldProbe, nil)
				}
			}
		}
	}

	// Detect new probes (only if new wigo is up)
	if newWigo.IsAlive && oldWigo.IsAlive {
		for item := range newWigo.LocalHost.Probes.IterBuffered() {
			probeName := item.Key
			newProbe := item.Val.(*ProbeResult)

			if _, ok := oldWigo.LocalHost.Probes.Get(probeName); !ok {
				NewNotificationProbe(nil, newProbe)
			}
		}
	}

	// Remote Wigos
	for item := range oldWigo.RemoteWigos.IterBuffered() {
		wigoName := item.Key
		oldWigo := item.Val.(*Wigo)

		if tmp, ok := newWigo.RemoteWigos.Get(wigoName); ok {
			wigoStillExistInNew := tmp.(*Wigo)
			// Recursion
			this.CompareTwoWigosAndRaiseNotifications(oldWigo, wigoStillExistInNew)
		}
	}
}

func (this *Wigo) SetParentHostsInProbes() {
	for item := range this.GetLocalHost().Probes.IterBuffered() {
		localProbe := item.Val.(*ProbeResult)
		localProbe.SetHost(this.LocalHost)
	}

	for item := range this.RemoteWigos.IterBuffered() {
		wigo := item.Val.(*Wigo)
		wigo.SetParentHostsInProbes()
	}
}

// Reloads

func (this *Wigo) InitOrReloadLogger() (err error) {
	if this.logfilehandle != nil {
		err = this.logfilehandle.Close()
		if err != nil {
			return err
		}
	}

	f, err := os.OpenFile(LocalWigo.GetConfig().Global.LogFile, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0640)
	if err != nil {
		fmt.Printf("Fail to open logfile %s : %s\n", LocalWigo.GetConfig().Global.LogFile, err)
		return err
	} else {
		LocalWigo.logfilehandle = f
		writer := singleLineWriter{io.MultiWriter(os.Stdout, f)}

		log.SetOutput(writer)
		log.SetPrefix(LocalWigo.GetLocalHost().Name + " ")
	}

	return nil
}

// Locks
func (this *Wigo) Lock() {
	this.locker.Lock()
}

func (this *Wigo) Unlock() {
	this.locker.Unlock()
}

// Logs
func (this *Wigo) AddLog(ressource interface{}, level uint8, message string) (err error) {

	// Instanciate log
	newLog := NewLog(level, message)

	if existingLog, ok := ressource.(*Log); ok {
		newLog = existingLog
	} else {
		newLog = NewLog(level, message)
	}
	log.Printf("%s", message)

	// Type assertion on ressource
	switch v := ressource.(type) {
	case *ProbeResult:
		newLog.Probe = v.Name
		newLog.Level = NOTICE
		newLog.Host = v.GetHost().GetParentWigo().GetHostname()
		newLog.Group = v.GetHost().Group

		// Level
		if v.Status > 100 && v.Status < 200 {
			newLog.Level = INFO
		} else if v.Status >= 200 && v.Status < 300 {
			newLog.Level = WARNING
		} else if v.Status >= 300 && v.Status < 500 {
			newLog.Level = CRITICAL
		} else if v.Status >= 500 {
			newLog.Level = ERROR
		}

	case *Wigo:
		newLog.Host = v.GetHostname()
		newLog.Group = v.GetLocalHost().Group
		newLog.Level = NOTICE

		// Level
		if v.GlobalStatus > 100 && v.GlobalStatus < 200 {
			newLog.Level = INFO
		} else if v.GlobalStatus >= 200 && v.GlobalStatus < 300 {
			newLog.Level = WARNING
		} else if v.GlobalStatus >= 300 && v.GlobalStatus < 500 {
			newLog.Level = CRITICAL
		} else if v.GlobalStatus >= 500 {
			newLog.Level = ERROR
		}

	case string:
		newLog.Group = v
	}

	go newLog.Persist()

	return nil
}

func (this *Wigo) SearchLogs(probe string, hostname string, group string, limit uint64, offset uint64) []*Log {

	// Lock
	LocalWigo.sqlLiteLock.Lock()
	defer LocalWigo.sqlLiteLock.Unlock()

	// Construct SQL Query
	logs := make([]*Log, 0)
	logsQuery := squirrel.Select("date,level,grp,host,probe,message").From("logs")

	if probe != "" {
		logsQuery = logsQuery.Where(squirrel.Eq{"probe": probe})
	}
	if hostname != "" {
		logsQuery = logsQuery.Where(squirrel.Eq{"host": hostname})
	}
	if group != "" {
		logsQuery = logsQuery.Where(squirrel.Eq{"grp": group})
	}

	// Index && Offset
	logsQuery = logsQuery.OrderBy("id DESC")
	logsQuery = logsQuery.Limit(limit)
	logsQuery = logsQuery.Offset(offset)

	// Execute
	rows, err := logsQuery.RunWith(LocalWigo.sqlLiteConn).Query()
	if err != nil {
		log.Printf("Fail to exec query to fetch logs : %s", err)
		return logs
	}

	// Instanciate
	for rows.Next() {
		l := new(Log)

		// Dates are persisted as unix timestamps
		var timestamp int64

		if err := rows.Scan(&timestamp, &l.Level, &l.Group, &l.Host, &l.Probe, &l.Message); err != nil {
			log.Printf("Fail to fetch log row : %s", err)
			return logs
		}

		l.Timestamp = timestamp
		l.Date = time.Unix(timestamp, 0).Format(dateLayout)

		logs = append(logs, l)
	}

	return logs
}

// Serialize
func (this *Wigo) ToJsonString() (string, error) {

	// Send json to socket channel
	j, e := json.Marshal(this)
	if e != nil {
		return "", e
	}

	return string(j), nil
}

// Disabled probes
//
// Probes that asked to be skipped by exiting with the special code 13. This is
// transient state, cleared by a restart, and has nothing to do with a probe an
// operator disabled: that one is expressed in the probes directory itself.
//
// DisableProbe is called from the probe execution goroutines while
// IsProbeDisabled is read by the scheduling loops, hence the lock.

func (this *Wigo) GetDisabledProbes() []string {
	this.disabledProbesLock.RLock()
	defer this.disabledProbesLock.RUnlock()

	probes := make([]string, 0, len(this.disabledProbes))
	for probeName := range this.disabledProbes {
		probes = append(probes, probeName)
	}
	sort.Strings(probes)

	return probes
}

func (this *Wigo) DisableProbe(probeName string) {
	if probeName == "" {
		return
	}

	this.disabledProbesLock.Lock()
	defer this.disabledProbesLock.Unlock()

	this.disabledProbes[probeName] = true
}

// ClearSkippedProbe puts a probe that asked to be skipped back in the rotation.
//
// Until now the only way out was a restart, which the log line said in as many
// words. Rechecking a probe on demand is that way out : whatever made it bow
// out may well be fixed, and if it is not it exits 13 again on the spot.
func (this *Wigo) ClearSkippedProbe(probeName string) {
	if probeName == "" {
		return
	}

	this.disabledProbesLock.Lock()
	defer this.disabledProbesLock.Unlock()

	delete(this.disabledProbes, probeName)
}

func (this *Wigo) IsProbeDisabled(probeName string) bool {
	this.disabledProbesLock.RLock()
	defer this.disabledProbesLock.RUnlock()

	return this.disabledProbes[probeName]
}

// Summaries

func (this *Wigo) GenerateSummary(showOnlyErrors bool) (summary string) {

	red := color.New(color.FgRed).SprintfFunc()
	yellow := color.New(color.FgYellow).SprintfFunc()

	summary += fmt.Sprintf("%s running on %s \n", this.Version, this.LocalHost.Name)
	summary += fmt.Sprintf("Local Status 	: %d\n", this.LocalHost.Status)
	summary += fmt.Sprintf("Global Status	: %d\n\n", this.GlobalStatus)

	if this.LocalHost.Status != 100 || !showOnlyErrors {
		summary += "Local probes : \n\n"

		for item := range this.LocalHost.Probes.IterBuffered() {
			probe := item.Val.(*ProbeResult)

			if probe.Status > 100 && probe.Status < 300 {
				summary += yellow("\t%-25s : %d  %s\n", probe.Name, probe.Status, probe.Message)
			} else if probe.Status >= 300 {
				summary += red("\t%-25s : %d  %s\n", probe.Name, probe.Status, probe.Message)
			} else {
				summary += fmt.Sprintf("\t%-25s : %d  %s\n", probe.Name, probe.Status, probe.Message)
			}
		}

		summary += "\n"
	}

	if this.GlobalStatus >= 200 && len(this.RemoteWigos.Items()) > 0 {
		summary += "Remote Wigos : \n\n"
	}

	summary += this.GenerateRemoteWigosSummary(0, showOnlyErrors, this.Version)

	return
}

func (this *Wigo) GenerateRemoteWigosSummary(level int, showOnlyErrors bool, version string) (summary string) {

	red := color.New(color.FgRed).SprintfFunc()
	yellow := color.New(color.FgYellow).SprintfFunc()

	for item := range this.RemoteWigos.IterBuffered() {
		remoteWigo := item.Val.(*Wigo)

		if showOnlyErrors && remoteWigo.GlobalStatus < 200 {
			continue
		}

		// Nice align
		tabs := ""
		for i := 0; i <= level; i++ {
			tabs += "\t"
		}

		// Host down ?
		if !remoteWigo.IsAlive {
			summary += tabs + red(remoteWigo.GetHostname()+" DOWN : \n")
			summary += tabs + red("\t"+remoteWigo.GlobalMessage+"\n")

		} else {
			if remoteWigo.Version != version {
				summary += tabs + remoteWigo.GetHostname() + " ( " + remoteWigo.LocalHost.Name + " ) - " + red(remoteWigo.Version) + ": \n"
			} else {
				summary += tabs + remoteWigo.GetHostname() + " ( " + remoteWigo.LocalHost.Name + " ) - " + remoteWigo.Version + ": \n"
			}
		}

		// Iterate on probes
		for item := range remoteWigo.GetLocalHost().Probes.IterBuffered() {
			currentProbe := item.Val.(*ProbeResult)

			summary += tabs

			if currentProbe.Status > 100 && currentProbe.Status < 300 {
				summary += yellow("\t%-25s : %d  %s\n", currentProbe.Name, currentProbe.Status, currentProbe.Message)
			} else if currentProbe.Status >= 300 {
				summary += red("\t%-25s : %d  %s\n", currentProbe.Name, currentProbe.Status, currentProbe.Message)
			} else {
				summary += fmt.Sprintf("\t%-25s : %d  %s\n", currentProbe.Name, currentProbe.Status, currentProbe.Message)
			}
		}

		nextLevel := level + 1
		summary += "\n"
		summary += remoteWigo.GenerateRemoteWigosSummary(nextLevel, showOnlyErrors, version)
	}

	return
}

func (this *Wigo) FindRemoteWigoByHostname(hostname string) *Wigo {
	var foundWigo *Wigo

	if this.GetHostname() == hostname {
		return this
	}

	for item := range this.RemoteWigos.IterBuffered() {
		name := item.Key
		remoteWigo := item.Val.(*Wigo)

		if name == hostname {
			return remoteWigo
		}

		foundWigo = remoteWigo.FindRemoteWigoByHostname(hostname)
		if foundWigo != nil {
			return foundWigo
		}
	}

	return foundWigo
}

func (this *Wigo) ListRemoteWigosNames() []string {
	list := make([]string, 0)

	if this.Uuid == LocalWigo.Uuid {
		list = append(list, this.GetHostname())
	}
	for item := range this.RemoteWigos.IterBuffered() {
		wigo := item.Val.(*Wigo)
		list = append(list, wigo.GetHostname())
		remoteList := wigo.ListRemoteWigosNames()
		list = append(list, remoteList...)
	}

	return list
}

func (this *Wigo) ListProbes() []string {
	list := make([]string, 0)

	for item := range this.LocalHost.Probes.IterBuffered() {
		probeName := item.Key

		list = append(list, probeName)
	}

	return list
}

// Erase RemoteWigos if maximum wanted depth is reached

func (this *Wigo) EraseRemoteWigos(depth int) *Wigo {

	depth = depth - 1

	if depth == 0 {
		this.RemoteWigos = NewConcurrentMapWigos()
		this.RecomputeGlobalStatus()
		return this
	} else {
		for item := range this.RemoteWigos.IterBuffered() {
			remoteWigo := item.Val.(*Wigo)
			remoteWigo.EraseRemoteWigos(depth)
			remoteWigo.RecomputeGlobalStatus()
		}
	}

	return this
}

// Groups

func (this *Wigo) ListGroupsNames() []string {
	list := make([]string, 0)

	if this.Uuid == LocalWigo.Uuid && this.GetLocalHost().Group != "" {
		list = append(list, this.GetLocalHost().Group)
	}

	for item := range this.RemoteWigos.IterBuffered() {
		wigo := item.Val.(*Wigo)

		group := wigo.GetLocalHost().Group

		if !IsStringInArray(group, list) && group != "" {
			list = append(list, wigo.GetLocalHost().Group)
		}

		remoteList := wigo.ListGroupsNames()

		for i := range remoteList {
			if !IsStringInArray(remoteList[i], list) {
				list = append(list, remoteList[i])
			}
		}
	}

	return list
}

func (this *Wigo) GroupSummary(groupName string) (hs []*HostSummary, status int) {
	hs = make([]*HostSummary, 0)

	status = 0

	if this.GetLocalHost().Group == groupName {
		summary := this.GetLocalHost().GetSummary()
		summary.Name = this.GetHostname()
		summary.Status = this.GlobalStatus
		summary.Message = this.GlobalMessage
		summary.IsAlive = this.IsAlive

		hs = append(hs, summary)

		if this.GetLocalHost().Status > status {
			status = this.GetLocalHost().Status
		}

		if this.GlobalStatus > status {
			status = this.GlobalStatus
		}
	}

	for item := range this.RemoteWigos.IterBuffered() {
		wigo := item.Val.(*Wigo)

		subSummaries, subStatus := wigo.GroupSummary(groupName)

		if len(subSummaries) > 0 {
			hs = append(hs, subSummaries...)
		}

		if subStatus > status {
			status = subStatus
		}
	}

	return hs, status
}
