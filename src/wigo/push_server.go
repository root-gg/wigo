package wigo

import (
	"crypto/tls"
	"encoding/gob"
	"errors"
	"log"
	"net"
	"net/rpc"
	"strconv"
	"time"
)

// Push server expose method to update client's
// data over RPCs. Data is transferred using binary
// gob serialisation over tcp connection. Secure TLS
// connection is available and highly recommended.
type PushServer struct {
	config    *PushServerConfig
	server    *rpc.Server
	authority *Authority
}

func NewPushServer(config *PushServerConfig) (this *PushServer) {
	this = new(PushServer)

	this.config = config
	address := this.config.Address + ":" + strconv.Itoa(config.Port)
	this.authority = NewAuthority(this.config)

	// Pre-populate RemoteWigos with stubs for all known clients so that the
	// health loop can detect them as DOWN if they don't reconnect after restart.
	_, restored := this.authority.Snapshot()
	for uuid, hostname := range restored {
		stub := new(Wigo)
		stub.stub = true
		stub.Uuid = uuid
		stub.Hostname = hostname
		stub.IsAlive = true
		stub.GlobalStatus = 100
		stub.GlobalMessage = "OK"
		stub.LocalHost = NewHost()
		stub.LocalHost.Name = hostname
		stub.RemoteWigos = NewConcurrentMapWigos()
		stub.LastUpdate = time.Now().Unix()
		LocalWigo.RemoteWigos.Set(uuid, stub)
	}
	if len(restored) > 0 {
		log.Printf("Push server : restored %d known clients from allowed list", len(restored))
	}

	gob.Register([]interface{}{})
	gob.Register(map[string]interface{}{})
	rpc.Register(this)

	var listener net.Listener
	var err error
	if this.config.SslEnabled {
		// TLS 1.3 only : below it the key exchange is not post-quantum
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13}
		tlsConfig.Certificates = make([]tls.Certificate, 1)
		tlsConfig.Certificates[0], err = tls.LoadX509KeyPair(this.config.SslCert, this.config.SslKey)
		if err != nil {
			log.Fatalf("Push server : error while loading server certificate from %s : %s", this.config.SslCert, err)
		}
		rawListner, err := net.Listen("tcp", address)
		if err != nil {
			log.Fatalf("Push server : listen error : %s", err)
		}
		listener = tls.NewListener(rawListner, tlsConfig)

		log.Printf("Push server : now listening @ %s ( TLS enabled )", address)
	} else {
		listener, err = net.Listen("tcp", this.config.Address+":"+strconv.Itoa(this.config.Port))
		if err != nil {
			log.Fatalf("Push server : listen error %s", err)
		}
		log.Printf("Push server : now listening @ %s ( TLS disabled ! )", address)
	}

	go this.acceptConnections(listener)

	return
}

// Serve every incoming connection until the listener is closed
func (this *PushServer) acceptConnections(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			// There is no connection to report about here, Accept returns nil on error
			if errors.Is(err, net.ErrClosed) {
				log.Printf("Push server : listener closed, stop accepting connections")
				return
			}

			// Transient errors like a file descriptor exhaustion would
			// otherwise spin on a hot loop
			log.Printf("Push server : accept connection failed : %s", err)
			time.Sleep(time.Second)
			continue
		}

		log.Printf("Push server [client %s] : accepting connection", conn.RemoteAddr())
		go func() {
			rpc.ServeConn(conn)
			log.Printf("Push server [client %s] : closing connection", conn.RemoteAddr())
			conn.Close()
		}()
	}
}

// PUSH SERVER RPCs

// Send the server CA certificate to the client so it can
// verify the identity of the server. To avoid the small window
// of MITM vulnerability you might copy the certificate by yourself.
func (this *PushServer) GetServerCertificate(req HelloRequest, cert *[]byte) (err error) {
	defer recoverPushCall("GetServerCertificate", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : GetServerCertificate \n%s", ToJson(req))
	}
	log.Printf("Push server [client %s] : sending server certificate", req.Hostname)
	*cert = this.authority.GetServerCertificate()
	return
}

