// Package exchangeworker is SkyMail's Exchange worker
// (skymail-exchange-worker; hub ticket 10, e-skylab ADR 0104): it reads the
// backend's commands from RabbitMQ (skymail.exchange), reads each command's
// record from SkyMail's API with its own service account (the claim check:
// no address travels on RabbitMQ), adds the club address to info@ as an
// alias or takes it off in Exchange Online, and publishes the result on
// skymail.events. It has no database: the change is idempotent by nature
// (the address is in the mailbox's set or not), the result's id is the
// command's (exchangecmd.ResultID), and a command is acked only once its
// result is confirmed by the broker.
//
// The Go process knows RabbitMQ; a long-lived pwsh child process
// (exchange.ps1, ExchangeOnlineManagement) knows Exchange alone. Only this
// process holds the certificate Exchange trusts: the backend cannot reach
// Exchange, the worker cannot reach the database or Graph; it reads from
// SkyMail only the record of a live command (application permission
// skymail:exchange).
//
// No log line carries a person's data: a command's id, type and version,
// the outcome or reason, how long it took. pwsh's own error text never
// leaves pwsh: the script reduces it to a class.
package exchangeworker

import (
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/skylab-kulubu/skykit-go/events"
)

// The worker's variables. The broker's are events' (RABBITMQ_HOST,
// RABBITMQ_PORT, RABBITMQ_VHOST, RABBITMQ_USERNAME, RABBITMQ_PASSWORD), always
// required: the worker has nothing to do without it. SkyMail's API and the
// worker's Keycloak client are API's (SKYMAIL_API_URL, KEYCLOAK_REALM_URL,
// KEYCLOAK_CLIENT_ID, KEYCLOAK_CLIENT_SECRET), required too.
const (
	// ModeEnv is exo (Exchange Online through pwsh) or fake (an in-memory
	// set of aliases: the sandbox and CI). Required.
	ModeEnv = "EXCHANGE_WORKER_MODE"
	// MailboxEnv is the one mailbox the worker changes (info@): it is not in
	// the commands, so a command cannot point the worker at another one.
	MailboxEnv = "EXCHANGE_MAILBOX"
	// AppIDEnv and OrganizationEnv are the Entra application
	// (skylab-skymail-exchange) and the tenant's primary .onmicrosoft.com
	// domain Connect-ExchangeOnline takes. exo only.
	AppIDEnv        = "EXO_APP_ID"
	OrganizationEnv = "EXO_ORGANIZATION"
	// CertEnv and KeyEnv are the application's certificate and its private
	// key: PEM, or base64 of PEM or DER (as GRAPH_CLIENT_CERT and
	// GRAPH_CLIENT_KEY are read). exo only; OpenBao references in a
	// deployment, never handed to pwsh through argv or its environment.
	CertEnv = "EXO_CLIENT_CERT"
	KeyEnv  = "EXO_CLIENT_KEY"
	// PortEnv is the internal port of /healthz and /metrics (3001 unset).
	PortEnv = "EXCHANGE_WORKER_PORT"
	// PwshEnv and ScriptEnv are pwsh and the script, the image's when unset.
	PwshEnv   = "PWSH_PATH"
	ScriptEnv = "EXCHANGE_SCRIPT"
)

// The modes.
const (
	ModeEXO  = "exo"
	ModeFake = "fake"
)

// The defaults.
const (
	DefaultPort   = 3001
	DefaultPwsh   = "/opt/microsoft/powershell/7/pwsh"
	DefaultScript = "/app/exchange.ps1"
)

// Config is the worker's configuration. Nothing in it prints a secret.
type Config struct {
	Mode    string
	Mailbox string
	// Domain is the mailbox's: every alias is on it.
	Domain string
	Broker events.Broker
	API    API
	Port   int
	EXO    EXO
}

// EXO is how the worker reaches Exchange Online (exo mode).
type EXO struct {
	AppID        string
	Organization string
	Credentials  Credentials
	Pwsh         string
	Script       string
}

