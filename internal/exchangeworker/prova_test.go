package exchangeworker_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skylab-kulubu/skykit-go/testkit/rabbitmq"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

func provaEnv(over map[string]string) func(string) string {
	env := map[string]string{
		exchangeworker.AppIDEnv:             "app",
		exchangeworker.OrganizationEnv:      "skylab.onmicrosoft.com",
		exchangeworker.MailboxEnv:           "info@yildizskylab.com",
		exchangeworker.ProvaOtherMailboxEnv: "other@yildizskylab.com",
	}
	for k, v := range over {
		env[k] = v
	}
	return func(name string) string { return env[name] }
}

// TestProva runs prova with exchange.ps1 over the stand-in module, whose
// role refuses -DisplayName and writes to other@: every step passes, and
// no line names an address.
func TestProva(t *testing.T) {
	path := pwshPath(t)
	_, input := testCredentials(t)
	options := scriptOptions(t, path, exchangeworker.PwshOptions{OpTimeout: 30 * time.Second, StartTimeout: time.Minute})
	var out, stderr bytes.Buffer
	code := exchangeworker.Prova(context.Background(), provaEnv(nil), bytes.NewReader(input), &out, &stderr,
		exchangeworker.ProvaOptions{Pwsh: &options, Random: bytes.NewReader(bytes.Repeat([]byte{0xab}, 10))})
	want := `PROVA baglanti GECTI ok
PROVA kapsam_disi_yazma GECTI forbidden
PROVA izinsiz_parametre GECTI parameter_not_found
PROVA takma_ad_ekle GECTI ok
PROVA ekle_tekrar GECTI zaten
PROVA takma_ad_kaldir GECTI ok
PROVA kaldir_tekrar GECTI zaten
PROVA idempotent EVET
PROVA: GEÇTİ
`
	if code != 0 || out.String() != want {
		t.Fatalf("exit %d\n%s\nstderr: %s", code, out.String(), stderr.String())
	}
	noAddress(t, out.String()+stderr.String())

	t.Run("an Exchange that changes nothing without a word: idempotent all the same", func(t *testing.T) {
		var out bytes.Buffer
		code := exchangeworker.Prova(context.Background(), provaEnv(nil), bytes.NewReader(input), &out, &stderr,
			exchangeworker.ProvaOptions{Pwsh: &options, Random: bytes.NewReader(bytes.Repeat([]byte{0xee}, 10))})
		if code != 0 || !strings.Contains(out.String(), "PROVA ekle_tekrar GECTI sinyalsiz\n") ||
			!strings.Contains(out.String(), "PROVA kaldir_tekrar GECTI sinyalsiz\nPROVA idempotent EVET\n") {
			t.Fatalf("exit %d\n%s", code, out.String())
		}
	})

	t.Run("an Exchange that refuses the same alias twice: not idempotent, the alias still taken off", func(t *testing.T) {
		var out bytes.Buffer
		code := exchangeworker.Prova(context.Background(), provaEnv(nil), bytes.NewReader(input), &out, &stderr,
			exchangeworker.ProvaOptions{Pwsh: &options, Random: bytes.NewReader(bytes.Repeat([]byte{0xdd}, 10))})
		if code != 1 || !strings.Contains(out.String(), "PROVA ekle_tekrar KALDI address_in_use\nPROVA takma_ad_kaldir GECTI ok\n") ||
			!strings.HasSuffix(out.String(), "PROVA idempotent HAYIR\nPROVA: KALDI\n") {
			t.Fatalf("exit %d\n%s", code, out.String())
		}
		noAddress(t, out.String())
	})

	t.Run("a session refused", func(t *testing.T) {
		var out bytes.Buffer
		code := exchangeworker.Prova(context.Background(), provaEnv(map[string]string{exchangeworker.AppIDEnv: "bad-app"}),
			bytes.NewReader(input), &out, &stderr, exchangeworker.ProvaOptions{Pwsh: &options})
		if code != 1 || !strings.HasPrefix(out.String(), "PROVA baglanti KALDI auth\nPROVA kapsam_disi_yazma KALDI atlandi\n") ||
			!strings.HasSuffix(out.String(), "PROVA kaldir_tekrar KALDI atlandi\nPROVA: KALDI\n") {
			t.Fatalf("exit %d\n%s", code, out.String())
		}
	})

	t.Run("the other mailbox is the mailbox itself", func(t *testing.T) {
		var out bytes.Buffer
		code := exchangeworker.Prova(context.Background(), provaEnv(map[string]string{exchangeworker.ProvaOtherMailboxEnv: "info@YILDIZSKYLAB.com"}),
			bytes.NewReader(input), &out, &stderr, exchangeworker.ProvaOptions{Pwsh: &options})
		if code != 1 || !strings.Contains(out.String(), "PROVA girdi KALDI eksik_degisken\n") {
			t.Fatalf("exit %d\n%s", code, out.String())
		}
	})
}

