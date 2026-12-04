package exchangeworker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skylab-kulubu/skymail-backend/internal/exchangecmd"
)

// The bridge's bounds.
const (
	// DefaultOpTimeout bounds one operation: pwsh is killed and started
	// again after it (hub ticket 10: 90 s).
	DefaultOpTimeout = 90 * time.Second
	// DefaultStartTimeout bounds pwsh's start and Connect-ExchangeOnline.
	DefaultStartTimeout = 2 * time.Minute
	// maxLine bounds one line pwsh writes.
	maxLine = 1 << 20
)

// The bridge's protocol: JSON lines on pwsh's stdin and stdout
// (exchange.ps1). The first line Go writes is the session's (init); pwsh
// answers it with a ready line. Each later line is a request, answered by a
// response with its id. Anything else pwsh writes is not read.
type pwshInit struct {
	Certificate  string `json:"certificate"`
	Key          string `json:"key"`
	AppID        string `json:"app_id"`
	Organization string `json:"organization"`
	Mailbox      string `json:"mailbox"`
}

// Request is one operation on the mailbox: add, remove; prova's
// probe_other_write (a no-op write to Target, its own primary address) and
// probe_param (a parameter the role lacks, on Target, an identity that does
// not exist).
type Request struct {
	ID     string `json:"id"`
	Op     string `json:"op"`
	Alias  string `json:"alias,omitempty"`
	Target string `json:"target,omitempty"`
}

// Response is pwsh's answer: done (OK) with Already (Exchange said nothing
// changed), or not done with a Class.
type Response struct {
	ID        string `json:"id"`
	Ready     *bool  `json:"ready,omitempty"`
	OK        bool   `json:"ok"`
	Already   bool   `json:"already"`
	Class     string `json:"class"`
	Permanent bool   `json:"permanent"`
}

// PwshOptions are a Pwsh's settings; zero values take the defaults.
type PwshOptions struct {
	// Path is pwsh, Args its arguments (nil: -NoLogo -NoProfile
	// -NonInteractive -File Script).
	Path   string
	Args   []string
	Script string
	// Env is pwsh's environment (nil: ChildEnv(os.Environ())).
	Env []string
	// Session is what the first line carries: the credentials, the
	// application, the organization and the mailbox.
	Credentials  Credentials
	AppID        string
	Organization string
	Mailbox      string
	OpTimeout    time.Duration
	StartTimeout time.Duration
	// MinBackoff and MaxBackoff bound the wait between two starts that
	// failed.
	MinBackoff, MaxBackoff time.Duration
	Logf                   func(format string, args ...any)
}

// Pwsh is Exchange through a long-lived pwsh process: one operation at a
// time, each bounded by OpTimeout. A process that dies or overruns is killed
// and the operation fails transient; the next one starts a new process,
// waiting longer between starts that fail.
type Pwsh struct {
	opts PwshOptions

	mu        sync.Mutex
	proc      *pwshProc
	seq       int64
	nextStart time.Time
	backoff   time.Duration
	up        atomic.Bool
	// lastClass is the class the last start failed with (prova's).
	lastClass string
}

// NewPwsh is the bridge; nothing starts until Start or the first operation.
func NewPwsh(opts PwshOptions) *Pwsh {
	if opts.Args == nil {
		opts.Args = []string{"-NoLogo", "-NoProfile", "-NonInteractive", "-File", opts.Script}
	}
	if opts.Env == nil {
		opts.Env = ChildEnv(os.Environ())
	}
	if opts.OpTimeout <= 0 {
		opts.OpTimeout = DefaultOpTimeout
	}
	if opts.StartTimeout <= 0 {
		opts.StartTimeout = DefaultStartTimeout
	}
	if opts.MinBackoff <= 0 {
		opts.MinBackoff = time.Second
	}
	if opts.MaxBackoff < opts.MinBackoff {
		opts.MaxBackoff = max(time.Minute, opts.MinBackoff)
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}
	return &Pwsh{opts: opts}
}