// Register a new client. It will first be added to a
// waiting list, then an admin action will be required
// to grant the client to the allowed list. You may accept
// new clients automatically with the AutoAcceptClient setting.
func (this *PushServer) Register(req HelloRequest, reply *bool) (err error) {
	defer recoverPushCall("Register", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : Register \n%s", ToJson(req))
	}
	if !this.authority.IsAllowed(req.Uuid) {
		log.Printf("Push server [client %s] : adding client to waiting list", req.Hostname)
		if err = this.authority.RegisterClient(req.Uuid, req.Hostname, req.Secret); err != nil {
			log.Printf("Push server [client %s] : registration refused (%s)", req.Hostname, err)
			return err
		}
		if this.config.AutoAcceptClients {
			log.Printf("Push server [client %s] : automatically accepting client as configured", req.Hostname)
			this.authority.AllowClient(req.Uuid)
		}
	}
	return
}

// Sign the client uuid with the server's private key.
// The client will have to provide this as a proof of
// his identity at every new connection.
func (this *PushServer) GetUuidSignature(req HelloRequest, sig *[]byte) (err error) {
	defer recoverPushCall("GetUuidSignature", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : GetUuidSignature \n%s", ToJson(req))
	}
	if this.authority.IsAllowed(req.Uuid) {
		if !this.authority.CheckSecretToSign(req.Uuid, req.Secret) {
			log.Printf("Push server [client %s] : won't sign its uuid, %s", req.Hostname, this.authority.SecretRefusal(req.Uuid, req.Secret))
			return errors.New("NOT ALLOWED")
		}
		log.Printf("Push server [client %s] : sending uuid signature", req.Hostname)
		*sig, err = this.authority.GetUuidSignature(req.Uuid, req.Hostname)
	} else {
		if this.authority.IsWaiting(req.Uuid) {
			log.Printf("Push server [client %s] : won't sign your uuid, you're on the waiting queue", req.Hostname)
			err = errors.New("WAITING")
		} else {
			log.Printf("Push server [client %s] : won't sign your uuid, you're not allowed", req.Hostname)
			err = errors.New("NOT ALLOWED")
		}
	}
	return
}

// Verify the validity of the client's uuid signature. This is done
// once for every connection then a token then a token is used.
func (this *PushServer) Hello(req HelloRequest, token *string) (err error) {
	defer recoverPushCall("Hello", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : Hello \n%s", ToJson(req))
	}
	if this.authority.IsAllowed(req.Uuid) {
		if err = this.authority.VerifyUuidSignature(req.Uuid, req.UuidSignature); err == nil {
			if !this.authority.CheckSecret(req.Uuid, req.Secret) {
				log.Printf("Push server [client %s] : Hello refused, %s", req.Hostname, this.authority.SecretRefusal(req.Uuid, req.Secret))
				return errors.New("NOT ALLOWED")
			}
			this.authority.BindSecret(req.Uuid, req.Secret)
			if *token, err = this.authority.GetToken(req.Uuid); err == nil {
				log.Printf("Push server [client %s] : Hello", req.Hostname)
			} else {
				log.Printf("Push server [client %s] : Hello, your uuid is valid but couldn't get your token (%s)", req.Hostname, err.Error())
				err = errors.New("NOT ALLOWED")
			}
		} else {
			log.Printf("Push server [client %s] : Hello, your uuid signature is invalid (%s)", req.Hostname, err.Error())
			err = errors.New("NOT ALLOWED")
		}
	} else {
		if this.authority.IsWaiting(req.Uuid) {
			log.Printf("Push server [client %s] : Hello, you're in the waiting queue", req.Hostname)
			err = errors.New("WAITING")
		} else {
			log.Printf("Push server [client %s] : Hello, you're not allowed", req.Hostname)
			err = errors.New("NOT ALLOWED")
		}
	}

	return
}