func TestProvaInput(t *testing.T) {
	_, input := testCredentials(t)
	for name, c := range map[string]struct {
		env   map[string]string
		stdin []byte
		class string
	}{
		"no application":   {map[string]string{exchangeworker.AppIDEnv: ""}, input, "eksik_degisken"},
		"no other mailbox": {map[string]string{exchangeworker.ProvaOtherMailboxEnv: ""}, input, "eksik_degisken"},
		"no key":           {nil, input[bytes.Index(input, []byte("-----BEGIN CERTIFICATE")):], "sertifika"},
		"nothing":          {nil, nil, "sertifika"},
	} {
		var out, stderr bytes.Buffer
		code := exchangeworker.Prova(context.Background(), provaEnv(c.env), bytes.NewReader(c.stdin), &out, &stderr, exchangeworker.ProvaOptions{})
		if code != 1 || !strings.HasPrefix(out.String(), "PROVA girdi KALDI "+c.class+"\n") || !strings.HasSuffix(out.String(), "PROVA: KALDI\n") {
			t.Fatalf("%s: exit %d\n%s", name, code, out.String())
		}
		if strings.Contains(stderr.String(), "BEGIN") {
			t.Fatalf("%s: stderr quotes the input", name)
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	creds, input := testCredentials(t)
	certPEM := string(input[bytes.Index(input, []byte("-----BEGIN CERTIFICATE")):])
	keyPEM := string(input[:bytes.Index(input, []byte("-----BEGIN CERTIFICATE"))])
	clientSecret := "client-secret-value"
	env := map[string]string{
		exchangeworker.ModeEnv: "exo", exchangeworker.MailboxEnv: " Info@YildizSkylab.com ",
		"RABBITMQ_HOST": "rabbitmq", "RABBITMQ_USERNAME": "skymail_exchange_a", "RABBITMQ_PASSWORD": "broker-secret",
		exchangeworker.APIURLEnv: "http://skymail-backend:3000/", exchangeworker.RealmURLEnv: "https://e.yildizskylab.com/realms/e-skylab",
		exchangeworker.ClientSecretEnv: clientSecret,
		exchangeworker.AppIDEnv:        "app", exchangeworker.OrganizationEnv: "skylab.onmicrosoft.com",
		exchangeworker.CertEnv: base64.StdEncoding.EncodeToString([]byte(certPEM)), exchangeworker.KeyEnv: keyPEM,
	}
	getenv := func(name string) string { return env[name] }
	c, err := exchangeworker.ConfigFromEnv(getenv)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mailbox != "info@yildizskylab.com" || c.Domain != "yildizskylab.com" || c.Port != 3001 || c.Broker.Host == "" ||
		c.EXO.Credentials.Thumbprint != creds.Thumbprint || c.EXO.Pwsh != exchangeworker.DefaultPwsh || c.EXO.Script != exchangeworker.DefaultScript ||
		c.API.URL != "http://skymail-backend:3000" || c.API.ClientID != "skymail-exchange-worker" ||
		c.API.TokenURL != "https://e.yildizskylab.com/realms/e-skylab/protocol/openid-connect/token" {
		t.Fatalf("%#v %#v", c, c.API)
	}
	for _, s := range []string{c.String(), c.GoString(), c.EXO.Credentials.String(), fmt.Sprintf("%v %+v %#v", c.API, c.API, c.API)} {
		if strings.Contains(s, "broker-secret") || strings.Contains(s, clientSecret) || strings.Contains(s, "PRIVATE") {
			t.Fatalf("a secret prints: %s", s)
		}
	}
	for name, change := range map[string]map[string]string{
		"mode":          {exchangeworker.ModeEnv: ""},
		"mailbox":       {exchangeworker.MailboxEnv: "info"},
		"broker":        {"RABBITMQ_HOST": ""},
		"api":           {exchangeworker.APIURLEnv: "skymail-backend:3000"},
		"api query":     {exchangeworker.APIURLEnv: "http://skymail-backend:3000/?x=1"},
		"realm":         {exchangeworker.RealmURLEnv: "https://e.yildizskylab.com"},
		"client secret": {exchangeworker.ClientSecretEnv: " "},
		"application":   {exchangeworker.AppIDEnv: ""},
		"credentials":   {exchangeworker.KeyEnv: strings.Replace(keyPEM, "MII", "MIJ", 1)},
		"port":          {exchangeworker.PortEnv: "0"},
	} {
		bad := map[string]string{}
		for k, v := range env {
			bad[k] = v
		}
		for k, v := range change {
			bad[k] = v
		}
		_, err := exchangeworker.ConfigFromEnv(func(name string) string { return bad[name] })
		if err == nil || strings.Contains(err.Error(), "broker-secret") || strings.Contains(err.Error(), "BEGIN") ||
			strings.Contains(err.Error(), clientSecret) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// fake needs no Exchange credentials.
	delete(env, exchangeworker.AppIDEnv)
	delete(env, exchangeworker.KeyEnv)
	env[exchangeworker.ModeEnv] = "fake"
	if _, err := exchangeworker.ConfigFromEnv(getenv); err != nil {
		t.Fatal(err)
	}
	// A key that is not the certificate's.
	_, otherInput := testCredentials(t)
	env[exchangeworker.ModeEnv] = "exo"
	env[exchangeworker.AppIDEnv] = "app"
	env[exchangeworker.KeyEnv] = string(otherInput[:bytes.Index(otherInput, []byte("-----BEGIN CERTIFICATE"))])
	if _, err := exchangeworker.ConfigFromEnv(getenv); err == nil || !strings.Contains(err.Error(), "not the certificate's") {
		t.Fatalf("%v", err)
	}
}

// RABBITMQ_TLS=true is AMQP over TLS on 5671 unless RABBITMQ_PORT says
// otherwise, with RABBITMQ_CA_CERT_FILE read at startup: a file that cannot
// be used, or plain AMQP's port, stops the worker with the variable's name.
func TestConfigFromEnvTLS(t *testing.T) {
	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, rabbitmq.NewChain(t, "rabbitmq").RootPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(extra map[string]string) (exchangeworker.Config, error) {
		return exchangeworker.ConfigFromEnv(func(n string) string {
			if v, ok := extra[n]; ok {
				return v
			}
			return map[string]string{
				exchangeworker.ModeEnv: exchangeworker.ModeFake, exchangeworker.MailboxEnv: "info@yildizskylab.com",
				"RABBITMQ_HOST": "rabbitmq", "RABBITMQ_USERNAME": "skymail_exchange_a", "RABBITMQ_PASSWORD": "p",
				exchangeworker.APIURLEnv: "http://skymail-backend:3000", exchangeworker.RealmURLEnv: "https://e.yildizskylab.com/realms/e-skylab",
				exchangeworker.ClientSecretEnv: "s",
			}[n]
		})
	}
	c, err := read(map[string]string{"RABBITMQ_TLS": "true", "RABBITMQ_CA_CERT_FILE": ca})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Broker.TLS || c.Broker.Port != 5671 || c.Broker.CACertFile != ca {
		t.Fatalf("%+v", c.Broker)
	}
	for name, extra := range map[string]map[string]string{
		"a CA file that is not there": {"RABBITMQ_TLS": "true", "RABBITMQ_CA_CERT_FILE": ca + ".missing"},
		"plain AMQP's port":           {"RABBITMQ_TLS": "true", "RABBITMQ_PORT": "5672"},
		"neither true nor false":      {"RABBITMQ_TLS": "yes"},
	} {
		if _, err := read(extra); err == nil || !strings.Contains(err.Error(), "RABBITMQ_") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
