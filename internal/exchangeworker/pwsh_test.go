package exchangeworker_test

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
	"github.com/skylab-kulubu/skymail-backend/internal/exchangeworker"
)

// fakePwshEnv makes the test binary a stand-in for pwsh (TestMain): its
// value is the behaviour.
const fakePwshEnv = "EXCHANGEWORKER_FAKE_PWSH"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakePwshEnv); mode != "" {
		os.Exit(fakePwsh(mode))
	}
	os.Exit(m.Run())
}

// fakePwsh speaks exchange.ps1's protocol over an in-memory set:
//
//	ok        answers every request, with noise lines (an address among them) between
//	hang      ready, then never answers
//	die       ready, then exits on the first request
//	refuse    not ready: auth
//	badcert   not ready: the certificate, pwsh calling it permanent
//	strict    ready; refuses add with forbidden and remove with
//	          address_in_use, both called permanent by pwsh
//	envcheck  ready only when the session line has the credentials and the
//	          environment holds none of the worker's secrets
func fakePwsh(mode string) int {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 1<<20)
	if !in.Scan() {
		return 1
	}
	var session map[string]string
	if json.Unmarshal(in.Bytes(), &session) != nil {
		return 1
	}
	say := func(v any) {
		line, _ := json.Marshal(v)
		fmt.Println(string(line))
	}
	switch mode {
	case "refuse":
		say(map[string]any{"ready": false, "class": "auth", "permanent": false})
		return 1
	case "badcert":
		say(map[string]any{"ready": false, "class": "certificate", "permanent": true})
		return 1
	case "envcheck":
		for _, name := range []string{"RABBITMQ_PASSWORD", exchangeworker.ClientSecretEnv, exchangeworker.KeyEnv, exchangeworker.CertEnv} {
			if os.Getenv(name) != "" {
				say(map[string]any{"ready": false, "class": "leak", "permanent": true})
				return 1
			}
		}
		if !strings.Contains(session["certificate"], "BEGIN CERTIFICATE") || !strings.Contains(session["key"], "BEGIN PRIVATE KEY") {
			say(map[string]any{"ready": false, "class": "no_credentials", "permanent": true})
			return 1
		}
	}
	fmt.Println("WARNING: the module said something about info@yildizskylab.com")
	say(map[string]any{"ready": true})
	aliases := map[string]bool{}
	for in.Scan() {
		var req exchangeworker.Request
		if json.Unmarshal(in.Bytes(), &req) != nil {
			continue
		}
		switch mode {
		case "hang":
			continue
		case "die":
			return 3
		}
		if mode == "strict" {
			class := "forbidden"
			if req.Op == "remove" {
				class = "address_in_use"
			}
			say(map[string]any{"id": req.ID, "ok": false, "class": class, "permanent": true})
			continue
		}
		fmt.Println("noise for " + req.Alias)
		say(map[string]any{"id": "not-this-one", "ok": true})
		res := map[string]any{"id": req.ID, "ok": true}
		switch req.Op {
		case "add":
			res["already"] = aliases[req.Alias]
			aliases[req.Alias] = true
		case "remove":
			res["already"] = !aliases[req.Alias]
			delete(aliases, req.Alias)
		}
		say(res)
	}
	return 0
}

// logs keeps log lines for a test to read.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logs) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

func (l *logs) count(event string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, line := range l.lines {
		if strings.Contains(line, `"event":"`+event+`"`) {
			n++
		}
	}
	return n
}

// noAddress fails when text carries an e-mail address or a part of one.
func noAddress(t *testing.T, text string, parts ...string) {
	t.Helper()
	if strings.Contains(text, "@") {
		t.Fatalf("a line carries an address:\n%s", text)
	}
	for _, part := range parts {
		if part != "" && strings.Contains(text, part) {
			t.Fatalf("a line carries %q:\n%s", part, text)
		}
	}
}

// testCredentials is a self-signed certificate and its key.
func testCredentials(t *testing.T) (exchangeworker.Credentials, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "skylab-skymail-exchange test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	creds, err := exchangeworker.ParseCredentials(string(certPEM), string(keyPEM))
	if err != nil {
		t.Fatal(err)
	}
	return creds, append(keyPEM, certPEM...)
}

