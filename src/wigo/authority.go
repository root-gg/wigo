package wigo

import (
	"errors"
	"log"

	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"maps"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode"

	"fmt"

	"github.com/google/uuid"
)

// The Authority is responsible to handle the security
// of the push system. The server certificate is used to
// allow the clients to verify the server identity and
// the private key is used to sign the clients uuid
// to allow the server to verify the clients identities.
//
// Allowed client are stored in an allowed list persisted
// on the file system, so one can easily revoke clients.
type Authority struct {
	key        []byte
	privateKey *rsa.PrivateKey

	cert        []byte
	certificate *x509.Certificate

	config *PushServerConfig

	// Guards the maps : every rpc call and http request runs in its own goroutine
	lock sync.RWMutex

	Waiting map[string]string
	Allowed map[string]string
	Tokens  map[string]string

	// SHA-256 of the secret a client chose, by uuid. Without it the uuid,
	// which the api shows to every reader, would be enough to get a signature.
	secrets map[string]string
}

func NewAuthority(config *PushServerConfig) (this *Authority) {
	this = new(Authority)
	this.config = config

	// Load CA certificate
	var err error
	if this.cert, err = os.ReadFile(this.config.SslCert); err == nil {
		if block, _ := pem.Decode(this.cert); block != nil {
			if this.certificate, err = x509.ParseCertificate(block.Bytes); err != nil {
				log.Fatal("Authority : Unable to parse x509 certificate")
			}
		} else {
			log.Fatal("Authority : Unable to decode pem certificate")
		}
	} else {
		log.Fatal("Authority : Unable to read certificate")
	}

	// Load CA private key. It signs every client uuid : without it nobody can
	// be admitted, and a Hello would have nothing to check signatures against.
	if this.key, err = os.ReadFile(this.config.SslKey); err != nil {
		log.Fatalf("Authority : Unable to read private key %s : %s", this.config.SslKey, err)
	}
	if this.privateKey, err = parsePrivateKey(this.key); err != nil {
		log.Fatalf("Authority : Unable to load private key %s : %s", this.config.SslKey, err)
	}
	if bits := this.privateKey.N.BitLen(); bits < minPushKeyBits {
		log.Printf("Authority : the private key %s is %d bits, replace it with a %d bits one", this.config.SslKey, bits, minPushKeyBits)
	}

	this.Waiting = make(map[string]string)
	this.Allowed = make(map[string]string)
	this.Tokens = make(map[string]string)
	this.secrets = make(map[string]string)
	this.LoadAllowedList()

	return
}

const maxClientHostnameLength = 253

// uuid.Parse takes any version, the nil uuid included
func parseClientUuid(clientUuid string) (parsed uuid.UUID, err error) {
	parsed, err = uuid.Parse(clientUuid)
	if err == nil && (parsed.Version() < 1 || parsed.Version() > 5) {
		err = errors.New("unsupported uuid version")
	}
	return
}

// A uuid as clients generate it : the only thing the server key ever signs
func validClientUuid(clientUuid string) bool {
	parsed, err := parseClientUuid(clientUuid)
	return err == nil && parsed.String() == clientUuid
}

// A hostname that fits on one line of the allowed clients file and reads back the same
func validClientHostname(hostname string) bool {
	if hostname == "" || len(hostname) > maxClientHostnameLength || strings.TrimSpace(hostname) != hostname {
		return false
	}
	for _, char := range hostname {
		if char == unicode.ReplacementChar || !unicode.IsPrint(char) {
			return false
		}
	}
	return true
}

// Check is a given uuid is in the waiting list
func (this *Authority) IsWaiting(uuid string) bool {
	this.lock.RLock()
	defer this.lock.RUnlock()
	_, ok := this.Waiting[uuid]
	return ok
}

// Check is a given uuid is in the allowed list
func (this *Authority) IsAllowed(uuid string) bool {
	this.lock.RLock()
	defer this.lock.RUnlock()
	_, ok := this.Allowed[uuid]
	return ok
}

// The hostname an allowed client is known under
func (this *Authority) AllowedHostname(uuid string) (hostname string, ok bool) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	hostname, ok = this.Allowed[uuid]
	return
}

