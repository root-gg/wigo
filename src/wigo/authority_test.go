package wigo

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestAuthority builds an authority backed by a freshly generated self
// signed certificate, as the push server would use in production.
func newTestAuthority(t *testing.T) *Authority {
	t.Helper()

	directory := t.TempDir()
	certFile := filepath.Join(directory, "wigo.crt")
	keyFile := filepath.Join(directory, "wigo.key")

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("Fail to generate the test private key : %s", err)
	}

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "wigo-test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IsCA:         true,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("Fail to generate the test certificate : %s", err)
	}

	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600); err != nil {
		t.Fatalf("Fail to write the test certificate : %s", err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, pemKey, 0600); err != nil {
		t.Fatalf("Fail to write the test private key : %s", err)
	}

	config := new(PushServerConfig)
	config.SslCert = certFile
	config.SslKey = keyFile
	config.AllowedClientsFile = filepath.Join(directory, "allowed")
	config.MaxWaitingClients = 2

	return NewAuthority(config)
}

const testClientUuid = "7ebd737f-e424-4fd5-77d0-24205f651111"
const otherClientUuid = "7ebd737f-e424-4fd5-77d0-24205f652222"

func TestNewAuthority(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	if len(authority.GetServerCertificate()) == 0 {
		t.Errorf("The server certificate has not been loaded")
	}
	if len(authority.Allowed) != 0 || len(authority.Waiting) != 0 || len(authority.Tokens) != 0 {
		t.Errorf("A brand new authority should have no client")
	}
}

func TestAuthorityWaitingList(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	if err := authority.AddClientToWaitingList(testClientUuid, "db-1"); err != nil {
		t.Fatalf("AddClientToWaitingList() returned an error : %s", err)
	}

	if !authority.IsWaiting(testClientUuid) {
		t.Errorf("The client should be in the waiting list")
	}
	if authority.IsAllowed(testClientUuid) {
		t.Errorf("The client should not be allowed yet")
	}

	// A new client raises a notice about this host, its claimed name in the text only
	notification := <-Channels.ChanCallbacks
	if notification.GetHostname() != "test-host" || !strings.Contains(notification.GetMessage(), "db-1") {
		t.Errorf("Got %s : %s, expected a notice from test-host about db-1", notification.GetHostname(), notification.GetMessage())
	}

	// Registering twice is a no-op and does not notify again
	if err := authority.AddClientToWaitingList(testClientUuid, "db-1"); err != nil {
		t.Errorf("AddClientToWaitingList() returned an error : %s", err)
	}
	if len(Channels.ChanCallbacks) != 0 {
		t.Errorf("The same client has been notified twice")
	}
}

// Anybody may register under the name of a watched host. That must not clear
// its ack or push back its reminder.
func TestAuthorityRegistrationLeavesHostStateAlone(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	ackOn(t, "web-1", "", 300)
	notifiedAt := time.Now().Unix() - 700
	recordNotified("db-1", "", notifiedAt)
	defer ForgetNotified("db-1", "")

	authority.AddClientToWaitingList(testClientUuid, "web-1")
	authority.AddClientToWaitingList(otherClientUuid, "db-1")

	if len(Suppressions()) != 1 {
		t.Errorf("The ack on web-1 has been cleared")
	}
	if at, _ := notifiedState("db-1", ""); at != notifiedAt {
		t.Errorf("The last notification about db-1 moved from %d to %d", notifiedAt, at)
	}
	if len(Channels.ChanCallbacks) != 2 {
		t.Errorf("Got %d notifications, expected one per registration", len(Channels.ChanCallbacks))
	}
}

func TestAuthorityWaitingListIsBounded(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	// MaxWaitingClients is two in the test configuration
	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AddClientToWaitingList(otherClientUuid, "db-2")

	if err := authority.AddClientToWaitingList("7ebd737f-e424-4fd5-77d0-24205f653333", "db-3"); err == nil {
		t.Errorf("Expected an error once the waiting list is full")
	}
	if len(authority.Waiting) != 2 {
		t.Errorf("Got %d waiting clients, expected the list to be capped at 2", len(authority.Waiting))
	}
}

