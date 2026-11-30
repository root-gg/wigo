package wigo

import (
	"strings"
	"testing"
)

func setupDependencyTest(t *testing.T, rules ...DependencyConfig) {
	t.Helper()

	setupTestWigo(t, "par1")
	LocalWigo.config.Dependencies = rules

	heldByDependency.Lock()
	heldByDependency.hosts = make(map[string]bool)
	heldByDependency.Unlock()
}

// remoteNamed adds a remote this wigo watches, up or down.
func remoteNamed(t *testing.T, hostname string, alive bool) *Wigo {
	t.Helper()

	remote := newTestRemoteWigo(hostname, hostname, "network")
	remote.IsAlive = alive

	LocalWigo.RemoteWigos.Set(hostname, remote)

	return remote
}

// The whole point : a router goes down and the forty hosts behind it stop
// answering, and none of the forty is the news.
func TestAHostBehindSomethingDownIsHeldBack(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "router-par1", false)

	parent, held := heldByDependencies("web1", "par1", 500)
	if !held {
		t.Fatalf("web1 was reported while the router it sits behind is down")
	}
	if parent != "router-par1" {
		t.Errorf("Got %q, expected the message to name what is actually wrong", parent)
	}
}

// The router itself is the message that has to get out.
func TestTheThingEverythingSitsBehindIsStillReported(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "router-par1", false)

	if _, held := heldByDependencies("router-par1", "network", 500); held {
		t.Errorf("The router was held back, so nobody is told anything at all")
	}
}

func TestNothingIsHeldWhileTheParentIsUp(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "router-par1", true)

	if _, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("web1 was held back while the router is answering")
	}
}

// Forty hosts coming back produce forty "back to normal" messages about
// problems nobody was ever told about : the same storm from the other side.
func TestTheRecoveryOfSomethingNeverReportedIsHeldToo(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "router-par1", false)

	if _, held := heldByDependencies("web1", "par1", 500); !held {
		t.Fatalf("The problem was not held, so this tests nothing")
	}

	// The router is back, so is web1
	remoteNamed(t, "router-par1", true)

	if _, held := heldByDependencies("web1", "par1", 100); !held {
		t.Errorf("web1 was announced as fixed, and nobody knew it was broken")
	}

	// And only once : a later recovery is a real one
	if _, held := heldByDependencies("web1", "par1", 100); held {
		t.Errorf("A later recovery was held back too")
	}
}

// A host whose problem got through has a recovery worth sending.
func TestARealRecoveryGoesThrough(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "router-par1", true)

	if _, held := heldByDependencies("web1", "par1", 100); held {
		t.Errorf("A recovery was held back for a problem that was reported")
	}
}

// A typo costs noise. The other way round it would silently cost the alert.
func TestAParentThisWigoNeverHeardOfCountsAsUp(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"rooter-par1"}})

	if _, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("A rule naming a host nobody watches held a message back")
	}
}

// Both kinds of rule apply : narrowing one with the other would be an exception
// nobody can see in the configuration.
func TestHostAndGroupRulesAddUp(t *testing.T) {
	setupDependencyTest(t,
		DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}},
		DependencyConfig{Host: "web1", DependsOn: []string{"sw-2"}},
	)
	remoteNamed(t, "router-par1", true)
	remoteNamed(t, "sw-2", false)

	parent, held := heldByDependencies("web1", "par1", 500)
	if !held || parent != "sw-2" {
		t.Errorf("Got %q held=%v, expected the switch to hold it back", parent, held)
	}
}

// A host named as its own parent would hold every message about itself for
// ever, which is a configuration nobody meant to write.
func TestAHostCannotSitBehindItself(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Host: "web1", DependsOn: []string{"web1"}})
	remoteNamed(t, "web1", false)

	if _, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("web1 was held back by itself")
	}
}