// Copies of both lists, never the live maps
func (this *Authority) Snapshot() (waiting map[string]string, allowed map[string]string) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	return maps.Clone(this.Waiting), maps.Clone(this.Allowed)
}

// Return the server certificate
func (this *Authority) GetServerCertificate() []byte {
	return this.cert
}

func hashClientSecret(secret string) string {
	digest := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(digest[:])
}

// What generate_cert makes : smaller keys still work, with a warning
const minPushKeyBits = 4096

// An RSA key in PEM, PKCS#1 ("RSA PRIVATE KEY", what generate_cert writes) or
// PKCS#8 ("PRIVATE KEY", what openssl writes by default)
func parsePrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("not a PEM file")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("neither a PKCS#1 nor a PKCS#8 private key")
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("a %T, uuid signatures need an RSA key", parsed)
	}
	return key, nil
}

// Add a client to the waiting list
func (this *Authority) AddClientToWaitingList(uuid string, hostname string) (err error) {
	return this.RegisterClient(uuid, hostname, "")
}

// Add a client to the waiting list, bound to its secret if it sent one. The
// first registration of a uuid binds it, a later one cannot change it.
func (this *Authority) RegisterClient(uuid string, hostname string, secret string) (err error) {
	if !validClientUuid(uuid) {
		return errors.New("Authority : Invalid uuid")
	}
	if !validClientHostname(hostname) {
		return errors.New("Authority : Invalid hostname")
	}

	this.lock.Lock()
	if _, ok := this.Waiting[uuid]; ok {
		this.lock.Unlock()
		return nil
	}
	if len(this.Waiting) >= this.config.MaxWaitingClients {
		this.lock.Unlock()
		return errors.New("Authority : Too many waiting clients")
	}
	this.Waiting[uuid] = hostname
	if secret != "" {
		this.secrets[uuid] = hashClientSecret(secret)
	}
	this.lock.Unlock()

	// Not under the lock : the notification channel is unbuffered
	message := fmt.Sprintf("New client %s", hostname)
	SendNotification(NewNotice(message))
	log.Printf("Authority : %s", message)
	LocalWigo.AddLog(LocalWigo, INFO, message)

	return nil
}

// Whether the secret matches the one the client is bound to. A client that
// never sent one, older than secrets, is not bound to any.
func (this *Authority) CheckSecret(uuid string, secret string) bool {
	this.lock.RLock()
	stored, bound := this.secrets[uuid]
	this.lock.RUnlock()

	if !bound {
		return secret != "" || !this.config.RequireClientSecret
	}
	return subtle.ConstantTimeCompare([]byte(stored), []byte(hashClientSecret(secret))) == 1
}

// CheckSecretToSign is CheckSecret for a signature request. With
// RequireClientSecret an unbound client gets none : it already has its
// signature, and anyone knowing its uuid could ask for one.
func (this *Authority) CheckSecretToSign(uuid string, secret string) bool {
	this.lock.RLock()
	_, bound := this.secrets[uuid]
	this.lock.RUnlock()

	if !bound && this.config.RequireClientSecret {
		return false
	}
	return this.CheckSecret(uuid, secret)
}

// Why CheckSecret or CheckSecretToSign refused a client, for the log
func (this *Authority) SecretRefusal(uuid string, secret string) string {
	this.lock.RLock()
	_, bound := this.secrets[uuid]
	this.lock.RUnlock()

	switch {
	case !bound && secret == "":
		return "it sent no secret and RequireClientSecret is on, upgrade it"
	case !bound:
		return "it is not bound to a secret yet and RequireClientSecret is on, revoke it and let it register again"
	case secret == "":
		return "it sent no secret, but its uuid is bound to one"
	default:
		return "its secret does not match"
	}
}

