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
	"baglanti", "kapsam_disi_yazma", "izinsiz_parametre",
	"takma_ad_ekle", "ekle_tekrar", "takma_ad_kaldir", "kaldir_tekrar",
}

// The classes of the repeat steps: Exchange said nothing changed, or did
// it without a word.
const (
	ClassAlready   = "zaten"
	ClassNoSignal  = "sinyalsiz"
	ClassParamOpen = "parametre_acik"
)

// ProvaOptions are prova's settings beyond the environment (tests).
type ProvaOptions struct {
	// Pwsh replaces the bridge's options built from the environment:
	// Path, Args, Env (the session's fields are prova's own).
	Pwsh *PwshOptions
	// Random makes the test alias's name; crypto/rand when nil.
	Random io.Reader
}

// Prova checks, with the image and the real credentials, that the worker
// can do what it must and nothing more (hub ticket 09's --prova), and
// measures how Set-Mailbox answers the same change twice in the real
// tenant (e-skylab ADR 0104: the worker's role has Set-Mailbox alone and
// never reads the mailbox, so "already there" and "already gone" come from
// Exchange's answer): a session opens; a no-op write to another mailbox (its
// own primary address added) is refused (the write scope: forbidden, or the
// mailbox not found); a parameter the role lacks (-DisplayName, on an
// identity that does not exist) is refused before Exchange; a random test
// alias is added to info@, added again, taken off, taken off again. The
// repeats pass when Exchange takes them without an error (zaten: it said
// nothing changed; sinyalsiz: it said nothing); an error there means
// Set-Mailbox is not idempotent for the worker.
//
// Input: EXO_APP_ID, EXO_ORGANIZATION, EXCHANGE_MAILBOX and
// PROVA_OTHER_MAILBOX (another mailbox's primary address) from the
// environment (PWSH_PATH and EXCHANGE_SCRIPT optional), the certificate and
// its private key as PEM on stdin. Output on stdout, one line per step,
// "PROVA <step> GECTI|KALDI <class>", then "PROVA idempotent
// EVET|HAYIR|OLCULEMEDI" and "PROVA: GEÇTİ" or "PROVA: KALDI"; never an
// address. It answers the exit code: 0 when every step passed.
func Prova(ctx context.Context, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, opts ProvaOptions) int {
	r := &provaRun{out: stdout, done: map[string]bool{}, passes: map[string]bool{}}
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
	random := opts.Random
	if random == nil {
		random = rand.Reader
	}
	suffix := make([]byte, 10)
	if _, err := io.ReadFull(random, suffix); err != nil {
		r.line("kapsam_disi_yazma", false, "rastgele")
		return r.finish()
	}

	// Refused: the write scope (a mailbox outside it is refused or not
	// even found), and a parameter the role lacks.
	if _, class := do(Request{Op: "probe_other_write", Target: other}); class == "ok" {
		r.line("kapsam_disi_yazma", false, "yazildi")
	} else {
		r.line("kapsam_disi_yazma", class == ClassForbidden || class == ClassMailboxNotFound, class)
	}
	nobody := "skymail-prova-yok-" + hex.EncodeToString(suffix[5:]) + "@" + domain
	switch _, class := do(Request{Op: "probe_param", Target: nobody}); class {
	case ClassParameterNotFound:
		r.line("izinsiz_parametre", true, class)
	case "ok", ClassMailboxNotFound, ClassForbidden:
		// The parameter reached Exchange: the role has it.
		r.line("izinsiz_parametre", false, ClassParamOpen)
	default:
		r.line("izinsiz_parametre", false, class)
	}

	alias := "skymail-prova-" + hex.EncodeToString(suffix[:5]) + "@" + domain
	res, class := do(Request{Op: "add", Alias: alias})
	added := class == "ok"
	if added && res.Already {
		class = "zaten_vardi"
	}
	r.line("takma_ad_ekle", added && !res.Already, class)
	idempotent := "OLCULEMEDI"
	if added {
		res, class = do(Request{Op: "add", Alias: alias})
		again := repeatClass(res, class)
		r.line("ekle_tekrar", class == "ok", again)
		// Taken off whatever the repeat said: prova leaves nothing behind.
		res, class = do(Request{Op: "remove", Alias: alias})
		removed := class == "ok"
		if removed && res.Already {
			class = "zaten_yoktu"
		}
		r.line("takma_ad_kaldir", removed && !res.Already, class)
		if removed {
			res2, class2 := do(Request{Op: "remove", Alias: alias})
			r.line("kaldir_tekrar", class2 == "ok", repeatClass(res2, class2))
			idempotent = "HAYIR"
			if r.passed("ekle_tekrar") && r.passed("kaldir_tekrar") {
				idempotent = "EVET"
			}
		} else if !r.passed("ekle_tekrar") {
			idempotent = "HAYIR"
		}
	}
	fmt.Fprintf(r.out, "PROVA idempotent %s\n", idempotent)
	return r.finish()
}

// repeatClass is a repeat step's class: zaten (Exchange said nothing
// changed), sinyalsiz (done without a word), or the failure's class.
func repeatClass(res Response, class string) string {
	if class != "ok" {
		return class
	}
	if res.Already {
		return ClassAlready
	}
	return ClassNoSignal
}

type provaRun struct {
	out    io.Writer
	done   map[string]bool
	passes map[string]bool
	ok     []bool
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
	r.passes[step] = passed
	r.ok = append(r.ok, passed)
}

// passed says whether step's line said GECTI.
func (r *provaRun) passed(step string) bool { return r.passes[step] }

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
