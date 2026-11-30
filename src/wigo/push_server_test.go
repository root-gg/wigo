package wigo

import (
	"bytes"
	"encoding/gob"
	"fmt"
	"net"
	"net/rpc"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestPushServer builds a push server without binding any socket.
func newTestPushServer(t *testing.T) *PushServer {
	t.Helper()

	authority := newTestAuthority(t)

	this := new(PushServer)
	this.config = authority.config
	this.authority = authority

	return this
}

func TestNewHelloRequest(t *testing.T) {

	wigo := setupTestWigo(t, "databases")

	req := NewHelloRequest([]byte("signature"))

	if req.Hostname != wigo.GetHostname() || req.Uuid != wigo.Uuid {
		t.Errorf("Got hostname %q and uuid %q, expected the local ones", req.Hostname, req.Uuid)
	}
	if string(req.UuidSignature) != "signature" {
		t.Errorf("The signature has not been carried over")
	}
}

func TestNewUpdateRequest(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	host := wigo.GetLocalHost()
	host.Probes.Set("load", newTestProbe(host, "load", 300))

	req := NewUpdateRequest(wigo, "token")

	if req.Uuid != wigo.Uuid || req.Token != "token" {
		t.Errorf("Got uuid %q and token %q", req.Uuid, req.Token)
	}
	if req.WigoHostname != "test-host" {
		t.Errorf("WigoHostname = %s, expected test-host", req.WigoHostname)
	}

	decoded, err := NewWigoFromJson([]byte(req.WigoJson), 0)
	if err != nil {
		t.Fatalf("The embedded payload is not a valid wigo : %s", err)
	}
	if _, ok := decoded.GetLocalHost().Probes.Get("load"); !ok {
		t.Errorf("The probes are missing from the payload")
	}
}

func TestPushServerRegister(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	reply := false
	if err := server.Register(*NewHelloRequestFor(testClientUuid, "db-1"), &reply); err != nil {
		t.Fatalf("Register() returned an error : %s", err)
	}

	// Without auto accept the client only lands in the waiting list
	if !server.authority.IsWaiting(testClientUuid) {
		t.Errorf("The client is not in the waiting list")
	}
	if server.authority.IsAllowed(testClientUuid) {
		t.Errorf("The client should not be allowed")
	}
}

// A refused registration is reported, never silently dropped
func TestPushServerRegisterRefused(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	// MaxWaitingClients is two in the test configuration
	reply := false
	server.Register(*NewHelloRequestFor("7ebd737f-e424-4fd5-87d0-000000000001", "junk-1"), &reply)
	server.Register(*NewHelloRequestFor("7ebd737f-e424-4fd5-87d0-000000000002", "junk-2"), &reply)

	if err := server.Register(*NewHelloRequestFor(testClientUuid, "db-1"), &reply); err == nil {
		t.Errorf("Register() on a full waiting list returned no error")
	}

	// Nothing that is not a uuid reaches the key, auto accept or not
	server.config.AutoAcceptClients = true
	binary := strings.Repeat("\x16\x03\x01", 34)
	if err := server.Register(*NewHelloRequestFor(binary, "attacker"), &reply); err == nil {
		t.Errorf("Register() accepted a binary uuid")
	}
	var signature []byte
	if err := server.GetUuidSignature(*NewHelloRequestFor(binary, "attacker"), &signature); err == nil || len(signature) != 0 {
		t.Errorf("GetUuidSignature() signed a binary uuid")
	}
}

func TestPushServerRegisterWithAutoAccept(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	server.config.AutoAcceptClients = true

	reply := false
	if err := server.Register(*NewHelloRequestFor(testClientUuid, "db-1"), &reply); err != nil {
		t.Fatalf("Register() returned an error : %s", err)
	}

	if !server.authority.IsAllowed(testClientUuid) {
		t.Errorf("The client should have been accepted automatically")
	}
}

func TestPushServerGetServerCertificate(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	var cert []byte
	if err := server.GetServerCertificate(*NewHelloRequestFor(testClientUuid, "db-1"), &cert); err != nil {
		t.Fatalf("GetServerCertificate() returned an error : %s", err)
	}

	// The certificate is public, an unknown client can fetch it
	if len(cert) == 0 {
		t.Errorf("No certificate has been sent")
	}
}

func TestPushServerGetUuidSignature(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	req := NewHelloRequestFor(testClientUuid, "db-1")

	var sig []byte

	// An unknown client gets nothing
	if err := server.GetUuidSignature(*req, &sig); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}

	// A waiting client is told to wait
	server.authority.AddClientToWaitingList(testClientUuid, "db-1")
	if err := server.GetUuidSignature(*req, &sig); err == nil || err.Error() != "WAITING" {
		t.Errorf("Got %v, expected WAITING", err)
	}

	// An allowed client gets its uuid signed
	server.authority.AllowClient(testClientUuid)
	if err := server.GetUuidSignature(*req, &sig); err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	if err := server.authority.VerifyUuidSignature(testClientUuid, sig); err != nil {
		t.Errorf("The returned signature is not valid : %s", err)
	}
}