// Bind an allowed client that is not bound yet, once it proved itself with
// its signature : how a client admitted before secrets gets one.
func (this *Authority) BindSecret(uuid string, secret string) {
	if secret == "" {
		return
	}

	this.lock.Lock()
	defer this.lock.Unlock()

	if _, allowed := this.Allowed[uuid]; !allowed {
		return
	}
	if _, bound := this.secrets[uuid]; bound {
		return
	}
	this.secrets[uuid] = hashClientSecret(secret)
	if err := this.saveAllowedList(); err != nil {
		log.Println(err)
	}
	log.Printf("Authority : client %s bound to its secret", uuid)
}

// Load the allowed clients list from the file system
// The file format is one "uuid hostname [secret hash]" per line,
// every non matching line will be ignored
func (this *Authority) LoadAllowedList() (err error) {
	content, err := os.ReadFile(this.config.AllowedClientsFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		log.Fatalf("Authority : Error opening allowed clients file %s", err)
	}

	// Format is 7ebd737f-e424-4fd5-77d0-24205f651111 Hostname, then the secret hash if any
	re := regexp.MustCompile(`^([[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}) (.+?)(?: ([0-9a-f]{64}))?$`)

	this.lock.Lock()
	defer this.lock.Unlock()

	// A bad line is skipped, never a reason not to start
	for _, line := range strings.Split(string(content), "\n") {
		result := re.FindStringSubmatch(strings.TrimSuffix(line, "\r"))
		if len(result) != 4 || !validClientHostname(strings.TrimSpace(result[2])) {
			if line != "" {
				if len(line) > 100 {
					line = line[:100] + "..."
				}
				log.Printf("Authority : Ignoring invalid allowed client line %q", line)
			}
			continue
		}

		// Verify the uuid validity
		uuid, err := parseClientUuid(result[1])
		if err != nil {
			log.Printf("Authority : Ignoring allowed client with an invalid uuid %s : %s", result[1], err)
			continue
		}

		this.Allowed[uuid.String()] = strings.TrimSpace(result[2])
		if result[3] != "" {
			this.secrets[uuid.String()] = result[3]
		}
	}

	return nil
}

// Persist the allowed clients list on the file system
// The file format is one "uuid hostname [secret hash]" per line,
// every non matching line will be ignored
func (this *Authority) SaveAllowedList() (err error) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	return this.saveAllowedList()
}

