package wigo

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Notification struct {
	Type     string
	Hostname string
	Group    string
	Message  string
	Date     string
	Summary  string

	// How bad it is, on the probe scale, so a suppression can reason about it.
	// A host going down defaults to the worst.
	Status int

	// The probe this is about, empty when it belongs to none. A repeat about a
	// probe has to carry it, or an ack on that probe could not hold it back.
	Probe string

	// Set on a repeat about a problem left unattended long enough, which sends
	// it to the apprise targets marked Escalation as well.
	Escalated bool

	// An event on this host rather than a status, cf. NewNotice
	notice bool
}

type INotification interface {
	ToJson() ([]byte, error)
	GetMessage() string
	GetSummary() string
	GetHostname() string
	GetGroup() string

	// What the notification is about, so an ack or a silence can be narrower
	// than a whole host. Empty for anything that belongs to no probe.
	GetProbe() string

	// The status being reported, which is what tells an ack whether the
	// situation is still the one that was acknowledged.
	GetStatus() int
}

type NotificationWigo struct {
	*Notification
	OldWigo *Wigo
	NewWigo *Wigo
}
type NotificationProbe struct {
	*Notification
	OldProbe          *ProbeResult
	NewProbe          *ProbeResult
	HostProbesInError []string

	// How steady the probe is. Not serialised : it is about the notification,
	// not about the probe result being reported.
	flap FlapState
}

// Constructors
func NewNotification() (this *Notification) {
	this = new(Notification)
	this.Date = time.Now().Format(dateLayout)
	// Anything that does not say otherwise is treated as bad news, so a message
	// nobody thought about cannot be swallowed by an ack taken on something else
	this.Status = 500
	return
}

func NewNotificationFromMessage(message string) (this *Notification) {
	this = NewNotification()
	this.Message = message
	return
}

func NewNotificationFromMessageForHost(message string, hostname string, group string) (this *Notification) {
	this = NewNotificationFromMessage(message)
	this.Hostname = hostname
	this.Group = group
	return
}

// NewNotice reports an event on this host. It carries no status of any host, so
// it moves no ack, dependency hold or reminder clock.
func NewNotice(message string) (this *Notification) {
	this = NewNotificationFromMessageForHost(message, GetLocalWigo().GetHostname(), GetLocalWigo().GetLocalHost().Group)
	this.notice = true
	return
}

// SetStatus says how bad the news is, on the probe scale, so an ack can tell
// whether the situation is still the one that was acknowledged.
func (this *Notification) SetStatus(status int) *Notification {
	this.Status = status
	return this
}

// SendNotification dispatches a notification unless something says not to.
//
// Every notification goes through here, which is what makes one place enough
// to hold them back. An ack or a silence stops the message and nothing else :
// the status is still computed, still displayed and still logged, so the only
// thing lost is the interruption.
func SendNotification(notification INotification) {
	hostname := notification.GetHostname()
	group := notification.GetGroup()
	probe := notification.GetProbe()
	status := notification.GetStatus()

	if n, ok := notification.(*Notification); ok && n.notice {
		if suppression, held := suppressionFor(hostname, group, probe, status); held {
			log.Printf("Notification held back by the %s on %s : %s",
				suppression.Kind, describeSuppressionTarget(suppression), notification.GetMessage())
			return
		}
		log.Printf("New notification : %s", notification.GetMessage())
		Channels.ChanCallbacks <- notification
		return
	}

	// A situation that changed is not the one anybody acknowledged
	clearAckOn(hostname, group, probe, status)

	if suppression, held := suppressionFor(hostname, group, probe, status); held {
		log.Printf("Notification held back by the %s on %s : %s",
			suppression.Kind, describeSuppressionTarget(suppression), notification.GetMessage())
		return
	}

	// Everything behind a router that is down is unreachable, and none of it is
	// the news. Checked before the rest because it is the reason that explains
	// the most messages at once.
	if parent, held := heldByDependencies(hostname, group, status); held {
		if parent != "" {
			log.Printf("Notification held back, %s sits behind %s which is down : %s",
				hostname, parent, notification.GetMessage())
		} else {
			log.Printf("Notification held back, nobody was told %s had a problem : %s",
				hostname, notification.GetMessage())
		}
		return
	}

	// A probe that keeps changing its mind was called out once and left alone.
	// Checked here rather than where the change is recorded, so a repeat about
	// it is held back too : saying the same unsteady thing every ten minutes is
	// the same noise, more slowly.
	if probe != "" && FlapStateOf(hostname, probe).Flapping {
		log.Printf("Notification held back, probe %s on host %s is flapping : %s",
			probe, hostname, notification.GetMessage())
		return
	}

	// Held, not dropped : nothing is recorded as sent, so the repeat loop says
	// it as soon as the window closes.
	if heldByQuietHours(status) {
		logQuietHours(notification)
		return
	}

	// Back to normal, so the next problem starts its own clock instead of
	// inheriting how long this one had been open.
	if status <= 100 {
		ForgetNotified(hostname, probe)
	} else {
		recordNotified(hostname, probe, time.Now().Unix())
	}

	log.Printf("New notification : %s", notification.GetMessage())
	Channels.ChanCallbacks <- notification
}