func TestPushServerHello(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	req := NewHelloRequestFor(testClientUuid, "db-1")
	token := ""

	// An unknown client cannot say hello
	if err := server.Hello(*req, &token); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}

	server.authority.AddClientToWaitingList(testClientUuid, "db-1")
	if err := server.Hello(*req, &token); err == nil || err.Error() != "WAITING" {
		t.Errorf("Got %v, expected WAITING", err)
	}

	server.authority.AllowClient(testClientUuid)

	// Allowed but without a valid signature
	req.UuidSignature = []byte("not a signature")
	if err := server.Hello(*req, &token); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}

	signature, err := server.authority.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	req.UuidSignature = signature

	if err := server.Hello(*req, &token); err != nil {
		t.Fatalf("Hello() returned an error : %s", err)
	}
	if token == "" {
		t.Fatalf("No token has been returned")
	}
	if err := server.authority.VerifyToken(testClientUuid, token); err != nil {
		t.Errorf("The returned token is not valid : %s", err)
	}
}

func TestPushServerUpdate(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	token := allowTestClient(t, server)

	client := newTestRemoteWigo(testClientUuid, "db-1", "databases")
	client.LocalHost.Probes.Set("load", newTestProbe(client.LocalHost, "load", 300))

	reply := false
	if err := server.Update(*NewUpdateRequest(client, token), &reply); err != nil {
		t.Fatalf("Update() returned an error : %s", err)
	}

	tmp, ok := wigo.RemoteWigos.Get(testClientUuid)
	if !ok {
		t.Fatalf("The client data has not been stored")
	}
	if _, ok := tmp.(*Wigo).GetLocalHost().Probes.Get("load"); !ok {
		t.Errorf("The client probes have not been stored")
	}
}

func TestPushServerUpdateWithoutValidToken(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	allowTestClient(t, server)

	client := newTestRemoteWigo(testClientUuid, "db-1", "databases")

	reply := false
	if err := server.Update(*NewUpdateRequest(client, "stolen-token"), &reply); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}
	if wigo.RemoteWigos.Count() != 0 {
		t.Errorf("Data has been stored for an unauthenticated client")
	}
}

// A token issued for one uuid cannot update another host
func TestPushServerUpdateForAnotherUuid(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	victim := newTestRemoteWigo(otherClientUuid, "db-2", "databases")
	victim.LocalHost.Probes.Set("load", newTestProbe(victim.LocalHost, "load", 300))
	wigo.RemoteWigos.Set(otherClientUuid, victim)

	forged := newTestRemoteWigo(otherClientUuid, "db-2-renamed", "databases")
	forged.LocalHost.Probes.Set("load", newTestProbe(forged.LocalHost, "load", 100))
	req := NewUpdateRequest(forged, token)
	req.Uuid = testClientUuid

	reply := false
	if err := server.Update(*req, &reply); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}

	tmp, _ := wigo.RemoteWigos.Get(otherClientUuid)
	if tmp.(*Wigo).Hostname != "db-2" {
		t.Errorf("The other host has been overwritten")
	}
	if _, ok := wigo.RemoteWigos.Get(testClientUuid); ok {
		t.Errorf("Something has been stored for the sender")
	}
}

// Old clients push an empty payload, they must be told to upgrade.
func TestPushServerUpdateFromLegacyClient(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	req := NewRequest(testClientUuid, token)
	reply := false

	if err := server.Update(UpdateRequest{Request: req, WigoJson: "", WigoHostname: "db-1"}, &reply); err == nil || err.Error() != "TOO OLD WIGO CLIENT" {
		t.Errorf("Got %v, expected TOO OLD WIGO CLIENT", err)
	}
}