// The caller holds the lock
func (this *Authority) saveAllowedList() (err error) {
	allowedClientsFile, err := os.OpenFile(this.config.AllowedClientsFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err == nil {
		defer allowedClientsFile.Close()
		for uuid, hostname := range this.Allowed {
			line := uuid + " " + hostname
			if hash, bound := this.secrets[uuid]; bound {
				line += " " + hash
			}
			allowedClientsFile.Write([]byte(line + "\n"))
		}
	} else {
		log.Fatalf("Authority : Failed to create uuid file : %s", err)
	}
	return
}

// Add a client to the allowed list. The client have to be
// in the waiting list. // TODO remove this limitation
func (this *Authority) AllowClient(uuid string) (err error) {
	this.lock.Lock()
	hostname, ok := this.Waiting[uuid]
	if !ok {
		this.lock.Unlock()
		return errors.New("Authority : Invalid uuid " + uuid)
	}
	delete(this.Waiting, uuid)
	this.Allowed[uuid] = hostname
	if err := this.saveAllowedList(); err != nil {
		// Fatal ?
		log.Println(err)
	}
	this.lock.Unlock()

	message := hostname + " added to allowed list"
	log.Printf("Authority : %s", message)
	LocalWigo.AddLog(LocalWigo, INFO, message)
	return
}

// Update the hostname for an allowed client if it has changed.
func (this *Authority) UpdateAllowedHostname(uuid string, hostname string) {
	// Keep the name we have over one that would not read back from the file
	if !validClientHostname(hostname) {
		return
	}

	this.lock.Lock()
	defer this.lock.Unlock()

	if current, ok := this.Allowed[uuid]; ok && current != hostname {
		this.Allowed[uuid] = hostname
		if err := this.saveAllowedList(); err != nil {
			log.Println(err)
		}
		log.Printf("Authority : updated hostname for %s: %s -> %s", uuid, current, hostname)
	}
}

// Remove a client from the allowed list, revoke tokens if any and
// remove client data.
// TODO The dedup data in gopentsdb are leaked.
func (this *Authority) RevokeClient(uuid string) (err error) {
	this.lock.Lock()
	waitingHostname, wasWaiting := this.Waiting[uuid]
	delete(this.Waiting, uuid)
	delete(this.secrets, uuid)
	allowedHostname, wasAllowed := this.Allowed[uuid]
	if wasAllowed {
		delete(this.Allowed, uuid)
		if err := this.saveAllowedList(); err != nil {
			// Fatal ?
			log.Println(err)
		}
	}
	for token, u := range this.Tokens {
		if uuid == u {
			delete(this.Tokens, token)
			log.Println("Authority : token " + token + " revoked")
		}
	}
	this.lock.Unlock()

	if wasWaiting {
		log.Println("Authority : " + waitingHostname + " removed from waiting list")
	}
	if wasAllowed {
		message := allowedHostname + " removed from the allowed list"
		log.Printf("Authority : %s", message)
		LocalWigo.AddLog(LocalWigo, INFO, message)
		ForgetPushedMetrics(allowedHostname)
	}
	if tmp, ok := LocalWigo.RemoteWigos.Get(uuid); ok {
		wigo := tmp.(*Wigo)
		LocalWigo.RemoteWigos.Remove(uuid)
		log.Println("Authority : " + wigo.Hostname + " removed")
	}
	return
}

// Sign a client's uuid with the server's private key
func (this *Authority) GetUuidSignature(uuid string, hostname string) (uuidSignature []byte, err error) {
	// The key is the TLS key too : never sign anything but a uuid
	if !validClientUuid(uuid) {
		return nil, errors.New("Authority : Invalid uuid")
	}

	hash := crypto.SHA256.New()
	hash.Write([]byte(uuid))
	digest := hash.Sum(nil)
	uuidSignature, err = rsa.SignPKCS1v15(rand.Reader, this.privateKey, crypto.SHA256, digest)
	if err != nil {
		err = errors.New("Authority : Failed to sign uuid for " + hostname + " : " + err.Error())
		log.Println(err)
	}
	return
}

// Verify the validity of an uuid signature
func (this *Authority) VerifyUuidSignature(uuid string, uuidSignature []byte) (err error) {
	hash := crypto.SHA256.New()
	hash.Write([]byte(uuid))
	digest := hash.Sum(nil)
	err = rsa.VerifyPKCS1v15(&this.privateKey.PublicKey, crypto.SHA256, digest, uuidSignature)
	return
}

// Generate a token to use as a proof of identity for all subsequent requests
func (this *Authority) GetToken(clientUuid string) (token string, err error) {
	if t, err := uuid.NewRandom(); err == nil {
		token = t.String()
		this.lock.Lock()
		for t, u := range this.Tokens {
			if clientUuid == u {
				delete(this.Tokens, t)
			}
		}
		this.Tokens[token] = clientUuid
		this.lock.Unlock()
	} else {
		err = errors.New("Authority : Unable to generate token : " + err.Error())
		log.Println(err)
	}

	return
}

// Verify the validity of a token
func (this *Authority) VerifyToken(uuid string, token string) (err error) {
	this.lock.RLock()
	u, ok := this.Tokens[token]
	this.lock.RUnlock()

	if ok {
		if uuid != u {
			err = errors.New("Authority : Invalid token " + token + " for client with uuid " + uuid)
			log.Println(err)
		}
	} else {
		err = errors.New("Authority : Invalid token " + token + " for client with uuid " + uuid)
		log.Println(err)
	}

	return
}

// Revoke a token
func (this *Authority) RevokeToken(uuid string, token string) (err error) {
	this.lock.Lock()
	defer this.lock.Unlock()

	if u, ok := this.Tokens[token]; ok {
		if uuid == u {
			delete(this.Tokens, token)
		} else {
			err = errors.New("Authority : Invalid token " + token + " for client with uuid " + uuid)
			log.Println(err)
		}
	} else {
		err = errors.New("Authority : Invalid token " + token + " for client with uuid " + uuid)
		log.Println(err)
	}

	return
}
