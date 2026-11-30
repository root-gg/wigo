package wigo

import (
	"crypto/rand"
	"crypto/tls"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"log"
	"net"
	"net/rpc"
	"strconv"
	"strings"

	"crypto/x509"
	"encoding/pem"
	"io"
	"os"
	"time"
)

// Push client connect to the push server to
// update client's data over RPCs. Data is transferred
// using binary gob serialisation over tcp connection.
// Secure TLS connection is available and highly recommended.
//
// If an error occurs during the push process the connection
// should
type PushClient struct {
	config        *PushClientConfig
	serverAddress string
	uuidSignature []byte
	secret        string
	token         string
	client        *rpc.Client
	tlsConfig     *tls.Config

	// Set once a server has told us it does not know how to hand out orders,
	// so we stop asking it every push interval
	commandsUnsupported bool
}

func NewPushClient(config *PushClientConfig) (this *PushClient, err error) {
	this = new(PushClient)
	this.config = config

	gob.Register([]interface{}{})
	gob.Register(map[string]interface{}{})

	address := config.Address + ":" + strconv.Itoa(config.Port)

	var listener io.ReadWriteCloser
	if config.SslEnabled {
		this.tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}

		// Try to load the server certificate
		if _, err := os.Stat(this.config.SslCert); err == nil {
			if certBytes, err := os.ReadFile(this.config.SslCert); err == nil {
				if block, _ := pem.Decode(certBytes); block != nil {
					if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
						this.tlsConfig.RootCAs = x509.NewCertPool()
						this.tlsConfig.RootCAs.AddCert(cert)
					} else {
						log.Fatalf("Push client : unable to parse x509 certificate from %s (%s)", this.config.SslCert, err.Error())
					}
				} else {
					log.Fatalf("Push client : unable to decode pem certificate from %s", this.config.SslCert)
				}
			} else {
				log.Fatalf("Push client : unable to read certificate from %s", this.config.SslCert)
			}
		} else {
			// If you did not copy the server certificate by hand
			// the client will download it automatically from the
			// server so it can verify it's identity.
			log.Println("Push client : no tls server certificate")
			log.Println("Push client : disabling tls server certificate check to download it")
			this.tlsConfig.InsecureSkipVerify = true
		}

		dialer := &net.Dialer{
			Timeout: 5 * time.Second,
		}
		log.Printf("Push client : connecting to push server @ %s", address)
		listener, err = tls.DialWithDialer(dialer, "tcp", address, this.tlsConfig)
		if err != nil {
			if err.Error() == "unexpected EOF" {
				log.Println("Push client : connection failed, is server configured for a TLS connection ?")
			} else {
				log.Printf("Push client : connection failed, will retry (%s)", err.Error())
			}
			return
		}

		this.client = rpc.NewClient(listener)
		log.Printf("Push client : connected to push server ( secure tls connection ) @ %s", address)

		if this.tlsConfig.InsecureSkipVerify == true {
			// Get server certificate first
			err = this.GetServerCertificate()
			if err == nil {
				// Ask for immediate reconnect
				log.Println("Push client : downloaded server certificate, reconnecting securely")
				err = errors.New("RECONNECT")
			}
			return
		}

	} else {
		listener, err = net.Dial("tcp", address)
		if err != nil {
			return
		}

		this.client = rpc.NewClient(listener)
		log.Println("Push client : connected to push server ( insecure connection ) @ " + address)
	}

	this.secret = loadPushSecret(this.config.UuidSig)

	// Check if the client is allowed to push to the server. If it's not
	// the case add the client to a waiting appoval list. This beahviour may
	// be disabled by setting the AutoAcceptClients configuration parametter
	// to true on the push server.
	log.Println("Push client : registering")
	b := new(bool) // void response
	err = this.CallWithTimeout("PushServer.Register", this.helloRequest(nil), b, time.Duration(5)*time.Second)
	if err != nil {
		if !config.SslEnabled && err.Error() == "unexpected EOF" {
			log.Println("Push client : error while trying to register, maybe remote server is expecting a TLS connection ?")
		} else {
			log.Printf("Push client : error while trying to register (%s)", err.Error())
		}
		return
	}

	if _, err = os.Stat(this.config.UuidSig); err == nil {
		if this.uuidSignature, err = os.ReadFile(this.config.UuidSig); err != nil {
			log.Fatalf("Push client : while registering on %s, unable to read uuid signature from %s", address, this.config.UuidSig)
		}
	} else {
		err = this.SignUuid()
		if err == nil {
			// Ask for immediate reconnect
			log.Printf("Push client : uuid signed, reconnecting")
			err = errors.New("RECONNECT")
		}
		return
	}

	return
}

// A hello request carrying our secret, only ever sent to a verified server
func (this *PushClient) helloRequest(uuidSignature []byte) *HelloRequest {
	req := NewHelloRequest(uuidSignature)
	req.Secret = this.secret
	return req
}

// The secret proving this machine is the one that registered, kept beside the
// uuid signature and created on first use
func loadPushSecret(uuidSigFile string) string {
	file := strings.TrimSuffix(uuidSigFile, ".sig") + ".secret"

	content, err := os.ReadFile(file)
	if err == nil {
		if secret := strings.TrimSpace(string(content)); secret != "" {
			return secret
		}
	} else if !os.IsNotExist(err) {
		log.Printf("Push client : unable to read %s, going on without a secret (%s)", file, err)
		return ""
	}

	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		log.Printf("Push client : unable to generate a secret, going on without one (%s)", err)
		return ""
	}
	secret := hex.EncodeToString(random)

	// One we could not keep would lock us out at the next start
	if err := os.WriteFile(file, []byte(secret+"\n"), 0600); err != nil {
		log.Printf("Push client : unable to write %s, going on without a secret (%s)", file, err)
		return ""
	}

	return secret
}