func NewNotificationProbe(oldProbe *ProbeResult, newProbe *ProbeResult) (this *NotificationProbe) {
	this = new(NotificationProbe)
	this.Notification = NewNotification()
	this.Type = "Probe"
	this.OldProbe = oldProbe
	this.NewProbe = newProbe

	if oldProbe == nil && newProbe != nil {
		this.Hostname = newProbe.GetHost().GetParentWigo().Hostname
		this.Group = newProbe.GetHost().Group
		this.Message = fmt.Sprintf("New probe %s with status %d detected on host %s", newProbe.Name, newProbe.Status, this.Hostname)

		// The start of its band on a timeline : without it, a probe that
		// appeared critical and stayed there would have no transition at all
		// and would be drawn as nothing.
		RecordStatusTransition(StatusChange{
			Host: this.Hostname, Probe: newProbe.Name, Group: this.Group,
			Was: StatusAbsent, Now: newProbe.Status, Message: newProbe.Message,
		})

		this.Summary += fmt.Sprintf("A new probe %s has been detected on host %s : \n\n", newProbe.Name, this.Hostname)
		this.Summary += fmt.Sprintf("\t%s\n", newProbe.Message)

	} else if oldProbe != nil && newProbe == nil {
		this.Hostname = oldProbe.GetHost().GetParentWigo().Hostname
		this.Group = oldProbe.GetHost().Group

		// It is gone : keeping its history would have it come back flapping for
		// changes it made in a previous life.
		forgetFlapping(this.Hostname, oldProbe.Name)

		RecordStatusTransition(StatusChange{
			Host: this.Hostname, Probe: oldProbe.Name, Group: this.Group,
			Was: oldProbe.Status, Now: StatusAbsent,
			Message: "the probe is gone",
		})
		this.Message = fmt.Sprintf("Probe %s on host %s does not exist anymore. Last status was %d", oldProbe.Name, this.Hostname, oldProbe.Status)

		this.Summary += fmt.Sprintf("Probe %s has been deleted on host %s : \n\n", oldProbe.Name, this.Hostname)
		this.Summary += fmt.Sprintf("Last message was : \n\n%s\n", oldProbe.Message)

	} else if oldProbe != nil && newProbe != nil {
		if newProbe.Status != oldProbe.Status {
			this.Hostname = newProbe.GetHost().GetParentWigo().Hostname
			this.Group = newProbe.GetHost().Group

			this.Message = fmt.Sprintf("Probe %s status changed from %d to %d on host %s", newProbe.Name, oldProbe.Status, newProbe.Status, this.Hostname)

			this.Summary += fmt.Sprintf("Probe %s on host %s : \n\n", oldProbe.Name, this.Hostname)
			this.Summary += fmt.Sprintf("\tOld Status : %d\n", oldProbe.Status)
			this.Summary += fmt.Sprintf("\tNew Status : %d\n\n", newProbe.Status)
			this.Summary += fmt.Sprintf("Message :\n\n\t%s\n\n", newProbe.Message)

			// List parent host probes in error
			this.HostProbesInError = newProbe.parentHost.GetErrorsProbesList()

			// Add Log
			LocalWigo.AddLog(newProbe, INFO, fmt.Sprintf("Probe %s switched from %d to %d : %s", newProbe.Name, oldProbe.Status, newProbe.Status, newProbe.Message))

			// Every change counts towards how steady this probe is, including
			// the ones too mild to be notified about : a probe bouncing between
			// OK and WARNING is exactly as unsteady as one bouncing between OK
			// and CRITICAL, it just shouts less about it.
			RecordStatusTransition(StatusChange{
				Host: this.Hostname, Probe: newProbe.Name, Group: this.Group,
				Was: oldProbe.Status, Now: newProbe.Status, Message: newProbe.Message,
			})

			// The interface hears about it now rather than at its next poll,
			// which is up to a minute of looking at a green screen about a
			// machine that is already down.
			PublishEvent(LiveEvent{
				Type:   EventProbe,
				Host:   this.Hostname,
				Probe:  newProbe.Name,
				Status: newProbe.Status,
			})

			this.flap = RecordStatusChange(this.Hostname, newProbe.Name)
			if this.flap.JustSettled {
				logSettled(this.Hostname, newProbe.Name, this.flap)
			}
		}
	}

	// Log
	log.Printf("New Probe Notification : %s", this.Message)

	// Send ?
	if GetLocalWigo().GetConfig().Notifications.OnProbeChange {
		weSend := false

		if oldProbe != nil && newProbe != nil {
			if newProbe.Status < oldProbe.Status && oldProbe.Status >= GetLocalWigo().GetConfig().Notifications.MinLevelToSend {
				// It's an UP
				weSend = true
			} else if newProbe.Status >= GetLocalWigo().GetConfig().Notifications.MinLevelToSend {
				// It's a DOWN, check if new status is > to MinLevelToSend
				weSend = true
			}
		}

		if weSend {
			// A probe that keeps changing its mind is called out once and then
			// left alone. Said before the send, because the flapping notice is
			// the last thing heard about it until it settles.
			if this.flap.JustStarted {
				log.Printf("%s", describeFlapping(this.Hostname, this.GetProbe(), this.flap))
				LocalWigo.AddLog(newProbe, WARNING, describeFlapping(this.Hostname, this.GetProbe(), this.flap))

				SendNotification(NewNotificationFromMessageForHost(
					describeFlapping(this.Hostname, this.GetProbe(), this.flap),
					this.Hostname, this.Group).SetStatus(newProbe.Status))
				return
			}

			// Through the same door as everything else : a probe notification
			// that skipped it would be the one thing an ack could not hold back
			SendNotification(this)
		}
	}

	return
}