func TestPushServerGoodbye(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	reply := false
	if err := server.Goodbye(*NewRequest(testClientUuid, token), &reply); err != nil {
		t.Fatalf("Goodbye() returned an error : %s", err)
	}

	// The token is revoked, the client has to say hello again
	if err := server.authority.VerifyToken(testClientUuid, token); err == nil {
		t.Errorf("The token is still valid after a goodbye")
	}

	if err := server.Goodbye(*NewRequest(testClientUuid, token), &reply); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}
}

// Accept returns a nil connection along with the error, so the failure path
// must not touch it. Closing the listener has to end the loop instead of
// spinning on it.
func TestPushServerAcceptConnections(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Fail to listen : %s", err)
	}

	stopped := make(chan bool)
	go func() {
		server.acceptConnections(listener)
		stopped <- true
	}()

	// A connection is served
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("Fail to connect to the test server : %s", err)
	}
	conn.Close()

	listener.Close()

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatalf("The accept loop is still running after the listener has been closed")
	}
}

// NewHelloRequestFor builds a hello request for an arbitrary client instead of
// the local wigo, which is what the server sees on the wire.
func NewHelloRequestFor(uuid string, hostname string) *HelloRequest {
	req := new(HelloRequest)
	req.Uuid = uuid
	req.Hostname = hostname

	return req
}

// allowTestClient runs the whole registration handshake and returns a valid
// session token.
func allowTestClient(t *testing.T, server *PushServer) string {
	t.Helper()

	req := NewHelloRequestFor(testClientUuid, "db-1")

	reply := false
	if err := server.Register(*req, &reply); err != nil {
		t.Fatalf("Register() returned an error : %s", err)
	}
	if err := server.authority.AllowClient(testClientUuid); err != nil {
		t.Fatalf("AllowClient() returned an error : %s", err)
	}

	signature, err := server.authority.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	req.UuidSignature = signature

	token := ""
	if err := server.Hello(*req, &token); err != nil {
		t.Fatalf("Hello() returned an error : %s", err)
	}

	return token
}

// servePushServer serves the push server over an in-memory connection, through
// gob as on the wire.
func servePushServer(t *testing.T, server *PushServer) *rpc.Client {
	t.Helper()

	rpcServer := rpc.NewServer()
	if err := rpcServer.RegisterName("PushServer", server); err != nil {
		t.Fatalf("Fail to register the push server : %s", err)
	}

	serverConn, clientConn := net.Pipe()
	go rpcServer.ServeConn(serverConn)

	client := rpc.NewClient(clientConn)
	t.Cleanup(func() { client.Close() })

	return client
}

// gob leaves the embedded Request nil when the sender omits it, which used to
// end the daemon before anything was checked.
func TestPushServerUpdateWithoutRequest(t *testing.T) {

	setupTestWigo(t, "databases")
	client := servePushServer(t, newTestPushServer(t))

	reply := false
	err := client.Call("PushServer.Update", UpdateRequest{WigoJson: "{}"}, &reply)
	if err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}

	// The server is still answering
	err = client.Call("PushServer.PollCommands", Request{Uuid: testClientUuid, Token: "bogus"}, new(CommandBatch))
	if err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}
}

func TestRecoverPushCall(t *testing.T) {

	call := func() (err error) {
		defer recoverPushCall("test", &err)
		var request *Request
		_ = request.Uuid
		return nil
	}

	if err := call(); err == nil || err.Error() != "INTERNAL ERROR" {
		t.Errorf("Got %v, expected INTERNAL ERROR", err)
	}
}

func helloWithSecret(uuid string, hostname string, signature []byte, secret string) HelloRequest {
	req := NewHelloRequestFor(uuid, hostname)
	req.UuidSignature = signature
	req.Secret = secret
	return *req
}