// Download the server certificate from the server thus
// the client can ensure the server's identity. To avoid the small window
// of MITM vulnerability you might copy the certificate by yourself.
func (this *PushClient) GetServerCertificate() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	log.Println("Push client : Downloading server certificate")
	var cert []byte
	err = this.CallWithTimeout("PushServer.GetServerCertificate", NewHelloRequest(nil), &cert, time.Duration(5)*time.Second)
	if err == nil {
		certFile, err := os.OpenFile(this.config.SslCert, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err == nil {
			defer certFile.Close()
			certFile.Write(cert)
		} else {
			log.Fatal("Push client : failed to open "+this.config.SslCert+" for writing push server certificate", err)
		}
	}

	return
}

// Ask the server to sign the client's uuid, this way the server is able to
// verify the client identity. The uuid signature is persisted on the
// file system.
func (this *PushClient) SignUuid() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	log.Println("Push client : Ask for uuid signature!")
	for {
		// Check if the client has been allowed and ask the server to sign the client's uuid
		err = this.CallWithTimeout("PushServer.GetUuidSignature", this.helloRequest(nil), &this.uuidSignature, time.Duration(5)*time.Second)
		if err != nil {
			if err.Error() == "WAITING" {
				log.Println("Push client : I'm on the waiting list of the server, will retry later")
				time.Sleep(time.Duration(this.config.PushInterval) * time.Second)
				continue
			}
			break
		}

		log.Println("Push client : now allowed to push on push server")

		// Save the uuid signature
		sigFile, err := os.OpenFile(this.config.UuidSig, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
		if err == nil {
			defer sigFile.Close()
			sigFile.Write(this.uuidSignature)
		} else {
			log.Fatal("Push client : failed to open "+this.config.UuidSig+" for writing push server signature", err)
		}
		break
	}
	return
}

// Hello is the first request of every connection.
// It sends the client's uuid and signature to the
// server as an identity proof. It returns a token
// that will be used to authenticate every subsequent
// requests at a lower cost.
func (this *PushClient) Hello() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	log.Println("Push client : Hello")
	for {
		err = this.CallWithTimeout("PushServer.Hello", this.helloRequest(this.uuidSignature), &this.token, time.Duration(5)*time.Second)
		if err != nil {
			if err.Error() == "WAITING" {
				log.Println("Push client : waiting to be allowed on server")
				time.Sleep(time.Duration(this.config.PushInterval) * time.Second)
				continue
			}
			log.Println("Push client : hello error : " + err.Error())
		}
		break
	}

	return
}

// Send the local data to the server
func (this *PushClient) Update() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	log.Println("Push client : Update")

	reply := new(bool)
	err = this.CallWithTimeout("PushServer.Update", NewUpdateRequest(LocalWigo, this.token), reply, time.Duration(5)*time.Second)
	if err != nil {
		log.Println("Push client : update error : " + err.Error())
	}

	return
}

// Ask the server for the orders it holds for us, and carry them out.
//
// Only ever called when this client was configured to accept being driven :
// staying silent is how a client says no, and a server that never hears from it
// refuses to queue anything in the first place.
func (this *PushClient) PollCommands() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	if !this.config.AllowRemoteControl {
		return nil
	}

	// A server too old to know this method answers with an error and keeps the
	// connection perfectly usable. Say so once and stop asking, rather than
	// logging the same line every push interval.
	if this.commandsUnsupported {
		return nil
	}

	batch := new(CommandBatch)
	err = this.CallWithTimeout("PushServer.PollCommands", *NewRequest(LocalWigo.Uuid, this.token), batch, time.Duration(5)*time.Second)
	if err != nil {
		if strings.Contains(err.Error(), "can't find method") {
			log.Println("Push client : the server does not support remote control, not asking again")
			this.commandsUnsupported = true
			return nil
		}
		log.Println("Push client : poll commands error : " + err.Error())
		return err
	}

	for _, command := range batch.Commands {
		if err := ApplyProbeCommand(command); err != nil {
			log.Printf("Push client : refusing order %s on probe %s : %s", command.Action, command.Probe, err)
			continue
		}
		log.Printf("Push client : applied order %s on probe %s", command.Action, command.Probe)
	}

	return nil
}

// Disconnect the client gracefully
func (this *PushClient) Goodbye() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}
	defer this.Close()

	log.Println("Push client : Goodbye")

	reply := new(bool)
	err = this.CallWithTimeout("PushServer.Goodbye", NewUpdateRequest(LocalWigo, this.token), reply, time.Duration(5)*time.Second)
	if err != nil {
		log.Println("Push client : goodbye error : " + err.Error())
	}

	return
}

// Disconnect the client
func (this *PushClient) Close() (err error) {
	if this.client == nil {
		return errors.New("Push client : Not connected")
	}

	this.client.Close()
	this.client = nil

	return
}

func (this *PushClient) CallWithTimeout(serviceMethod string, args interface{}, reply interface{}, timeout time.Duration) error {
	c := make(chan error, 1)
	go func() { c <- this.client.Call(serviceMethod, args, reply) }()
	select {
	case err := <-c:
		return err
	case <-time.After(timeout):
		log.Printf("Push client : rpc %s timed out after %.3fs", serviceMethod, timeout.Seconds())
		return errors.New("timeout")
	}
}