// Getters
func (this *Notification) ToJson() (ba []byte, e error) {
	return json.Marshal(this)
}
func (this *NotificationWigo) ToJson() (ba []byte, e error) {
	return json.Marshal(this)
}
func (this *NotificationProbe) ToJson() (ba []byte, e error) {
	return json.Marshal(this)
}

func (this *Notification) GetSummary() (s string) {
	return this.Summary
}
func (this *NotificationWigo) GetSummary() (s string) {
	return this.Summary
}
func (this *NotificationProbe) GetSummary() (s string) {
	return this.Summary
}

func (this *Notification) GetMessage() string {
	return this.Message
}

func (this *Notification) GetHostname() string {
	return this.Hostname
}

// A plain notification is usually about a host rather than a probe, but a
// repeat carries the probe it is repeating about : without it, acknowledging
// that probe would silence the change and not the repeats.
func (this *Notification) GetProbe() string {
	return this.Probe
}

func (this *Notification) GetStatus() int {
	return this.Status
}

func (this *NotificationProbe) GetProbe() string {
	if this.NewProbe != nil {
		return this.NewProbe.Name
	}
	if this.OldProbe != nil {
		return this.OldProbe.Name
	}

	return ""
}

func (this *NotificationProbe) GetStatus() int {
	if this.NewProbe != nil {
		return this.NewProbe.Status
	}

	// The probe is gone. Nothing worse can be said about it, so an ack on
	// whatever it was doing does not cover its disappearance.
	return 500
}

func (this *Notification) GetGroup() string {
	return this.Group
}

func SendMail(summary string, message string) {

	log.Printf("We're gonna launch mail notif...")

	recipients := GetLocalWigo().GetConfig().Notifications.EmailRecipients
	server := GetLocalWigo().GetConfig().Notifications.EmailSmtpServer
	from := mail.Address{
		Name:    GetLocalWigo().GetConfig().Notifications.EmailFromName,
		Address: GetLocalWigo().GetConfig().Notifications.EmailFromAddress,
	}

	// Returns once every mail is sent, so the delivery workers bound the connections
	var sent sync.WaitGroup
	for i := range recipients {

		to := mail.Address{
			Name:    "",
			Address: recipients[i],
		}

		sent.Add(1)
		go func() {
			defer sent.Done()
			content := mailContent(from, to, message, summary)

			// Connect to the remote SMTP server.
			conn, err := net.DialTimeout("tcp", server, 10*time.Second)
			if err != nil {
				log.Printf("Fail to dial connect to smtp server %s : %s", server, err)
				return
			}
			// A relay that stops answering must not hold a worker
			conn.SetDeadline(time.Now().Add(time.Minute))

			host, _, _ := net.SplitHostPort(server)
			c, err := smtp.NewClient(conn, host)
			if err != nil {
				conn.Close()
				log.Printf("Fail to talk to smtp server %s : %s", server, err)
				return
			}
			defer c.Close()

			// Set the sender and recipient.
			c.Mail(from.Address)
			c.Rcpt(to.Address)

			// Send the email body.
			wc, err := c.Data()
			if err != nil {
				log.Printf("Fail to send DATA to smtp server : %s", err)
				return
			}

			buf := bytes.NewBufferString(content)
			if _, err = buf.WriteTo(wc); err != nil {
				log.Printf("Fail to send notification to %s : %s", to.String(), err)
				return
			}

			if err = wc.Close(); err != nil {
				log.Printf("Fail to send notification to %s : %s", to.String(), err)
				return
			}

			log.Printf(" - Sent to email address %s", to.String())

			c.Quit()
		}()
	}

	sent.Wait()
}

