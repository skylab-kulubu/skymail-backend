package exchangeworker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// ProvaOtherMailboxEnv is another mailbox of the tenant: prova's write to it
// must be refused (the write scope).
const ProvaOtherMailboxEnv = "PROVA_OTHER_MAILBOX"

// maxProvaInput bounds prova's stdin: a certificate and its key.
const maxProvaInput = 64 << 10

// The steps of prova, in order; each prints one line.
var provaSteps = []string{
	"baglanti", "okuma", "kapsam_disi_yazma", "izinsiz_parametre",
	"takma_ad_ekle", "takma_ad_var", "takma_ad_kaldir", "takma_ad_yok",
}

// ProvaOptions are prova's settings beyond the environment (tests).
type ProvaOptions struct {
	// Pwsh replaces the bridge's options built from the environment:
	// Path, Args, Env (the session's fields are prova's own).
	Pwsh *PwshOptions
	// Random makes the test alias's name; crypto/rand when nil.
	Random io.Reader
}

// Prova checks, with the image and the real credentials, that the worker
// can do what it must and nothing more (hub ticket 09's --prova): a session
// opens; info@ reads; a no-op write to another mailbox (its own primary
// address added) is refused, as is a parameter the role does not allow on
// info@ (-DisplayName with its own value); a random test alias is added to
// info@, read, taken off and read again.
//
// Input: EXO_APP_ID, EXO_ORGANIZATION, EXCHANGE_MAILBOX and
// PROVA_OTHER_MAILBOX from the environment (PWSH_PATH and EXCHANGE_SCRIPT
// optional), the certificate and its private key as PEM on stdin. Output on
// stdout, one line per step, "PROVA <step> GECTI|KALDI <class>", then
// "PROVA: GEÇTİ" or "PROVA: KALDI"; never an address. It answers the exit
// code: 0 when every step passed.
func Prova(ctx context.Context, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, opts ProvaOptions) int {
	r := &provaRun{out: stdout, done: map[string]bool{}}
	fail := func(class, why string) int {
		fmt.Fprintln(stderr, "prova: "+why)
		r.line("girdi", false, class)
		return r.finish()
	}
	exo, err := EXOFromEnv(getenv)
	if err != nil {
		return fail("eksik_degisken", err.Error())
	}
	mailbox := strings.ToLower(strings.TrimSpace(getenv(MailboxEnv)))
	_, domain, ok := strings.Cut(mailbox, "@")
	other := strings.TrimSpace(getenv(ProvaOtherMailboxEnv))
	if !ok || domain == "" || other == "" || strings.EqualFold(other, mailbox) {
		return fail("eksik_degisken", fmt.Sprintf("%s and %s (another mailbox) are required", MailboxEnv, ProvaOtherMailboxEnv))
	}
	input, err := io.ReadAll(io.LimitReader(stdin, maxProvaInput+1))
	if err != nil || len(input) > maxProvaInput {
		return fail("sertifika", "stdin: the certificate and its private key, PEM, at most 64 KiB")
	}
	creds, err := CredentialsFromPEM(input)
	if err != nil {
		return fail("sertifika", "stdin: "+err.Error())
	}
	options := PwshOptions{Path: exo.Pwsh, Script: exo.Script}
	if opts.Pwsh != nil {
		options = *opts.Pwsh
	}
	options.Credentials, options.AppID, options.Organization, options.Mailbox = creds, exo.AppID, exo.Organization, mailbox
	bridge := NewPwsh(options)
	defer bridge.Close()

	if err := bridge.Open(ctx); err != nil {
		class, _ := classOf(err)
		r.line("baglanti", false, class)
		return r.finish()
	}
	r.line("baglanti", true, "ok")

	do := func(req Request) (Response, string) {
		res, err := bridge.Do(ctx, req)
		if err != nil {
			class, _ := classOf(err)
			return res, class
		}
		return res, "ok"
	}
	_, class := do(Request{Op: "read"})
	r.line("okuma", class == "ok", class)

	// Refused: the write scope, and the parameters the role allows.
	if _, class := do(Request{Op: "probe_other_write", Target: other}); class == "ok" {
		r.line("kapsam_disi_yazma", false, "yazildi")
	} else {
		r.line("kapsam_disi_yazma", class == ForbiddenClass, class)
	}
	if _, class := do(Request{Op: "probe_param"}); class == "ok" {
		r.line("izinsiz_parametre", false, "yazildi")
	} else {
		r.line("izinsiz_parametre", class == ClassParameterNotFound || class == ForbiddenClass, class)
	}

	random := opts.Random
	if random == nil {
		random = rand.Reader
	}
	suffix := make([]byte, 5)
	if _, err := io.ReadFull(random, suffix); err != nil {
		r.line("takma_ad_ekle", false, "rastgele")
		return r.finish()
	}
	alias := "skymail-prova-" + hex.EncodeToString(suffix) + "@" + domain
	res, class := do(Request{Op: "add", Alias: alias})
	added := class == "ok"
	if added && res.Already {
		class = "zaten_vardi"
	}
	r.line("takma_ad_ekle", added && !res.Already, class)
	if added {
		res, class = do(Request{Op: "has", Alias: alias})
		if class == "ok" && !res.Present {
			class = "yok"
		}
		r.line("takma_ad_var", class == "ok", class)
		// Taken off whatever the read said: prova leaves nothing behind.
		res, class = do(Request{Op: "remove", Alias: alias})
		if class == "ok" && res.Already {
			class = "zaten_yoktu"
		}
		r.line("takma_ad_kaldir", class == "ok", class)
		res, class = do(Request{Op: "has", Alias: alias})
		if class == "ok" && res.Present {
			class = "hala_var"
		}
		r.line("takma_ad_yok", class == "ok", class)
	}
	return r.finish()
}

// ForbiddenClass is the class of a change outside the write scope.
const ForbiddenClass = "forbidden"

type provaRun struct {
	out  io.Writer
	done map[string]bool
	ok   []bool
}

// line prints one step's line.
func (r *provaRun) line(step string, passed bool, class string) {
	word := "KALDI"
	if passed {
		word = "GECTI"
	}
	if class == "" {
		class = ClassUnknown
	}
	fmt.Fprintf(r.out, "PROVA %s %s %s\n", step, word, class)
	r.done[step] = true
	r.ok = append(r.ok, passed)
}

// finish prints the steps not reached as skipped and the verdict, and
// answers the exit code.
func (r *provaRun) finish() int {
	for _, step := range provaSteps {
		if !r.done[step] {
			r.line(step, false, "atlandi")
		}
	}
	for _, ok := range r.ok {
		if !ok {
			fmt.Fprintln(r.out, "PROVA: KALDI")
			return 1
		}
	}
	fmt.Fprintln(r.out, "PROVA: GEÇTİ")
	return 0
}