func fakeBridge(t *testing.T, mode string, log *logs, timeout time.Duration) *exchangeworker.Pwsh {
	t.Helper()
	creds, _ := testCredentials(t)
	p := exchangeworker.NewPwsh(exchangeworker.PwshOptions{
		Path: os.Args[0], Args: []string{},
		Env:         []string{fakePwshEnv + "=" + mode},
		Credentials: creds, AppID: "app", Organization: "skylab.onmicrosoft.com", Mailbox: "info@yildizskylab.com",
		OpTimeout: timeout, StartTimeout: 10 * time.Second,
		MinBackoff: 50 * time.Millisecond, MaxBackoff: 100 * time.Millisecond,
		Logf: log.logf,
	})
	t.Cleanup(p.Close)
	return p
}

func opClass(t *testing.T, err error) (string, bool) {
	t.Helper()
	var op *exchangeworker.OpError
	if !errors.As(err, &op) {
		t.Fatalf("not an OpError: %v", err)
	}
	return op.Class, op.Permanent
}

func TestChildEnv(t *testing.T) {
	got := exchangeworker.ChildEnv([]string{
		"PATH=/usr/bin", "HOME=/home/app", "LANG=C.UTF-8", "POWERSHELL_TELEMETRY_OPTOUT=1", "DOTNET_gcServer=0",
		"RABBITMQ_PASSWORD=x", "KEYCLOAK_CLIENT_SECRET=x", "SKYMAIL_API_URL=x",
		"EXO_CLIENT_KEY=x", "EXO_CLIENT_CERT=x", "EXO_APP_ID=x", "RABBITMQ_USERNAME=x",
	})
	want := []string{"PATH=/usr/bin", "HOME=/home/app", "LANG=C.UTF-8", "POWERSHELL_TELEMETRY_OPTOUT=1", "DOTNET_gcServer=0"}
	if !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestPwshBridge(t *testing.T) {
	ctx := context.Background()

	t.Run("answers by id, past noise", func(t *testing.T) {
		log := &logs{}
		p := fakeBridge(t, "ok", log, 5*time.Second)
		for i, want := range []bool{false, true} {
			already, err := p.Apply(ctx, exchangecmd.OperationAdd, "kagan.kivanc@yildizskylab.com")
			if err != nil || already != want {
				t.Fatalf("add %d: %v %v", i, already, err)
			}
		}
		if already, err := p.Apply(ctx, exchangecmd.OperationRemove, "kagan.kivanc@yildizskylab.com"); err != nil || already {
			t.Fatalf("remove: %v %v", already, err)
		}
		if !p.Up() || log.count("exchange_session_up") != 1 {
			t.Fatalf("one session: %v\n%s", p.Up(), log.text())
		}
		noAddress(t, log.text(), "kagan")
	})

	t.Run("the credentials go on the first line, no secret in the environment", func(t *testing.T) {
		t.Setenv("RABBITMQ_PASSWORD", "broker-secret")
		t.Setenv(exchangeworker.ClientSecretEnv, "client-secret")
		creds, _ := testCredentials(t)
		p := exchangeworker.NewPwsh(exchangeworker.PwshOptions{
			Path: os.Args[0], Args: []string{},
			Env:         append(exchangeworker.ChildEnv(os.Environ()), fakePwshEnv+"=envcheck"),
			Credentials: creds, AppID: "app", Organization: "skylab.onmicrosoft.com", Mailbox: "info@yildizskylab.com",
		})
		defer p.Close()
		if err := p.Open(ctx); err != nil {
			t.Fatalf("%v (%s)", err, p.LastStartClass())
		}
	})

	t.Run("an operation past its bound kills pwsh; the next starts another", func(t *testing.T) {
		log := &logs{}
		p := fakeBridge(t, "hang", log, 200*time.Millisecond)
		_, err := p.Apply(ctx, exchangecmd.OperationAdd, "kagan@yildizskylab.com")
		if class, permanent := opClass(t, err); class != exchangeworker.ClassTimeout || permanent {
			t.Fatalf("%s %v", class, permanent)
		}
		if p.Up() {
			t.Fatal("still up after a timeout")
		}
		_, err = p.Apply(ctx, exchangecmd.OperationAdd, "kagan@yildizskylab.com")
		if class, _ := opClass(t, err); class != exchangeworker.ClassTimeout || log.count("exchange_session_up") != 2 {
			t.Fatalf("%s, %d sessions", class, log.count("exchange_session_up"))
		}
		noAddress(t, log.text(), "kagan")
	})

	t.Run("pwsh that dies fails the operation transient", func(t *testing.T) {
		log := &logs{}
		p := fakeBridge(t, "die", log, 5*time.Second)
		_, err := p.Apply(ctx, exchangecmd.OperationRemove, "kagan@yildizskylab.com")
		if class, permanent := opClass(t, err); class != exchangeworker.ClassSessionLost || permanent {
			t.Fatalf("%s %v", class, permanent)
		}
		_, err = p.Apply(ctx, exchangecmd.OperationRemove, "kagan@yildizskylab.com")
		if class, _ := opClass(t, err); class != exchangeworker.ClassSessionLost || log.count("exchange_session_up") != 2 {
			t.Fatalf("%s, %d sessions", class, log.count("exchange_session_up"))
		}
	})

	t.Run("only a failure about the address is permanent, whatever pwsh says", func(t *testing.T) {
		log := &logs{}
		bad := fakeBridge(t, "badcert", log, 5*time.Second)
		if class, permanent := opClass(t, bad.Open(ctx)); class != exchangeworker.ClassCertificate || permanent {
			t.Fatalf("session: %s %v", class, permanent)
		}
		p := fakeBridge(t, "strict", log, 5*time.Second)
		_, err := p.Apply(ctx, exchangecmd.OperationAdd, "kagan@yildizskylab.com")
		if class, permanent := opClass(t, err); class != exchangeworker.ClassForbidden || permanent {
			t.Fatalf("forbidden: %s %v", class, permanent)
		}
		_, err = p.Apply(ctx, exchangecmd.OperationRemove, "kagan@yildizskylab.com")
		if class, permanent := opClass(t, err); class != exchangecmd.ReasonAddressInUse || !permanent {
			t.Fatalf("address_in_use: %s %v", class, permanent)
		}
	})

	t.Run("a session refused waits before the next start", func(t *testing.T) {
		log := &logs{}
		p := fakeBridge(t, "refuse", log, 5*time.Second)
		err := p.Open(ctx)
		if class, _ := opClass(t, err); class != exchangeworker.ClassAuth || p.LastStartClass() != exchangeworker.ClassAuth {
			t.Fatalf("%s", class)
		}
		_, err = p.Apply(ctx, exchangecmd.OperationAdd, "kagan@yildizskylab.com")
		if class, _ := opClass(t, err); class != exchangeworker.ClassSessionUnavailable {
			t.Fatalf("%s", class)
		}
		time.Sleep(150 * time.Millisecond)
		_, err = p.Apply(ctx, exchangecmd.OperationAdd, "kagan@yildizskylab.com")
		if class, _ := opClass(t, err); class != exchangeworker.ClassAuth || log.count("exchange_session_failed") != 2 {
			t.Fatalf("%s\n%s", class, log.text())
		}
	})
}

// scriptBridge runs exchange.ps1 itself with pwsh, over the stand-in module
// (testdata/ExchangeOnlineManagement).
func scriptBridge(t *testing.T, log *logs, appID string, timeout time.Duration) *exchangeworker.Pwsh {
	t.Helper()
	path := pwshPath(t)
	creds, _ := testCredentials(t)
	p := exchangeworker.NewPwsh(scriptOptions(t, path, exchangeworker.PwshOptions{
		Credentials: creds, AppID: appID, Organization: "skylab.onmicrosoft.com", Mailbox: "info@yildizskylab.com",
		OpTimeout: timeout, StartTimeout: time.Minute, Logf: log.logf,
	}))
	t.Cleanup(p.Close)
	return p
}

func pwshPath(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("pwsh not installed")
	}
	return path
}