// Knowing an allowed uuid, which the api shows to every reader, is not enough
// to get its signature or a session
func TestPushServerSecretBindsTheClient(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	reply := false
	if err := server.Register(helloWithSecret(testClientUuid, "db-1", nil, "the-secret"), &reply); err != nil {
		t.Fatalf("Register() returned an error : %s", err)
	}
	// A later registration does not rebind it
	server.Register(helloWithSecret(testClientUuid, "db-1", nil, "stolen"), &reply)
	server.authority.AllowClient(testClientUuid)

	var signature []byte
	for _, secret := range []string{"", "stolen"} {
		if err := server.GetUuidSignature(helloWithSecret(testClientUuid, "db-1", nil, secret), &signature); err == nil || err.Error() != "NOT ALLOWED" {
			t.Errorf("Secret %q : got %v, expected NOT ALLOWED", secret, err)
		}
	}
	if err := server.GetUuidSignature(helloWithSecret(testClientUuid, "db-1", nil, "the-secret"), &signature); err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}

	token := ""
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, "stolen"), &token); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, "the-secret"), &token); err != nil || token == "" {
		t.Errorf("Hello() returned %v", err)
	}

	// The binding survives a restart
	reloaded := NewAuthority(server.authority.config)
	if reloaded.CheckSecret(testClientUuid, "stolen") || !reloaded.CheckSecret(testClientUuid, "the-secret") {
		t.Errorf("The secret has not been reloaded")
	}
	if _, allowed := reloaded.Snapshot(); allowed[testClientUuid] != "db-1" {
		t.Errorf("Got %v, expected db-1", allowed)
	}

	// Revoking forgets it, so the machine can enrol again
	server.authority.RevokeClient(testClientUuid)
	if !server.authority.CheckSecret(testClientUuid, "new-secret") {
		t.Errorf("The secret of a revoked client is still enforced")
	}
}

// A client older than secrets keeps working, and is bound at its first hello
// that carries one
func TestPushServerClientWithoutSecret(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	reply := false
	server.Register(*NewHelloRequestFor(testClientUuid, "db-1"), &reply)
	server.authority.AllowClient(testClientUuid)

	var signature []byte
	if err := server.GetUuidSignature(*NewHelloRequestFor(testClientUuid, "db-1"), &signature); err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}

	token := ""
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, ""), &token); err != nil {
		t.Fatalf("Hello() returned an error : %s", err)
	}
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, "upgraded"), &token); err != nil {
		t.Fatalf("Hello() returned an error : %s", err)
	}
	if err := server.GetUuidSignature(*NewHelloRequestFor(testClientUuid, "db-1"), &signature); err == nil {
		t.Errorf("The client is not bound to the secret of its first hello carrying one")
	}
}

// gob ignores a field the other side does not know : old and new binaries
// keep talking in both directions
func TestHelloRequestSecretIsOptionalOnTheWire(t *testing.T) {

	setupTestWigo(t, "databases")
	client := servePushServer(t, newTestPushServer(t))

	type oldHelloRequest struct {
		Hostname      string
		Uuid          string
		UuidSignature []byte
	}

	reply := false
	if err := client.Call("PushServer.Register", oldHelloRequest{Hostname: "db-1", Uuid: testClientUuid}, &reply); err != nil {
		t.Errorf("An older client cannot register : %s", err)
	}

	var buffer bytes.Buffer
	if err := gob.NewEncoder(&buffer).Encode(helloWithSecret(testClientUuid, "db-1", nil, "secret")); err != nil {
		t.Fatalf("Fail to encode : %s", err)
	}
	var old oldHelloRequest
	if err := gob.NewDecoder(&buffer).Decode(&old); err != nil || old.Uuid != testClientUuid {
		t.Errorf("An older server cannot read a hello with a secret : %v", err)
	}
}

func TestLoadPushSecret(t *testing.T) {

	sigFile := filepath.Join(t.TempDir(), "uuid.sig")

	secret := loadPushSecret(sigFile)
	if len(secret) != 64 {
		t.Fatalf("Got %q, expected 32 random bytes in hex", secret)
	}
	if again := loadPushSecret(sigFile); again != secret {
		t.Errorf("Got %q then %q, expected the secret to be kept", secret, again)
	}

	info, err := os.Stat(strings.TrimSuffix(sigFile, ".sig") + ".secret")
	if err != nil {
		t.Fatalf("The secret has not been written : %s", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("Mode = %v, expected 0600", info.Mode().Perm())
	}
}

// Every rpc call runs in its own goroutine, as do the http handlers. Run with
// -race : an unguarded map access is reported, or ends the process outright.
func TestPushServerConcurrentCalls(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	server.config.MaxWaitingClients = 1000
	wigo.push = server

	token := allowTestClient(t, server)
	signature, err := server.authority.GetUuidSignature(testClientUuid, "db-1")
	if err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}

	notifications := Channels.ChanCallbacks
	stop := make(chan bool)
	defer close(stop)
	go func() {
		for {
			select {
			case <-notifications:
			case <-stop:
				return
			}
		}
	}()

	var group sync.WaitGroup
	run := func(call func(i int)) {
		group.Add(1)
		go func() {
			defer group.Done()
			for i := 0; i < 100; i++ {
				call(i)
			}
		}()
	}

	run(func(i int) {
		reply := false
		server.Register(*NewHelloRequestFor(fmt.Sprintf("7ebd737f-e424-4fd5-87d0-%012d", i), "stranger"), &reply)
	})
	run(func(i int) {
		var sig []byte
		server.GetUuidSignature(*NewHelloRequestFor(otherClientUuid, "stranger"), &sig)
	})
	run(func(i int) {
		req := NewHelloRequestFor(testClientUuid, "db-1")
		req.UuidSignature = signature
		var token string
		server.Hello(*req, &token)
	})
	run(func(i int) {
		server.PollCommands(*NewRequest(testClientUuid, token), new(CommandBatch))
	})
	run(func(i int) {
		HttpAuthorityListHandler(nil, nil)
	})
	run(func(i int) {
		server.authority.UpdateAllowedHostname(testClientUuid, fmt.Sprintf("db-1-%d", i))
	})

	group.Wait()

	if waiting, _ := server.authority.Snapshot(); len(waiting) != 100 {
		t.Errorf("Got %d waiting clients, expected 100", len(waiting))
	}
}