// Doing nothing at all is exactly what a dependency looks like when it works,
// so a rule that can never do anything has to say so.
func TestRulesThatCanNeverWorkAreReported(t *testing.T) {
	setupDependencyTest(t,
		DependencyConfig{DependsOn: []string{"router-par1"}},
		DependencyConfig{Host: "web1", Group: "par1", DependsOn: []string{"router-par1"}},
		DependencyConfig{Host: "web2"},
	)

	problems := DependencyProblems()
	if len(problems) != 3 {
		t.Fatalf("Got %d problems, expected 3 : %v", len(problems), problems)
	}

	joined := strings.Join(problems, " | ")
	for _, expected := range []string{"neither a Host nor a Group", "also names group", "depends on nothing"} {
		if !strings.Contains(joined, expected) {
			t.Errorf("Expected %q in %s", expected, joined)
		}
	}
}

func TestARuleFreeWigoHoldsNothing(t *testing.T) {
	setupDependencyTest(t)
	remoteNamed(t, "router-par1", false)

	if _, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("Something was held back with no rules configured")
	}
	if problems := DependencyProblems(); len(problems) != 0 {
		t.Errorf("Got %v, expected nothing to report", problems)
	}
}

// A remote listing a dead host it invented, named like a rule's parent, must
// not quiet hosts it does not report.
func TestARemoteCannotInventADeadParent(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})
	remoteNamed(t, "web1", true).LocalHost.Group = "par1"

	evil := newTestRemoteWigo("evil", "evil", "")
	invented := newTestRemoteWigo("invented", "router-par1", "network")
	invented.IsAlive = false
	evil.RemoteWigos.Set("invented", invented)
	LocalWigo.RemoteWigos.Set("evil", evil)

	if parent, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("web1 was held behind %q, which only another remote claims is down", parent)
	}
}

// A sub-master speaks for the hosts behind it, parent included
func TestAParentNestedNextToItsHostIsBelieved(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})

	sub := newTestRemoteWigo("sub", "sub", "")
	router := newTestRemoteWigo("router", "router-par1", "network")
	router.IsAlive = false
	sub.RemoteWigos.Set("router", router)
	sub.RemoteWigos.Set("web1", newTestRemoteWigo("web1", "web1", "par1"))
	LocalWigo.RemoteWigos.Set("sub", sub)

	if _, held := heldByDependencies("web1", "par1", 500); !held {
		t.Errorf("web1 was reported while its sub-master says the router is down")
	}
}

// A remote reporting itself dead is not believed : it is answering
func TestARemoteCannotDeclareItselfDown(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})

	router := newTestRemoteWigo("router", "router-par1", "network")
	router.IsAlive = false
	LocalWigo.AddOrUpdateRemoteWigo(router)

	if _, held := heldByDependencies("web1", "par1", 500); held {
		t.Errorf("web1 was held behind a router that is answering")
	}
}

// Copies of real hosts nested under another remote cannot vouch for each other
func TestNestedCopiesOfRealHostsCannotHoldThem(t *testing.T) {
	setupDependencyTest(t, DependencyConfig{Group: "par1", DependsOn: []string{"router-par1"}})

	sub := newTestRemoteWigo("sub", "sub", "")
	sub.RemoteWigos.Set("router", newTestRemoteWigo("router", "router-par1", "network"))
	sub.RemoteWigos.Set("web1", newTestRemoteWigo("web1", "web1", "par1"))
	if !LocalWigo.AddOrUpdateRemoteWigo(sub) {
		t.Fatal("sub-master refused")
	}

	evil := newTestRemoteWigo("evil", "evil", "")
	deadCopy := newTestRemoteWigo("router", "router-par1", "network")
	deadCopy.IsAlive = false
	deadCopy.LastUpdate = 1 << 40
	evil.RemoteWigos.Set("router", deadCopy)
	evil.RemoteWigos.Set("web1", newTestRemoteWigo("web1", "web1", "par1"))
	if !LocalWigo.AddOrUpdateRemoteWigo(evil) {
		t.Fatal("evil refused as a whole, expected only its copies dropped")
	}

	tmp, _ := LocalWigo.RemoteWigos.Get("evil")
	if tmp.(*Wigo).RemoteWigos.Count() != 0 {
		t.Errorf("Nested copies of real hosts were kept")
	}
	for i := 0; i < 50; i++ {
		if parent, held := heldByDependencies("web1", "par1", 500); held {
			t.Fatalf("web1 held behind %q, a copy only evil reports dead", parent)
		}
	}
}