// ConfigFromEnv reads the variables. An error names the variable, never its
// value.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	var c Config
	switch c.Mode = strings.TrimSpace(getenv(ModeEnv)); c.Mode {
	case ModeEXO, ModeFake:
	default:
		return Config{}, fmt.Errorf("%s must be %s or %s", ModeEnv, ModeEXO, ModeFake)
	}
	c.Mailbox = strings.ToLower(strings.TrimSpace(getenv(MailboxEnv)))
	local, domain, ok := strings.Cut(c.Mailbox, "@")
	if !ok || local == "" || domain == "" || strings.ContainsAny(c.Mailbox, " \t/\"'") {
		return Config{}, fmt.Errorf("%s must be the mailbox's address", MailboxEnv)
	}
	c.Domain = domain
	// The broker is always needed (RABBITMQ_*). The worker dials plain AMQP
	// itself (amqppub.Dial): TLS is refused until it dials through
	// skykit-go's events, rather than sent as plain AMQP to the TLS port.
	broker, err := events.BrokerFromEnv(getenv)
	if err != nil {
		return Config{}, err
	}
	if broker.TLS {
		return Config{}, fmt.Errorf("%s=true is not supported by the Exchange worker yet", events.TLSEnv)
	}
	c.Broker = broker
	if c.API, err = APIFromEnv(getenv); err != nil {
		return Config{}, err
	}
	c.Port = DefaultPort
	if raw := strings.TrimSpace(getenv(PortEnv)); raw != "" {
		port, err := strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("%s must be a port number from 1 to 65535", PortEnv)
		}
		c.Port = port
	}
	if c.Mode == ModeFake {
		return c, nil
	}
	if c.EXO, err = EXOFromEnv(getenv); err != nil {
		return Config{}, err
	}
	creds, err := ParseCredentials(getenv(CertEnv), getenv(KeyEnv))
	if err != nil {
		return Config{}, fmt.Errorf("%s and %s: %w", CertEnv, KeyEnv, err)
	}
	c.EXO.Credentials = creds
	return c, nil
}

// EXOFromEnv reads the application, the organization, pwsh and the script;
// the credentials are the caller's (the worker's variables, prova's stdin).
func EXOFromEnv(getenv func(string) string) (EXO, error) {
	e := EXO{
		AppID:        strings.TrimSpace(getenv(AppIDEnv)),
		Organization: strings.TrimSpace(getenv(OrganizationEnv)),
		Pwsh:         strings.TrimSpace(getenv(PwshEnv)),
		Script:       strings.TrimSpace(getenv(ScriptEnv)),
	}
	if e.AppID == "" {
		return EXO{}, fmt.Errorf("%s is required in %s mode", AppIDEnv, ModeEXO)
	}
	if !strings.Contains(e.Organization, ".") || strings.ContainsAny(e.Organization, " /@") {
		return EXO{}, fmt.Errorf("%s must be the tenant's primary .onmicrosoft.com domain", OrganizationEnv)
	}
	if e.Pwsh == "" {
		e.Pwsh = DefaultPwsh
	}
	if e.Script == "" {
		e.Script = DefaultScript
	}
	return e, nil
}

// String is the startup line's summary: no secret.
func (c Config) String() string {
	s := fmt.Sprintf("mode %s, mailbox domain %s, broker %s, client %s", c.Mode, c.Domain, c.Broker.String(), c.API.ClientID)
	if c.Mode == ModeEXO {
		s += fmt.Sprintf(", certificate %s until %s", c.EXO.Credentials.Thumbprint, c.EXO.Credentials.NotAfter.Format(time.DateOnly))
	}
	return s
}

// GoString keeps %#v from printing a secret.
func (c Config) GoString() string { return "exchangeworker.Config{" + c.String() + "}" }

// Credentials are the application's certificate and private key as pwsh
// takes them (X509Certificate2.CreateFromPem): a CERTIFICATE block and a
// PKCS #8 PRIVATE KEY block. They never print.
type Credentials struct {
	CertPEM string
	KeyPEM  string
	// Thumbprint is the certificate's SHA-256 thumbprint, hex (public);
	// NotAfter when it expires.
	Thumbprint string
	NotAfter   time.Time
}