// mailContent builds the mail. The subject is made of hostnames and probe
// names other hosts chose, so it is kept to one encoded header line.
func mailContent(from mail.Address, to mail.Address, message string, summary string) string {
	subject := mime.QEncoding.Encode("utf-8", strings.Join(strings.Fields(message), " "))

	content := "From: " + from.String() + "\r\n"
	content += "To: " + to.String() + "\r\n"
	content += "Subject: " + subject + "\r\n"
	content += "MIME-Version: 1.0\r\n"
	content += "Content-Type: text/plain; charset=utf-8\r\n"
	content += "\r\n"
	content += message
	content += "\r\n"
	content += summary
	content += "\r\n"
	content += fmt.Sprintf("Sent from %s on %s", LocalWigo.GetLocalHost().Name, time.Now().Format(time.RFC3339))

	return content
}

func CallbackHttp(json string) (e error) {

	log.Printf("We're gonna launch http notif...")

	httpUrl := GetLocalWigo().GetConfig().Notifications.HttpUrl
	skipVerify := GetLocalWigo().GetConfig().Notifications.HttpInsecureSkipVerify

	// Create http client with timeout
	c := http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: skipVerify},
			Dial: func(netw, addr string) (net.Conn, error) {
				deadline := time.Now().Add(5 * time.Second)
				c, err := net.DialTimeout(netw, addr, time.Second*5)
				if err != nil {
					return nil, err
				}
				c.SetDeadline(deadline)
				return c, nil
			},
		},
	}

	// Make post values
	postValues := url.Values{}
	postValues.Add("Notification", string(json))

	// Make request
	// The url may carry a token, only its scheme and host are logged
	name := redactHttpUrl(httpUrl)

	resp, reqErr := c.PostForm(httpUrl, postValues)
	if reqErr != nil {
		var urlErr *url.Error
		if errors.As(reqErr, &urlErr) {
			reqErr = urlErr.Err
		}
		log.Printf("Error sending callback to url %s : %s", name, reqErr)
		var certErr *tls.CertificateVerificationError
		if errors.As(reqErr, &certErr) {
			log.Printf("The callback's certificate is not trusted : set HttpInsecureSkipVerify = true in [Notifications] for a self-signed endpoint")
		}
		return reqErr
	}
	resp.Body.Close()

	// A refused notification is a failure, so the mail fallback can run
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		log.Printf("Error sending callback to url %s : it answered %s", name, resp.Status)
		return fmt.Errorf("callback answered %s", resp.Status)
	}

	log.Printf(" - Sent to http url : %s", name)

	return nil
}

// redactHttpUrl keeps the scheme and the host of a callback url.
func redactHttpUrl(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return "(unparseable url)"
	}

	redacted := parsed.Scheme + "://" + parsed.Host
	if parsed.User != nil || (parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		redacted += "/..."
	}

	return redacted
}

// redactAppriseUrl keeps only the scheme : in an apprise url even the host can
// be a token, as in slack://token/#channel.
func redactAppriseUrl(raw string) string {
	scheme, _, _ := strings.Cut(raw, "://")
	return scheme + "://..."
}

// appriseConfigFile writes an apprise url to a temporary file only wigo can
// read. The caller removes it.
func appriseConfigFile(appriseUrl string) (string, error) {
	// A second line would be a second url
	if strings.ContainsAny(appriseUrl, "\r\n") {
		return "", fmt.Errorf("the url spans several lines")
	}

	file, err := os.CreateTemp("", "wigo-apprise-*.conf")
	if err != nil {
		return "", err
	}

	_, err = file.WriteString(appriseUrl + "\n")
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}

	return file.Name(), nil
}

// notificationIsEscalated reports whether this one also goes to the people who
// are woken second.
func notificationIsEscalated(notification INotification) bool {
	if plain, ok := notification.(*Notification); ok {
		return plain.Escalated
	}

	return false
}

