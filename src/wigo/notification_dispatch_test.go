package wigo

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A remote that reports many changed probes at once must not start one
// delivery per probe at the same moment, nor hold up the sender.
func TestNotificationDispatchIsBounded(t *testing.T) {
	setupTestWigo(t, "databases")

	var running, peak atomic.Int32
	release := make(chan struct{})
	var mutex sync.Mutex
	delivered := make([]string, 0)

	deliver := func(notification INotification) {
		now := running.Add(1)
		for {
			old := peak.Load()
			if now <= old || peak.CompareAndSwap(old, now) {
				break
			}
		}
		<-release
		running.Add(-1)

		mutex.Lock()
		delivered = append(delivered, notification.GetMessage())
		mutex.Unlock()
	}

	in := make(chan INotification)
	go dispatchNotifications(in, deliver, 3, 5, 50*time.Millisecond)

	// Never blocks, whatever the backlog
	sent := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			in <- NewNotificationFromMessageForHost("probe changed", "remote", "databases")
		}
		close(sent)
	}()

	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatalf("The sender was held up by the dispatcher")
	}

	close(release)

	// Wait for the count of what did not fit
	dropped := 0
	deadline := time.Now().Add(5 * time.Second)
	for dropped == 0 && time.Now().Before(deadline) {
		mutex.Lock()
		for _, message := range delivered {
			fmt.Sscanf(message, "%d notifications were dropped", &dropped)
		}
		mutex.Unlock()
		time.Sleep(10 * time.Millisecond)
	}

	if got := peak.Load(); got > 3 {
		t.Errorf("Peak of %d deliveries at once, expected at most 3", got)
	}

	mutex.Lock()
	defer mutex.Unlock()

	if dropped == 0 {
		t.Fatalf("Got %v, expected the count of what was dropped", delivered)
	}

	// 3 in the workers and 5 in the backlog, plus the one the dispatcher may
	// still hold when the workers are released
	accepted := len(delivered) - 1
	if accepted < 8 || accepted > 9 || accepted+dropped != 100 {
		t.Errorf("Got %d delivered and %d dropped, expected 8 or 9 and the rest dropped", accepted, dropped)
	}
}

// A dropped problem was never said : the repeat loop has to see it as overdue.
func TestADroppedNotificationIsNotRecordedAsSent(t *testing.T) {
	setupTestWigo(t, "databases")
	defer ForgetNotified("db-1", "load")

	recordNotified("db-1", "load", 1000)

	notification := NewNotificationFromMessageForHost("still wrong", "db-1", "databases").SetStatus(300)
	notification.Probe = "load"
	notificationDropped(notification)

	at, since := notifiedState("db-1", "load")
	if at != 0 {
		t.Errorf("Last notified at %d, expected the drop to undo it", at)
	}
	if since != 1000 {
		t.Errorf("Problem open since %d, expected the escalation clock to be kept", since)
	}
}

// SendApprise returns once its processes ended, so the workers are the bound.
func TestSendAppriseWaitsForItsProcesses(t *testing.T) {
	wigo := setupTestWigo(t, "databases")

	directory := t.TempDir()
	script := filepath.Join(directory, "apprise")
	content := "#!/bin/sh\nsleep 0.3\ntouch " + directory + "/done-$$\n"
	if err := os.WriteFile(script, []byte(content), 0755); err != nil {
		t.Fatalf("Fail to write the fake apprise script : %s", err)
	}

	notifications := wigo.GetConfig().Notifications
	notifications.AppriseEnabled = 1
	notifications.ApprisePath = script
	notifications.AppriseUrls = []string{"one://", "two://"}

	SendApprise(NewNotificationFromMessageForHost("Host db-1 DOWN", "db-1", "databases"))

	done, _ := filepath.Glob(filepath.Join(directory, "done-*"))
	if len(done) != 2 {
		t.Errorf("Got %d finished processes when SendApprise returned, expected 2", len(done))
	}
}