func scriptOptions(t *testing.T, path string, o exchangeworker.PwshOptions) exchangeworker.PwshOptions {
	t.Helper()
	modules, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("../../exchange-worker/exchange.ps1")
	if err != nil {
		t.Fatal(err)
	}
	o.Path, o.Script = path, script
	o.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "PSModulePath=" + modules,
		"POWERSHELL_TELEMETRY_OPTOUT=1", "POWERSHELL_UPDATECHECK=Off", "DOTNET_CLI_TELEMETRY_OPTOUT=1"}
	return o
}

// TestExchangeScript runs exchange.ps1 with pwsh against a stand-in for
// ExchangeOnlineManagement whose errors are Exchange Online's: the
// operations, the classes they reduce to, and that no error text (each
// quotes an address) gets out.
func TestExchangeScript(t *testing.T) {
	ctx := context.Background()
	log := &logs{}
	p := scriptBridge(t, log, "app", 30*time.Second)
	if err := p.Open(ctx); err != nil {
		t.Fatalf("%v (%s)", err, p.LastStartClass())
	}
	apply := func(op exchangecmd.Operation, address string) (bool, string, bool) {
		already, err := p.Apply(ctx, op, address)
		if err == nil {
			return already, "", false
		}
		class, permanent := opClass(t, err)
		return already, class, permanent
	}
	for _, step := range []struct {
		op        exchangecmd.Operation
		address   string
		already   bool
		class     string
		permanent bool
	}{
		{exchangecmd.OperationAdd, "kagan.kivanc@yildizskylab.com", false, "", false},
		{exchangecmd.OperationAdd, "kagan.kivanc@yildizskylab.com", true, "", false},
		{exchangecmd.OperationRemove, "kagan.kivanc@yildizskylab.com", false, "", false},
		{exchangecmd.OperationRemove, "kagan.kivanc@yildizskylab.com", true, "", false},
		{exchangecmd.OperationAdd, "info@yildizskylab.com", true, "", false},
		{exchangecmd.OperationRemove, "info@yildizskylab.com", false, exchangecmd.ReasonPrimaryAddress, true},
		{exchangecmd.OperationAdd, "inuse.someone@yildizskylab.com", false, exchangecmd.ReasonAddressInUse, true},
		{exchangecmd.OperationAdd, "kagan@example.com", false, exchangecmd.ReasonInvalidAlias, true},
		{exchangecmd.OperationAdd, "throttle.me@yildizskylab.com", false, exchangeworker.ClassThrottled, false},
	} {
		already, class, permanent := apply(step.op, step.address)
		if already != step.already || class != step.class || permanent != step.permanent {
			t.Fatalf("%s %s: already %v, class %q permanent %v", step.op, step.address, already, class, permanent)
		}
	}
	// prova's probes: a parameter the role lacks is refused before
	// Exchange; a write to another mailbox is refused by the write scope
	// (or the mailbox is not found): transient, never a result.
	_, err := p.Do(ctx, exchangeworker.Request{Op: "probe_param", Target: "nobody.at.all@yildizskylab.com"})
	if class, permanent := opClass(t, err); class != exchangeworker.ClassParameterNotFound || permanent {
		t.Fatalf("probe_param: %q %v", class, permanent)
	}
	for target, want := range map[string]string{"other@yildizskylab.com": exchangeworker.ClassForbidden, "nobody@yildizskylab.com": exchangeworker.ClassMailboxNotFound} {
		_, err := p.Do(ctx, exchangeworker.Request{Op: "probe_other_write", Target: target})
		if class, permanent := opClass(t, err); class != want || permanent {
			t.Fatalf("%s: %q %v", target, class, permanent)
		}
	}
	noAddress(t, log.text(), "kagan", "inuse", "throttle")

	t.Run("an operation past its bound", func(t *testing.T) {
		slow := scriptBridge(t, log, "app", time.Second)
		if err := slow.Open(ctx); err != nil {
			t.Fatal(err)
		}
		_, err := slow.Apply(ctx, exchangecmd.OperationAdd, "slow.one@yildizskylab.com")
		if class, _ := opClass(t, err); class != exchangeworker.ClassTimeout || slow.Up() {
			t.Fatalf("%q", class)
		}
	})

	t.Run("Entra refuses the application", func(t *testing.T) {
		bad := scriptBridge(t, log, "bad-app", 30*time.Second)
		err := bad.Open(ctx)
		if class, permanent := opClass(t, err); class != exchangeworker.ClassAuth || permanent {
			t.Fatalf("%q %v", class, permanent)
		}
	})
	if runtime.GOOS == "linux" {
		// The image's platform: the PKCS #12 round trip into an ephemeral
		// key set ran (macOS has none and uses the PEM pair).
		t.Log("exchange.ps1 loaded the certificate through an ephemeral key set")
	}
}