// ChildEnv is the part of environ pwsh gets: what the runtime needs (PATH,
// HOME, locale, time zone, temporary directory, module path) and the
// POWERSHELL_* and DOTNET_* settings. The broker's password, the command key
// and the certificate stay in the Go process.
func ChildEnv(environ []string) []string {
	keep := map[string]bool{"PATH": true, "HOME": true, "LANG": true, "LC_ALL": true, "LC_CTYPE": true,
		"TZ": true, "TMPDIR": true, "PSModulePath": true}
	var out []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		if keep[name] || strings.HasPrefix(name, "POWERSHELL_") || strings.HasPrefix(name, "DOTNET_") {
			out = append(out, kv)
		}
	}
	return out
}

// Up says whether a session is open.
func (p *Pwsh) Up() bool { return p.up.Load() }

// Start opens the session now, trying again with a growing wait until it is
// open or ctx ends: the worker's first command does not wait for it.
func (p *Pwsh) Start(ctx context.Context) {
	for ctx.Err() == nil {
		p.mu.Lock()
		err := p.ensure(ctx)
		wait := time.Until(p.nextStart)
		p.mu.Unlock()
		if err == nil {
			return
		}
		sleep(ctx, max(wait, p.opts.MinBackoff))
	}
}

// Open opens the session now when none is open (and the wait after a
// failed start is over).
func (p *Pwsh) Open(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ensure(ctx)
}

// Apply is Exchange's: add or remove address.
func (p *Pwsh) Apply(ctx context.Context, op exchangecmd.Operation, address string) (bool, error) {
	res, err := p.Do(ctx, Request{Op: string(op), Alias: address})
	if err != nil {
		return false, err
	}
	return res.Already, nil
}

// Do runs one request and answers pwsh's response when it says done; an
// *OpError when it says not, or the process failed it.
func (p *Pwsh) Do(ctx context.Context, req Request) (Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.ensure(ctx); err != nil {
		return Response{}, err
	}
	p.seq++
	req.ID = strconv.FormatInt(p.seq, 10)
	line, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	proc := p.proc
	if _, err := proc.stdin.Write(append(line, '\n')); err != nil {
		p.stop(ClassSessionLost)
		return Response{}, transient(ClassSessionLost)
	}
	timer := time.NewTimer(p.opts.OpTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			// The answer, when it comes, is dropped by its id.
			return Response{}, ctx.Err()
		case <-timer.C:
			p.stop(ClassTimeout)
			return Response{}, transient(ClassTimeout)
		case res, ok := <-proc.lines:
			if !ok {
				p.stop(ClassSessionLost)
				return Response{}, transient(ClassSessionLost)
			}
			if res.ID != req.ID {
				continue
			}
			if res.OK {
				return res, nil
			}
			class := res.Class
			if class == "" {
				class = ClassProtocol
			}
			// Only a failure about the address is permanent (a result);
			// whatever pwsh says of the rest (the configuration, the
			// session) is transient here.
			permanent := res.Permanent && PermanentClass(class)
			if !permanent && (class == ClassAuth || class == ClassSessionLost) {
				// The session itself: a new one next time.
				p.stop(class)
			}
			return res, &OpError{Class: class, Permanent: permanent}
		}
	}
}

// LastStartClass is the class the last start failed with, "" when it did
// not.
func (p *Pwsh) LastStartClass() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastClass
}

// Close stops the process.
func (p *Pwsh) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stop("")
}

// ensure has a session open, starting one when there is none and the wait
// after the last failed start is over. Called with mu held.
func (p *Pwsh) ensure(ctx context.Context) error {
	if p.proc != nil && !p.proc.exited() {
		return nil
	}
	if p.proc != nil {
		p.stop(ClassSessionLost)
	}
	if time.Now().Before(p.nextStart) {
		return transient(ClassSessionUnavailable)
	}
	proc, class, err := p.start(ctx)
	if err != nil {
		p.lastClass = class
		if p.backoff < p.opts.MinBackoff {
			p.backoff = p.opts.MinBackoff
		} else {
			p.backoff = min(p.backoff*2, p.opts.MaxBackoff)
		}
		p.nextStart = time.Now().Add(p.backoff + time.Duration(rand.Int64N(int64(p.backoff)/5+1)))
		p.opts.Logf(`{"event":"exchange_session_failed","level":"warn","class":%q,"retry_in":%q}`, class, p.backoff.String())
		return err
	}
	p.proc, p.backoff, p.lastClass = proc, 0, ""
	p.up.Store(true)
	p.opts.Logf(`{"event":"exchange_session_up"}`)
	return nil
}