// A push client cannot take over the uuid of a host this master polls.
func TestPushServerUpdateForAPolledUuid(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	if err := RegisterRemoteEndpoint(testClientUuid, "http://web-1:4000", "", ""); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { forgetRemoteEndpoint(testClientUuid) })

	pushed := newTestRemoteWigo(testClientUuid, "db-1", "databases")
	reply := false
	if err := server.Update(*NewUpdateRequest(pushed, token), &reply); err == nil || err.Error() != "NOT ALLOWED" {
		t.Errorf("Got %v, expected NOT ALLOWED", err)
	}
	if _, ok := wigo.RemoteWigos.Get(testClientUuid); ok {
		t.Errorf("The push client was stored under the polled uuid")
	}
}

// An update the master refuses to merge is reported to the client.
func TestPushServerRefusedUpdateIsReported(t *testing.T) {

	wigo := setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	holder := newTestRemoteWigo(otherClientUuid, "db-1", "databases")
	if !wigo.AddOrUpdateRemoteWigo(holder) {
		t.Fatal("First holder of the name refused")
	}

	borrower := newTestRemoteWigo(testClientUuid, "db-1", "databases")
	reply := false
	if err := server.Update(*NewUpdateRequest(borrower, token), &reply); err == nil || err.Error() != "REFUSED" {
		t.Errorf("Got %v, expected REFUSED", err)
	}
}

// A payload that does not decode is reported, not silently dropped.
func TestPushServerUpdateThatDoesNotDecode(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)
	token := allowTestClient(t, server)

	reply := false
	req := UpdateRequest{Request: NewRequest(testClientUuid, token), WigoJson: "{not json", WigoHostname: "db-1"}
	if err := server.Update(req, &reply); err == nil || err.Error() != "CANNOT DECODE" {
		t.Errorf("Got %v, expected CANNOT DECODE", err)
	}
}

// With RequireClientSecret, knowing an unbound client's uuid gets nothing, and
// the client itself still binds with the signature it already holds.
func TestPushServerRequireClientSecret(t *testing.T) {

	setupTestWigo(t, "databases")
	server := newTestPushServer(t)

	reply := false
	server.Register(*NewHelloRequestFor(testClientUuid, "db-1"), &reply)
	server.authority.AllowClient(testClientUuid)

	var signature []byte
	if err := server.GetUuidSignature(*NewHelloRequestFor(testClientUuid, "db-1"), &signature); err != nil {
		t.Fatalf("GetUuidSignature() returned an error : %s", err)
	}
	server.config.RequireClientSecret = true

	var stolen []byte
	if err := server.GetUuidSignature(helloWithSecret(testClientUuid, "db-1", nil, "anything"), &stolen); err == nil {
		t.Errorf("An unbound client's uuid was signed with RequireClientSecret on")
	}

	token := ""
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, ""), &token); err == nil {
		t.Errorf("A Hello without a secret was accepted with RequireClientSecret on")
	}
	if err := server.Hello(helloWithSecret(testClientUuid, "db-1", signature, "mine"), &token); err != nil {
		t.Fatalf("The client could not bind its secret : %s", err)
	}
	if err := server.GetUuidSignature(helloWithSecret(testClientUuid, "db-1", nil, "mine"), &signature); err != nil {
		t.Errorf("The bound client was refused its signature : %s", err)
	}
}
