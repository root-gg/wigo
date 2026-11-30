package wigo

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// A remote may answer anything. Whatever it is must be refused or merged, and
// never stop the process.
func TestNewWigoFromJsonRefusesIncompleteTrees(t *testing.T) {
	refused := map[string]string{
		"empty object":        `{}`,
		"null":                `null`,
		"another api":         `{"error":"not found"}`,
		"null probe":          `{"Uuid":"u1","LocalHost":{"Probes":{"check":null}}}`,
		"null nested remote":  `{"Uuid":"u1","LocalHost":{},"RemoteWigos":{"u2":null}}`,
		"nested without host": `{"Uuid":"u1","LocalHost":{},"RemoteWigos":{"u2":{"Uuid":"u2"}}}`,
		"nested bad probes":   `{"Uuid":"u1","LocalHost":{},"RemoteWigos":{"u2":{"Uuid":"u2","LocalHost":{"Probes":5}}}}`,
		"nested bad remotes":  `{"Uuid":"u1","LocalHost":{},"RemoteWigos":{"u2":{"Uuid":"u2","LocalHost":{},"RemoteWigos":5}}}`,
	}

	for name, body := range refused {
		for _, depth := range []int{0, 1} {
			if _, err := NewWigoFromJson([]byte(body), depth); err == nil {
				t.Errorf("%s at depth %d : accepted, expected an error", name, depth)
			}
		}
	}
}

func TestNewWigoFromJsonAcceptsNullMaps(t *testing.T) {
	setupTestWigo(t, "")

	for _, body := range []string{
		`{"Uuid":"u1","Hostname":"h1","LocalHost":{}}`,
		`{"Uuid":"u1","Hostname":"h1","LocalHost":{"Probes":null},"RemoteWigos":null}`,
	} {
		remote, err := NewWigoFromJson([]byte(body), 0)
		if err != nil {
			t.Fatalf("%s : %s", body, err)
		}

		LocalWigo.AddOrUpdateRemoteWigo(remote)
		LocalWigo.AddOrUpdateRemoteWigo(remote)
	}
}

// Only the top-level host used to get its wigo, so a nested host reporting a
// new probe panicked on the second answer.
func TestNestedHostWithANewProbeMerges(t *testing.T) {
	setupTestWigo(t, "")

	answer := func(probes string) *Wigo {
		body := fmt.Sprintf(`{"Uuid":"u1","Hostname":"sub","IsAlive":true,"LocalHost":{"Name":"sub"},
			"RemoteWigos":{"u2":{"Uuid":"u2","Hostname":"leaf","IsAlive":true,"LocalHost":{"Name":"leaf","Probes":{%s}}}}}`, probes)
		remote, err := NewWigoFromJson([]byte(body), 0)
		if err != nil {
			t.Fatalf("Decoding : %s", err)
		}
		return remote
	}

	LocalWigo.AddOrUpdateRemoteWigo(answer(``))
	LocalWigo.AddOrUpdateRemoteWigo(answer(`"check_disk":{"Name":"check_disk","Status":100}`))

	leaf := LocalWigo.FindRemoteWigoByHostname("leaf")
	if leaf == nil || leaf.LocalHost.Probes.Count() != 1 {
		t.Errorf("The nested host's new probe was not merged")
	}
}

// One answer may not carry more than the merge can handle in a bounded time
func TestNewWigoFromJsonRefusesAnOversizedTree(t *testing.T) {
	var probes strings.Builder
	for i := 0; i <= maxRemoteTreeSize; i++ {
		if i > 0 {
			probes.WriteString(",")
		}
		fmt.Fprintf(&probes, `"p%d":{}`, i)
	}
	body := `{"Uuid":"u1","LocalHost":{"Probes":{` + probes.String() + `}}}`

	if _, err := NewWigoFromJson([]byte(body), 0); err == nil {
		t.Errorf("An answer with %d probes was accepted", maxRemoteTreeSize+1)
	}
}

// A remote whose answer waits behind another remote's long merge is still
// answering, and must not be called down meanwhile.
func TestARemoteWaitingForTheMergeLockStaysUp(t *testing.T) {
	setupTestWigo(t, "")

	victim := newTestRemoteWigo("uuid-victim", "victim", "")
	victim.LastUpdate = time.Now().Unix() - 120
	LocalWigo.RemoteWigos.Set("uuid-victim", victim)

	LocalWigo.Lock()
	done := make(chan bool)
	go func() {
		done <- LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("uuid-victim", "victim", ""))
	}()
	for !mergePending("uuid-victim") {
		time.Sleep(time.Millisecond)
	}

	checkRemotesAlive(time.Now().Unix(), 60)
	alive := victim.IsAlive
	LocalWigo.Unlock()
	<-done

	if !alive {
		t.Errorf("The victim was called down while its answer waited for the lock")
	}

	// Control : nothing pending, it is down
	stale := newTestRemoteWigo("uuid-stale", "stale", "")
	stale.LastUpdate = time.Now().Unix() - 120
	LocalWigo.RemoteWigos.Set("uuid-stale", stale)
	checkRemotesAlive(time.Now().Unix(), 60)
	if stale.IsAlive {
		t.Errorf("A remote that stopped answering was not called down")
	}
}

func remoteWithProbe(uuid string, hostname string, probe string, status int) *Wigo {
	remote := newTestRemoteWigo(uuid, hostname, "")
	remote.LocalHost.Probes.Set(probe, newTestProbe(remote.LocalHost, probe, status))

	return remote
}