// Both columns of the allowed clients file come from the network
func TestAuthorityRefusesInvalidClients(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)
	authority.config.MaxWaitingClients = 100

	uuids := []string{
		"not-a-uuid",
		"",
		"00000000-0000-0000-0000-000000000000",
		strings.ToUpper(testClientUuid),
		"{" + testClientUuid + "}",
		testClientUuid + "/allow?x=",
		"../../groups/databases/silence?for=8760h&reason=",
		strings.Repeat("\x16\x03\x01", 34),
	}
	for _, uuid := range uuids {
		if err := authority.AddClientToWaitingList(uuid, "db-1"); err == nil {
			t.Errorf("The uuid %q has been accepted", uuid)
		}
		if _, err := authority.GetUuidSignature(uuid, "db-1"); err == nil {
			t.Errorf("The uuid %q has been signed", uuid)
		}
	}

	hostnames := []string{
		"",
		"db-1\n" + otherClientUuid + " ghost",
		"db-1\r",
		" db-1",
		"db-1\x00",
		"db-\xff",
		strings.Repeat("a", 70000),
	}
	for _, hostname := range hostnames {
		if err := authority.AddClientToWaitingList(testClientUuid, hostname); err == nil {
			t.Errorf("The hostname %q has been accepted", hostname)
		}
	}

	if waiting, _ := authority.Snapshot(); len(waiting) != 0 {
		t.Errorf("Got %v, expected nothing in the waiting list", waiting)
	}
}

// An admitted client renaming itself cannot add a line to the file, drop its
// entry, or make the file unreadable
func TestAuthorityUpdateAllowedHostnameKeepsTheFileLoadable(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AllowClient(testClientUuid)

	for _, hostname := range []string{"db-1\n" + otherClientUuid + " ghost", "", strings.Repeat("a", 70000)} {
		authority.UpdateAllowedHostname(testClientUuid, hostname)
	}

	reloaded := NewAuthority(authority.config)
	_, allowed := reloaded.Snapshot()
	if len(allowed) != 1 || allowed[testClientUuid] != "db-1" {
		t.Errorf("Got %v, expected db-1 alone", allowed)
	}
}

// Whatever the file holds, the daemon starts
func TestAuthorityLoadAllowedListSkipsBadLines(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	content := strings.Repeat("a", 70000) + "\n" +
		"00000000-0000-0000-0000-000000000000 zero\n" +
		"junk " + otherClientUuid + " prefixed\n" +
		testClientUuid + " db-1 \r\n"
	if err := os.WriteFile(authority.config.AllowedClientsFile, []byte(content), 0600); err != nil {
		t.Fatalf("Fail to write the allowed clients file : %s", err)
	}

	reloaded := NewAuthority(authority.config)
	_, allowed := reloaded.Snapshot()
	if len(allowed) != 1 || allowed[testClientUuid] != "db-1" {
		t.Errorf("Got %v, expected db-1 alone", allowed)
	}
}

// The secret hash is an optional third column, a hostname may hold spaces
func TestAuthorityLoadAllowedListSecrets(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	content := testClientUuid + " db 1 " + hashClientSecret("secret") + "\n" +
		otherClientUuid + " db-2\n"
	if err := os.WriteFile(authority.config.AllowedClientsFile, []byte(content), 0600); err != nil {
		t.Fatalf("Fail to write the allowed clients file : %s", err)
	}

	reloaded := NewAuthority(authority.config)
	_, allowed := reloaded.Snapshot()
	if allowed[testClientUuid] != "db 1" || allowed[otherClientUuid] != "db-2" {
		t.Errorf("Got %v", allowed)
	}
	if reloaded.CheckSecret(testClientUuid, "other") || !reloaded.CheckSecret(testClientUuid, "secret") {
		t.Errorf("The secret of the first client has not been loaded")
	}
	if !reloaded.CheckSecret(otherClientUuid, "") {
		t.Errorf("A client with no secret is refused")
	}
}

func TestAuthorityAllowClient(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	// A client has to be in the waiting list first
	if err := authority.AllowClient(testClientUuid); err == nil {
		t.Errorf("Expected an error for an unknown client")
	}

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	if err := authority.AllowClient(testClientUuid); err != nil {
		t.Fatalf("AllowClient() returned an error : %s", err)
	}

	if !authority.IsAllowed(testClientUuid) {
		t.Errorf("The client should be allowed")
	}
	if authority.IsWaiting(testClientUuid) {
		t.Errorf("The client should have left the waiting list")
	}
}