func SendApprise(notification INotification) {

	log.Printf("We're gonna launch apprise notif...")

	config := GetLocalWigo().GetConfig().Notifications

	// Check if Apprise is enabled
	if config.AppriseEnabled == 0 {
		return
	}

	// Check if URLs are configured
	if len(config.AppriseUrls) == 0 && len(config.AppriseTargets) == 0 {
		log.Printf("Apprise is enabled but no URLs are configured")
		return
	}

	summary := notification.GetSummary()
	message := notification.GetMessage()
	hostname := notification.GetHostname()
	group := notification.GetGroup()

	// Looked up now rather than carried on the notification : labels follow the
	// host's config, and a copy taken when the problem started would route the
	// recovery by what was true an hour ago.
	labels := LabelsOfHostNamed(hostname)

	// Keep only the urls matching the host, group or labels of this notification
	appriseUrls := config.GetAppriseUrls(hostname, group, labels, notificationIsEscalated(notification))
	if len(appriseUrls) == 0 {
		log.Printf("Apprise : no target matching host \"%s\" (group \"%s\", labels %s), notification not sent",
			hostname, group, Selector(labels))
		return
	}

	apprisePath := config.ApprisePath

	// Ensure summary is not empty (Apprise requires it)
	appriseSummary := summary
	if appriseSummary == "" {
		appriseSummary = message
		if appriseSummary == "" {
			appriseSummary = "Wigo notification"
		}
	}

	// One process per url, and back once they all ended, so the delivery
	// workers bound the processes
	var sent sync.WaitGroup
	for _, url := range appriseUrls {
		sent.Add(1)
		go func(appriseUrl string, origin string) {
			defer sent.Done()

			name := redactAppriseUrl(appriseUrl) + origin

			// The url holds a credential : a 0600 file, not the command line
			configFile, err := appriseConfigFile(appriseUrl)
			if err != nil {
				log.Printf("Error sending apprise notification to %s : %s", name, err)
				return
			}
			defer os.Remove(configFile)

			// Create context with timeout (10 seconds)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			cmd := exec.CommandContext(ctx, apprisePath, "-v", "-t", message, "-b", appriseSummary, "--config", configFile)

			// Execute command
			output, err := cmd.CombinedOutput()
			if err != nil {
				log.Printf("Error sending apprise notification to %s : %s", name, err)
				if len(output) > 0 {
					log.Printf("Apprise verbose output for %s : %s", name, strings.ReplaceAll(string(output), appriseUrl, name))
				}
				return
			}

			log.Printf(" - Sent to apprise url : %s", name)
		}(url.Url, url.Origin())
	}

	sent.Wait()
}

// How many notifications are delivered at once, and how many may wait. A
// monitored host decides how many notifications exist, so neither is open.
const (
	notificationWorkers = 8
	notificationBacklog = 1024
)

// DispatchNotifications hands each notification to deliver, from a fixed
// number of workers. The sender holds the tree lock, so this never makes it
// wait : what does not fit is dropped, logged, and said later as a count.
func DispatchNotifications(notifications chan INotification, deliver func(INotification)) {
	dispatchNotifications(notifications, deliver, notificationWorkers, notificationBacklog, 10*time.Second)
}

func dispatchNotifications(notifications chan INotification, deliver func(INotification), workers int, backlog int, every time.Duration) {
	queue := make(chan INotification, backlog)
	for i := 0; i < workers; i++ {
		go func() {
			for notification := range queue {
				deliver(notification)
			}
		}()
	}

	ticker := time.NewTicker(every)
	defer ticker.Stop()

	dropped := 0
	for {
		select {
		case notification := <-notifications:
			select {
			case queue <- notification:
			default:
				dropped++
				notificationDropped(notification)
			}

		case <-ticker.C:
			if dropped == 0 {
				continue
			}

			select {
			case queue <- NewNotificationFromMessage(fmt.Sprintf(
				"%d notifications were dropped, too many arrived at once. See the log", dropped)):
				dropped = 0
			default:
			}
		}
	}
}

// notificationDropped forgets that a dropped problem was notified, so the
// repeat loop says it at its next pass instead of a whole interval later.
func notificationDropped(notification INotification) {
	log.Printf("Notification dropped, too many waiting to be sent : %s", notification.GetMessage())

	if notification.GetStatus() <= 100 {
		return
	}

	key := notifyKey(notification.GetHostname(), notification.GetProbe())

	lastNotified.Lock()
	defer lastNotified.Unlock()

	delete(lastNotified.at, key)
}