// Update a client's data
func (this *PushServer) Update(req UpdateRequest, reply *bool) (err error) {
	defer recoverPushCall("Update", &err)

	// gob leaves the embedded pointer nil when the sender omits it
	if req.Request == nil {
		log.Printf("Push server : Update without session fields refused")
		return errors.New("NOT ALLOWED")
	}
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : Update \n%s", ToJson(req))
	}
	if err = this.auth(req.Request); err == nil {
		if req.WigoJson == "" {
			wigoHostname := req.WigoHostname
			if hostname, ok := this.authority.AllowedHostname(req.Uuid); ok {
				wigoHostname = hostname
			}
			log.Printf("Push server : Legacy data format received from wigo %s with uuid %s, please update your wigo client", wigoHostname, req.Uuid)
			err = errors.New("TOO OLD WIGO CLIENT")
		} else {
			wigoJson := []byte(req.WigoJson)
			wigo, decodeErr := NewWigoFromJson(wigoJson, 1)
			if decodeErr != nil {
				log.Printf("Push server : Cannot decode json for wigo %s with uuid %s : %s", req.WigoHostname, req.Uuid, decodeErr.Error())
				err = errors.New("CANNOT DECODE")
			} else if wigo.Uuid != req.Uuid {
				// A token lets its holder update its own host and no other
				log.Printf("Push server : Update from uuid %s carrying uuid %s refused", req.Uuid, wigo.Uuid)
				return errors.New("NOT ALLOWED")
			} else if _, polled := remoteEndpointFor(req.Uuid); polled {
				log.Printf("Push server : Update from uuid %s refused, a polled remote holds that uuid", req.Uuid)
				return errors.New("NOT ALLOWED")
			} else {
				log.Printf("Push server : Update from %s with uuid %s", req.WigoHostname, req.Uuid)
				wigo.SetParentHostsInProbes()
				SetClientAcceptsRemoteControl(req.Uuid, req.AllowRemoteControl)
				if req.ProbesSchedule != nil {
					SetClientProbesSchedule(req.Uuid, req.ProbesSchedule, req.SkippedProbes, req.DisableRecords)
				}
				if !LocalWigo.AddOrUpdateRemoteWigo(wigo) {
					return errors.New("REFUSED")
				}
				// Its measurements, kept here because it is the only place
				// they can be read from : we cannot call a host behind a NAT,
				// so asking it later is not an option. See history.go.
				RecordPushedMetrics(wigo)
			}
		}
	} else {
		log.Printf("Push server : Update for %s with uuid %s refused, you're not allowed", req.WigoHostname, req.Uuid)
		err = errors.New("NOT ALLOWED")
	}
	return
}

// Hand a client the orders waiting for it.
//
// Added as a new method on purpose. Changing the reply of an existing one would
// break both directions at once, while an unknown method is a plain error the
// caller can shrug off, and a client too old to call this simply never receives
// an order -- which is right, since it could not carry one out either.
func (this *PushServer) PollCommands(req Request, reply *CommandBatch) (err error) {
	defer recoverPushCall("PollCommands", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : PollCommands \n%s", ToJson(req))
	}

	if err = this.auth(&req); err != nil {
		log.Printf("Push server : PollCommands for uuid %s refused, you're not allowed", req.Uuid)
		return errors.New("NOT ALLOWED")
	}

	reply.Commands = takeProbeCommands(req.Uuid)
	if len(reply.Commands) > 0 {
		log.Printf("Push server : handing %d order(s) to client %s", len(reply.Commands), req.Uuid)
	}

	return nil
}

// Disconnect the client gracefully
func (this *PushServer) Goodbye(req Request, reply *bool) (err error) {
	defer recoverPushCall("Goodbye", &err)
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : Goodbye \n%s", ToJson(req))
	}
	if err = this.auth(&req); err == nil {
		this.authority.RevokeToken(req.Uuid, req.Token)
	}
	return
}