// The allowed list is persisted so clients survive a restart.
func TestAuthorityAllowedListPersistence(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AllowClient(testClientUuid)

	reloaded := NewAuthority(authority.config)

	if !reloaded.IsAllowed(testClientUuid) {
		t.Fatalf("The allowed client has not been reloaded")
	}
	if reloaded.Allowed[testClientUuid] != "db-1" {
		t.Errorf("Hostname = %s, expected db-1", reloaded.Allowed[testClientUuid])
	}
}

// Lines that are not a "uuid hostname" pair are skipped instead of aborting the
// whole load.
func TestAuthorityLoadAllowedListIgnoresInvalidLines(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	content := "# a comment\n" + testClientUuid + " db-1\ngarbage\n\n"
	if err := os.WriteFile(authority.config.AllowedClientsFile, []byte(content), 0600); err != nil {
		t.Fatalf("Fail to write the allowed clients file : %s", err)
	}

	reloaded := NewAuthority(authority.config)

	if len(reloaded.Allowed) != 1 || !reloaded.IsAllowed(testClientUuid) {
		t.Errorf("Got %v, expected only the valid line to be loaded", reloaded.Allowed)
	}
}

func TestAuthorityUpdateAllowedHostname(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AllowClient(testClientUuid)

	authority.UpdateAllowedHostname(testClientUuid, "db-1-renamed")
	if authority.Allowed[testClientUuid] != "db-1-renamed" {
		t.Errorf("Hostname = %s, expected db-1-renamed", authority.Allowed[testClientUuid])
	}

	// The change is persisted right away
	reloaded := NewAuthority(authority.config)
	if reloaded.Allowed[testClientUuid] != "db-1-renamed" {
		t.Errorf("Hostname = %s, expected the new hostname to be persisted", reloaded.Allowed[testClientUuid])
	}

	// An unknown client is ignored
	authority.UpdateAllowedHostname(otherClientUuid, "db-2")
	if _, ok := authority.Allowed[otherClientUuid]; ok {
		t.Errorf("An unknown client has been added to the allowed list")
	}
}

func TestAuthorityRevokeClient(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AllowClient(testClientUuid)

	token, err := authority.GetToken(testClientUuid)
	if err != nil {
		t.Fatalf("GetToken() returned an error : %s", err)
	}

	wigo.RemoteWigos.Set(testClientUuid, newTestRemoteWigo(testClientUuid, "db-1", "databases"))

	authority.RevokeClient(testClientUuid)

	if authority.IsAllowed(testClientUuid) {
		t.Errorf("The client is still allowed")
	}
	// Its tokens are revoked and its data is dropped
	if err := authority.VerifyToken(testClientUuid, token); err == nil {
		t.Errorf("The token of a revoked client is still valid")
	}
	if _, ok := wigo.RemoteWigos.Get(testClientUuid); ok {
		t.Errorf("The data of the revoked client has not been removed")
	}

	// The revocation is persisted
	reloaded := NewAuthority(authority.config)
	if reloaded.IsAllowed(testClientUuid) {
		t.Errorf("The revoked client came back after a reload")
	}
}

func TestAuthorityRevokeWaitingClient(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.RevokeClient(testClientUuid)

	if authority.IsWaiting(testClientUuid) {
		t.Errorf("The client is still in the waiting list")
	}
}

func TestAuthorityUuidSignature(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	signature, err := authority.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	if len(signature) == 0 {
		t.Fatalf("The signature is empty")
	}

	if err := authority.VerifyUuidSignature(testClientUuid, signature); err != nil {
		t.Errorf("The signature of the uuid is not valid : %s", err)
	}

	// A signature is bound to one uuid and cannot be replayed for another
	if err := authority.VerifyUuidSignature(otherClientUuid, signature); err == nil {
		t.Errorf("A signature has been accepted for another uuid")
	}

	// A forged signature is rejected
	forged := make([]byte, len(signature))
	copy(forged, signature)
	forged[0] ^= 0xff
	if err := authority.VerifyUuidSignature(testClientUuid, forged); err == nil {
		t.Errorf("A forged signature has been accepted")
	}

	// A signature made by another authority is rejected
	other := newTestAuthority(t)
	otherSignature, err := other.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	if err := authority.VerifyUuidSignature(testClientUuid, otherSignature); err == nil {
		t.Errorf("A signature from another authority has been accepted")
	}
}