// A second remote reporting another host's name must not move that host's
// alerting state : here, mute its probe by making it look like it flaps.
func TestARemoteCannotBorrowAnotherHostsName(t *testing.T) {
	setupFlapTest(t, 5, 3600)
	LocalWigo.config.Notifications.OnProbeChange = true

	LocalWigo.AddOrUpdateRemoteWigo(remoteWithProbe("uuid-db", "db-1", "check_disk", 100))

	for i := 0; i < 6; i++ {
		status := 100 + 100*(i%2)
		if LocalWigo.AddOrUpdateRemoteWigo(remoteWithProbe("uuid-edge", "db-1", "check_disk", status)) {
			t.Fatalf("A second uuid was accepted under the name db-1")
		}
	}

	if state := FlapStateOf("db-1", "check_disk"); state.Transitions != 0 {
		t.Errorf("db-1 has %d transitions it never made", state.Transitions)
	}

	drainNotifications()
	LocalWigo.AddOrUpdateRemoteWigo(remoteWithProbe("uuid-db", "db-1", "check_disk", 300))
	if sent := drainNotifications(); len(sent) != 1 {
		t.Errorf("db-1 going critical sent %d notifications, expected 1", len(sent))
	}
}

func TestANestedHostBorrowingANameIsDropped(t *testing.T) {
	setupTestWigo(t, "")

	LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("uuid-db", "db-1", ""))

	sub := newTestRemoteWigo("uuid-sub", "sub", "")
	sub.RemoteWigos.Set("uuid-fake", newTestRemoteWigo("uuid-fake", "db-1", ""))
	sub.RemoteWigos.Set("uuid-leaf", newTestRemoteWigo("uuid-leaf", "leaf", ""))

	if !LocalWigo.AddOrUpdateRemoteWigo(sub) {
		t.Fatalf("The whole sub-master was refused for one nested host")
	}
	if _, kept := sub.RemoteWigos.Get("uuid-fake"); kept {
		t.Errorf("The nested host named db-1 was kept")
	}
	if _, kept := sub.RemoteWigos.Get("uuid-leaf"); !kept {
		t.Errorf("An innocent nested host was dropped")
	}
}

// A remote reinstalled behind the same address comes back under a new uuid
func TestAForgottenRemoteFreesItsName(t *testing.T) {
	setupTestWigo(t, "")

	LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("uuid-old", "db-1", ""))
	LocalWigo.ForgetRemoteWigo("uuid-old")

	if !LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("uuid-new", "db-1", "")) {
		t.Errorf("The reinstalled remote was refused")
	}
}

// A polled remote already down when this wigo starts is reported down too,
// and back up once it answers.
func TestARemoteSilentSinceStartIsReportedDown(t *testing.T) {
	setupTestWigo(t, "")
	started := time.Now().Unix() - 120

	LocalWigo.HoldPlaceForRemote("http://db1:4000", "db1:4000", started)
	LocalWigo.HoldPlaceForRemote("http://db1:4000", "db1:4000", time.Now().Unix())
	checkRemotesAlive(time.Now().Unix(), 60)

	sent := drainNotifications()
	if len(sent) != 1 || sent[0].GetMessage() != "Host db1:4000 DOWN" {
		t.Fatalf("Got %v, expected db1:4000 reported down once", sent)
	}

	LocalWigo.ReleasePlaceForRemote("http://db1:4000")
	if _, held := LocalWigo.RemoteWigos.Get("http://db1:4000"); held {
		t.Errorf("The stand-in is still listed after the remote answered")
	}
	if sent := drainNotifications(); len(sent) != 1 || sent[0].GetMessage() != "Host db1:4000 UP" {
		t.Errorf("Got %v, expected db1:4000 reported back up", sent)
	}
}

// A host reinstalled under a new uuid takes its name back from the old uuid's
// stand-in, restored at start and never heard of since.
func TestALiveHostTakesItsNameFromAStandIn(t *testing.T) {
	setupTestWigo(t, "")

	stale := newTestRemoteWigo("old-uuid", "db-1", "")
	stale.stub = true
	stale.IsAlive = false
	LocalWigo.RemoteWigos.Set("old-uuid", stale)

	if !LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("new-uuid", "db-1", "")) {
		t.Fatal("The live host was refused because of a stand-in")
	}
	if _, ok := LocalWigo.RemoteWigos.Get("old-uuid"); ok {
		t.Errorf("The stand-in was kept next to the live host")
	}

	// A host that did answer since start keeps its name
	if LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("third-uuid", "db-1", "")) {
		t.Errorf("A second live host took a held name")
	}
}

// A polled remote watched directly wins over its copy nested under a sub-master
func TestADirectHostRemovesItsNestedCopy(t *testing.T) {
	setupTestWigo(t, "")

	sub := newTestRemoteWigo("sub", "sub", "")
	sub.RemoteWigos.Set("web1", newTestRemoteWigo("web1", "web1", ""))
	if !LocalWigo.AddOrUpdateRemoteWigo(sub) {
		t.Fatal("sub refused")
	}
	if !LocalWigo.AddOrUpdateRemoteWigo(newTestRemoteWigo("web1", "web1", "")) {
		t.Fatal("web1 refused while its only other copy is nested")
	}

	tmp, _ := LocalWigo.RemoteWigos.Get("sub")
	if _, nested := tmp.(*Wigo).RemoteWigos.Get("web1"); nested {
		t.Errorf("The nested copy of web1 was kept")
	}
}