// As the signature of RPC methods is not flexible
// Input parameter are encapsulated into requests
// objects.

// Hello request for the first request
type HelloRequest struct {
	Hostname      string
	Uuid          string
	UuidSignature []byte

	// Chosen by the client and kept beside its uuid signature, it proves the
	// caller is the machine that registered. Left out by older clients.
	Secret string `json:"-"`
}

func NewHelloRequest(uuidSignature []byte) (this *HelloRequest) {
	this = new(HelloRequest)
	this.Hostname = LocalWigo.GetHostname()
	this.Uuid = LocalWigo.Uuid
	this.UuidSignature = uuidSignature
	return
}

// Base request for every subsequent requests
type Request struct {
	Uuid  string
	Token string
}

func NewRequest(uuid string, token string) (this *Request) {
	this = new(Request)
	this.Uuid = uuid
	this.Token = token
	return
}

// This check the validity of the token. Token will
// expire within 300 seconds hence forcing the client
// to reconnect. Here we also check for flooding clients.
func (this *PushServer) auth(req *Request) (err error) {
	if req == nil {
		return errors.New("NOT ALLOWED")
	}
	if LocalWigo.GetConfig().Global.Debug && LocalWigo.GetConfig().Global.Trace {
		log.Printf("Push server Debug : auth \n%s", ToJson(req))
	}
	err = this.authority.VerifyToken(req.Uuid, req.Token)
	if err != nil {
		err = errors.New("NOT ALLOWED")
	}

	return
}

// net/rpc does not recover : without this a panic in one call ends the daemon
func recoverPushCall(method string, err *error) {
	if problem := recover(); problem != nil {
		log.Printf("Push server : panic in %s : %v", method, problem)
		*err = errors.New("INTERNAL ERROR")
	}
}

// Request the server to update the client's data
type UpdateRequest struct {
	*Request
	WigoJson     string
	WigoHostname string

	// Whether this client lets its server enable, disable and repitch its
	// probes. Reported on every update so a change on the client is picked up
	// without anything to do on the server. A client too old to know about this
	// leaves it false, which is a refusal, so an upgrade of the server alone
	// never opens a single client.
	AllowRemoteControl bool

	// Every probe of this client with its interval, the disabled ones included.
	// A disabled probe produces no result, and results are all that used to
	// travel, so without this one is simply invisible from the server.
	ProbesSchedule []ProbeLocation

	// Probes this client ran that asked not to be run again, cf. ProbesSchedule
	// on the same reasoning : they are scheduled and produce no result, so from
	// the server they look like probes that have never run.
	SkippedProbes []string

	// Why somebody turned a probe off here. Same reasoning again : the server
	// cannot ask, and without this a client's disabled probes all look like
	// probes nobody ever enabled.
	DisableRecords []ProbeDisableRecord
}

func NewUpdateRequest(wigo *Wigo, token string) (this *UpdateRequest) {
	this = new(UpdateRequest)
	this.Request = NewRequest(wigo.Uuid, token)
	json, err := wigo.ToJsonString()
	if err != nil {
		log.Println("Push server : NewUpdateRequest error : " + err.Error())
	}
	this.WigoJson = json
	this.WigoHostname = wigo.GetHostname()
	// Our own configuration, not that of the wigo being serialised : a wigo
	// rebuilt from json carries none, and what we are reporting here is whether
	// this machine accepts being driven.
	this.AllowRemoteControl = GetLocalWigo().GetConfig().PushClient.AllowRemoteControl

	if locations, err := ProbeLocations(); err == nil {
		this.ProbesSchedule = locations
	} else {
		log.Printf("Push client : unable to read the probes directory : %s", err)
	}
	this.SkippedProbes = GetLocalWigo().GetDisabledProbes()
	this.DisableRecords = ProbeDisableRecords()

	return
}