func TestAuthorityTokens(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	token, err := authority.GetToken(testClientUuid)
	if err != nil {
		t.Fatalf("GetToken() returned an error : %s", err)
	}

	if err := authority.VerifyToken(testClientUuid, token); err != nil {
		t.Errorf("The token is not valid : %s", err)
	}
	// A token belongs to a single client
	if err := authority.VerifyToken(otherClientUuid, token); err == nil {
		t.Errorf("The token has been accepted for another client")
	}
	if err := authority.VerifyToken(testClientUuid, "unknown-token"); err == nil {
		t.Errorf("An unknown token has been accepted")
	}

	// Asking for a new token invalidates the previous one, a client can only
	// hold one connection at a time
	renewed, err := authority.GetToken(testClientUuid)
	if err != nil {
		t.Fatalf("GetToken() returned an error : %s", err)
	}
	if renewed == token {
		t.Errorf("The renewed token is the same as the previous one")
	}
	if err := authority.VerifyToken(testClientUuid, token); err == nil {
		t.Errorf("The previous token is still valid")
	}
	if err := authority.VerifyToken(testClientUuid, renewed); err != nil {
		t.Errorf("The renewed token is not valid : %s", err)
	}
}

func TestAuthorityRevokeToken(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	token, err := authority.GetToken(testClientUuid)
	if err != nil {
		t.Fatalf("GetToken() returned an error : %s", err)
	}

	// Another client cannot revoke someone else's token
	if err := authority.RevokeToken(otherClientUuid, token); err == nil {
		t.Errorf("A token has been revoked by another client")
	}
	if err := authority.VerifyToken(testClientUuid, token); err != nil {
		t.Errorf("The token should still be valid : %s", err)
	}

	if err := authority.RevokeToken(testClientUuid, token); err != nil {
		t.Errorf("RevokeToken() returned an error : %s", err)
	}
	if err := authority.VerifyToken(testClientUuid, token); err == nil {
		t.Errorf("The revoked token is still valid")
	}

	// Revoking an unknown token is an error
	if err := authority.RevokeToken(testClientUuid, "unknown-token"); err == nil {
		t.Errorf("Expected an error when revoking an unknown token")
	}
}