// start runs pwsh, hands it the session's line and waits for its ready line.
func (p *Pwsh) start(ctx context.Context) (*pwshProc, string, error) {
	cmd := exec.Command(p.opts.Path, p.opts.Args...)
	cmd.Env = p.opts.Env
	// Stderr is not read: pwsh's own error text may quote an address.
	cmd.Stderr = nil
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, ClassSessionUnavailable, transient(ClassSessionUnavailable)
	}
	// A pipe of its own rather than StdoutPipe: Wait does not close it
	// under the reader, which reads until pwsh's end of it closes.
	stdout, writer, err := os.Pipe()
	if err != nil {
		return nil, ClassSessionUnavailable, transient(ClassSessionUnavailable)
	}
	cmd.Stdout = writer
	err = cmd.Start()
	_ = writer.Close()
	if err != nil {
		_ = stdout.Close()
		return nil, ClassSessionUnavailable, transient(ClassSessionUnavailable)
	}
	proc := &pwshProc{cmd: cmd, stdin: stdin, lines: make(chan Response, 16), done: make(chan struct{})}
	go proc.read(stdout)
	go func() {
		_ = cmd.Wait()
		close(proc.done)
	}()
	init, _ := json.Marshal(pwshInit{
		Certificate: p.opts.Credentials.CertPEM, Key: p.opts.Credentials.KeyPEM,
		AppID: p.opts.AppID, Organization: p.opts.Organization, Mailbox: p.opts.Mailbox,
	})
	if _, err := stdin.Write(append(init, '\n')); err != nil {
		proc.kill()
		return nil, ClassSessionUnavailable, transient(ClassSessionUnavailable)
	}
	timer := time.NewTimer(p.opts.StartTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			proc.kill()
			return nil, ClassSessionUnavailable, ctx.Err()
		case <-timer.C:
			proc.kill()
			return nil, ClassTimeout, transient(ClassTimeout)
		case res, ok := <-proc.lines:
			if !ok {
				proc.kill()
				return nil, ClassSessionLost, transient(ClassSessionLost)
			}
			if res.Ready == nil {
				continue
			}
			if *res.Ready {
				return proc, "", nil
			}
			proc.kill()
			class := res.Class
			if class == "" {
				class = ClassUnknown
			}
			// A session that does not open (a certificate, the module, the
			// application unknown to Entra …) is the configuration's, never
			// a command's: transient, the retries, then the DLQ's alarm.
			return nil, class, transient(class)
		}
	}
}

// stop ends the process, if any; class says why. Close (class empty) lets
// the script disconnect first: its stdin closes and it has a few seconds to
// exit; anything else kills it at once.
func (p *Pwsh) stop(class string) {
	if p.proc == nil {
		return
	}
	if class == "" {
		p.proc.quit()
	} else {
		p.proc.kill()
	}
	p.proc = nil
	p.up.Store(false)
	if class != "" {
		p.opts.Logf(`{"event":"exchange_session_lost","level":"warn","class":%q}`, class)
	}
}

// pwshProc is one pwsh process.
type pwshProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	// lines are its JSON object lines, closed when stdout ends.
	lines chan Response
	done  chan struct{}
	once  sync.Once
}

// read hands over every line of stdout that is a JSON object; the rest is
// dropped unread (and never logged).
func (p *pwshProc) read(stdout io.ReadCloser) {
	defer close(p.lines)
	defer stdout.Close()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 64<<10), maxLine)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var res Response
		if json.Unmarshal(line, &res) != nil {
			continue
		}
		select {
		case p.lines <- res:
		case <-p.done:
			return
		}
	}
	// A line too long, or the pipe gone: what is left is not read.
	_, _ = io.Copy(io.Discard, stdout)
}

func (p *pwshProc) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// quit closes stdin, which ends the script's loop (Disconnect-ExchangeOnline),
// and kills the process if it has not exited within a few seconds.
func (p *pwshProc) quit() {
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
	p.kill()
}

// kill ends the process and waits a moment for it.
func (p *pwshProc) kill() {
	p.once.Do(func() {
		_ = p.stdin.Close()
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Kill()
		}
	})
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
}

// sleep waits d or until ctx ends, and reports whether it waited all of d.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