// String keeps the key out of a log line.
func (c Credentials) String() string { return "exchangeworker.Credentials{" + c.Thumbprint + "}" }

// GoString keeps %#v from printing the key.
func (c Credentials) GoString() string { return c.String() }

// ParseCredentials reads a certificate and its private key (PKCS #8 or
// PKCS #1), each PEM or base64 of PEM or DER, and checks they belong
// together. The error never quotes a value.
func ParseCredentials(cert, key string) (Credentials, error) {
	certDER, err := decodeDER(cert, "CERTIFICATE")
	if err != nil {
		return Credentials{}, fmt.Errorf("the certificate: %w", err)
	}
	keyDER, err := decodeDER(key, "PRIVATE KEY", "RSA PRIVATE KEY")
	if err != nil {
		return Credentials{}, fmt.Errorf("the private key: %w", err)
	}
	return credentials(certDER, keyDER)
}

// CredentialsFromPEM reads a certificate and its private key from PEM blocks
// in any order (prova's stdin: the certificate file and the key file one
// after the other).
func CredentialsFromPEM(data []byte) (Credentials, error) {
	var certDER, keyDER []byte
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		switch block.Type {
		case "CERTIFICATE":
			if certDER == nil {
				certDER = block.Bytes
			}
		case "PRIVATE KEY", "RSA PRIVATE KEY":
			if keyDER != nil {
				return Credentials{}, errors.New("more than one private key")
			}
			keyDER = block.Bytes
		}
	}
	if certDER == nil || keyDER == nil {
		return Credentials{}, errors.New("a CERTIFICATE block and a PRIVATE KEY block are needed")
	}
	return credentials(certDER, keyDER)
}

func credentials(certDER, keyDER []byte) (Credentials, error) {
	certificate, err := x509.ParseCertificate(certDER)
	if err != nil {
		return Credentials{}, errors.New("the certificate does not read")
	}
	var signer crypto.Signer
	if parsed, err := x509.ParsePKCS8PrivateKey(keyDER); err == nil {
		s, ok := parsed.(crypto.Signer)
		if !ok {
			return Credentials{}, errors.New("the private key cannot sign")
		}
		signer = s
	} else if rsaKey, err := x509.ParsePKCS1PrivateKey(keyDER); err == nil {
		signer = rsaKey
	} else {
		return Credentials{}, errors.New("the private key does not read")
	}
	type equaler interface{ Equal(crypto.PublicKey) bool }
	public, ok := signer.Public().(equaler)
	if !ok || !public.Equal(certificate.PublicKey) {
		return Credentials{}, errors.New("the private key is not the certificate's")
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(signer)
	if err != nil {
		return Credentials{}, errors.New("the private key cannot be written as PKCS #8")
	}
	sum := sha256.Sum256(certDER)
	return Credentials{
		CertPEM:    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})),
		KeyPEM:     string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})),
		Thumbprint: hex.EncodeToString(sum[:]),
		NotAfter:   certificate.NotAfter.UTC(),
	}, nil
}

// decodeDER reads value as PEM, or base64 of PEM or DER: internal/msauth's
// decodeDER as it is (copied there from skylab-kulubu/skynotify-backend@de5251439eeb
// internal/msauth/msauth.go; Copyright (c) 2026 Enes Genç, MIT Lisansı, tam metin:
// THIRD_PARTY_NOTICES.md).
func decodeDER(value string, pemTypes ...string) ([]byte, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, errors.New("empty")
	}
	raw := []byte(value)
	if !strings.Contains(value, "-----BEGIN ") {
		compact := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
				return -1
			}
			return r
		}, value)
		decoded, err := base64.StdEncoding.DecodeString(compact)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(compact, "="))
		}
		if err != nil {
			return nil, errors.New("neither PEM nor base64")
		}
		raw = decoded
	}
	if !strings.Contains(string(raw), "-----BEGIN ") {
		return raw, nil
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("a PEM block that does not read")
	}
	for _, want := range pemTypes {
		if block.Type == want {
			return block.Bytes, nil
		}
	}
	return nil, fmt.Errorf("a PEM block of type %q, want %s", block.Type, strings.Join(pemTypes, " or "))
}