func TestAuthoritySaveAllowedListFormat(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	authority.AddClientToWaitingList(testClientUuid, "db-1")
	authority.AllowClient(testClientUuid)

	content, err := os.ReadFile(authority.config.AllowedClientsFile)
	if err != nil {
		t.Fatalf("Fail to read the allowed clients file : %s", err)
	}

	if strings.TrimSpace(string(content)) != testClientUuid+" db-1" {
		t.Errorf("Got %q, expected one \"uuid hostname\" line", string(content))
	}

	// The file may hold credentials of the monitoring fleet, keep it private
	info, err := os.Stat(authority.config.AllowedClientsFile)
	if err != nil {
		t.Fatalf("Fail to stat the allowed clients file : %s", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("Mode = %v, expected 0600", info.Mode().Perm())
	}
}

// Admitting a client lets an unknown machine push into this master. It was the
// one write in this api with no check at all, which stopped being harmless the
// moment anonymous callers were let in to read.
func TestAdmittingAClientNeedsAnOperator(t *testing.T) {
	setupTestWigo(t, "databases")

	for _, handler := range []func(http.ResponseWriter, *http.Request) (int, string){
		HttpAuthorityAllowHandler,
		HttpAuthorityRevokeHandler,
	} {
		request := httptest.NewRequest("POST", "/api/authority/hosts/abc/allow", nil)
		request = withCaller(request, Caller{Role: RoleReadOnly, Name: "anonymous"})

		status, message := handler(httptest.NewRecorder(), request)
		if status != 403 {
			t.Errorf("Got %d, expected a read only caller to be refused", status)
		}
		if !strings.Contains(message, "Sign in") {
			t.Errorf("Got %q, expected it to say what to do about it", message)
		}
	}
}

// The role only. AllowWriteActions is about changing this host's own probes,
// and requiring it would stop every push master that has it off -- which is all
// of them by default -- from doing what it has always done.
func TestAdmittingAClientDoesNotNeedWriteActions(t *testing.T) {
	setupTestWigo(t, "databases")
	LocalWigo.config.Http.AllowWriteActions = false

	request := httptest.NewRequest("POST", "/api/authority/hosts/abc/allow", nil)
	request = withCaller(request, Caller{Role: RoleOperator, Name: "germain"})

	if _, _, allowed := httpAuthorityAllowed(request); !allowed {
		t.Errorf("An operator was refused on a host where write actions are off")
	}
}

// A read only token is not an anonymous caller, and telling them to sign in
// would send them looking in the wrong place.
func TestAReadOnlyTokenIsToldToSwapIt(t *testing.T) {
	setupTestWigo(t, "databases")

	request := httptest.NewRequest("POST", "/api/authority/hosts/abc/allow", nil)
	request = withCaller(request, Caller{Role: RoleReadOnly, Name: `token "grafana"`})

	_, message, allowed := httpAuthorityAllowed(request)
	if allowed {
		t.Fatalf("A read only token was allowed to admit a client")
	}
	if !strings.Contains(message, "operator token") {
		t.Errorf("Got %q", message)
	}
}

func TestParsePrivateKey(t *testing.T) {

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("Fail to generate an RSA key : %s", err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	if err != nil {
		t.Fatalf("Fail to marshal the RSA key : %s", err)
	}
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("Fail to generate an EC key : %s", err)
	}
	ecPkcs8, err := x509.MarshalPKCS8PrivateKey(ecKey)
	if err != nil {
		t.Fatalf("Fail to marshal the EC key : %s", err)
	}

	for name, pemKey := range map[string][]byte{
		"PKCS#1": pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}),
		"PKCS#8": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}),
	} {
		key, err := parsePrivateKey(pemKey)
		if err != nil {
			t.Errorf("A %s RSA key was refused : %s", name, err)
		} else if !key.Equal(rsaKey) {
			t.Errorf("A %s RSA key was read as another key", name)
		}
	}

	for name, pemKey := range map[string][]byte{
		"EC PKCS#8": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecPkcs8}),
		"not PEM":   []byte("not a key"),
		"garbage":   pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("garbage")}),
	} {
		if _, err := parsePrivateKey(pemKey); err == nil {
			t.Errorf("A %s key was accepted", name)
		}
	}
}

// openssl writes PKCS#8 by default : such a key has to sign and verify uuids
func TestAuthorityWithAPKCS8Key(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)

	pkcs8, err := x509.MarshalPKCS8PrivateKey(authority.privateKey)
	if err != nil {
		t.Fatalf("Fail to marshal the key : %s", err)
	}
	if err := os.WriteFile(authority.config.SslKey, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}), 0600); err != nil {
		t.Fatalf("Fail to write the key : %s", err)
	}
	reloaded := NewAuthority(authority.config)

	signature, err := reloaded.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	if err := reloaded.VerifyUuidSignature(testClientUuid, signature); err != nil {
		t.Errorf("The signature made with a PKCS#8 key does not verify : %s", err)
	}
}

func TestAuthoritySecretRefusal(t *testing.T) {

	setupTestWigo(t, "databases")
	authority := newTestAuthority(t)
	authority.RegisterClient(testClientUuid, "db-1", "mine")
	authority.AllowClient(testClientUuid)

	for _, check := range []struct {
		uuid, secret, want string
	}{
		{otherClientUuid, "", "sent no secret and RequireClientSecret is on"},
		{otherClientUuid, "some", "not bound to a secret yet"},
		{testClientUuid, "", "sent no secret, but its uuid is bound"},
		{testClientUuid, "wrong", "does not match"},
	} {
		if got := authority.SecretRefusal(check.uuid, check.secret); !strings.Contains(got, check.want) {
			t.Errorf("SecretRefusal(%s, %q) = %q, want it to say %q", check.uuid, check.secret, got, check.want)
		}
	}
}
