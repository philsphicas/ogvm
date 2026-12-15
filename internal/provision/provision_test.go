package provision

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGuest plays the firmware's console: getty, login with its forced
// password change, and a root shell that knows the ogcli hostname commands.
type fakeGuest struct {
	mu       sync.Mutex
	out      chan []byte
	state    string
	line     string
	hostname string
	password string
	forced   bool
	newPass  string
	// Behaviour switches.
	gettyRestarts  int  // times "root" gets a fresh login prompt instead
	hostnameFails  bool // ogcli update exits 1
	readbackFails  bool // ogcli get exits 1
	readbackWrong  bool // ogcli get reports another hostname
	ignoreLogout   bool // exit does nothing
	minLength      int
	refusedAnswers int
	logins         int
	// restartsAfterPassword: times getty restarts instead of answering a
	// password.
	restartsAfterPassword int
	// restartsTakingPassword: times a getty restarts after asking for the
	// password and takes the password as a user name.
	restartsTakingPassword int
	// kernelMessages: a kernel message follows each password prompt.
	kernelMessages bool
	// stalledBanner: a login stalls in its "Last login: " banner until
	// the next line.
	stalledBanner bool
	// quietRefusal: a refused new password only gets the prompt again.
	quietRefusal bool
}

func newGuest(password string, forced bool) *fakeGuest {
	g := &fakeGuest{out: make(chan []byte, 1024), state: "login", hostname: "om2248-10g",
		password: password, forced: forced, minLength: 8}
	g.emit("\r\nom2248-10g login: ")
	return g
}

func (g *fakeGuest) emit(s string) { g.out <- []byte(s) }

func (g *fakeGuest) Read(timeout time.Duration) ([]byte, error) {
	select {
	case data := <-g.out:
		return data, nil
	case <-time.After(timeout):
		return nil, os.ErrDeadlineExceeded
	}
}

func (g *fakeGuest) Write(data []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, b := range data {
		if b != '\r' {
			g.line += string([]byte{b})
			continue
		}
		line := g.line
		g.line = ""
		g.handle(line)
	}
	return len(data), nil
}

var commandLine = regexp.MustCompile(`^(.*); printf '\\n%s_%s_END\\n' (OGVM_[0-9A-F]+) "\$\?"$`)

func (g *fakeGuest) prompt() string { return "\r\n" + g.hostname + " login: " }

func (g *fakeGuest) handle(line string) {
	switch g.state {
	case "login":
		if line != "root" {
			g.emit(g.prompt())
			return
		}
		if g.gettyRestarts > 0 {
			g.gettyRestarts--
			g.emit(g.prompt())
			return
		}
		if g.kernelMessages {
			// The prompt and a kernel message arrive together.
			g.emit("root\r\nPassword: [   12.345678] igb 0000:01:00.0 net2: link down\r\n** replaying previous printk message **\r\n")
		} else {
			g.emit("root\r\nPassword: ")
		}
		g.state = "password"
	case "banner":
		g.emit("Mon Dec 14 23:42:44 UTC 2026 on ttyS0\r\nroot@" + g.hostname + ":~# ")
		g.state = "shell"
	case "wrong-user":
		g.emit("\r\n\r\nLogin incorrect" + g.prompt())
		g.state = "login"
	case "password":
		if g.restartsTakingPassword > 0 {
			g.restartsTakingPassword--
			g.emit(g.prompt() + line + "\r\nPassword: ")
			g.state = "wrong-user"
			return
		}
		if g.restartsAfterPassword > 0 {
			g.restartsAfterPassword--
			g.emit(g.prompt())
			g.state = "login"
			return
		}
		g.logins++
		switch {
		case line == g.password && g.forced:
			g.emit("\r\nYou are required to change your password immediately (administrator enforced).\r\n" +
				"Password Requirements:\r\n-> Must be at least 8 characters long\r\nChanging password for root.\r\nEnter current password: ")
			g.state = "current"
		case line == g.password && g.stalledBanner:
			g.emit("\r\nLast login: ")
			g.state = "banner"
		case line == g.password:
			g.emit("\r\nroot@" + g.hostname + ":~# ")
			g.state = "shell"
		default:
			g.emit("\r\n\r\nLogin incorrect" + g.prompt())
			g.state = "login"
		}
	case "current":
		if line != g.password {
			g.emit("\r\npasswd: Authentication token manipulation error" + g.prompt())
			g.state = "login"
			return
		}
		g.emit("\r\nNew password: ")
		g.state = "new"
	case "new":
		if len(line) < g.minLength {
			g.refusedAnswers++
			if g.refusedAnswers >= 3 {
				g.emit("\r\nBAD PASSWORD: it is too short\r\npasswd: Have exhausted maximum number of retries for service" + g.prompt())
				g.state = "login"
				return
			}
			if g.quietRefusal {
				g.emit("\r\nNew password: ")
			} else {
				g.emit("\r\nBAD PASSWORD: it is too short\r\nNew password: ")
			}
			return
		}
		g.newPass = line
		g.emit("\r\nRetype new password: ")
		g.state = "retype"
	case "retype":
		if line != g.newPass {
			g.emit("\r\nSorry, passwords do not match." + g.prompt())
			g.state = "login"
			return
		}
		g.password, g.forced = line, false
		g.emit("\r\nroot@" + g.hostname + ":~# ")
		g.state = "shell"
	case "passwd-new":
		if len(line) < g.minLength {
			g.refusedAnswers++
			if g.refusedAnswers >= 3 {
				g.emit("BAD PASSWORD: it is too short\r\npasswd: Have exhausted maximum number of retries for service\r\nroot@" + g.hostname + ":~# ")
				g.state = "shell"
				return
			}
			g.emit("BAD PASSWORD: it is too short\r\nNew password: ")
			return
		}
		g.newPass = line
		g.emit("\r\nRetype new password: ")
		g.state = "passwd-retype"
	case "passwd-retype":
		if line == g.newPass {
			g.password = line
			g.emit("\r\npasswd: password updated successfully\r\n")
		}
		g.emit("root@" + g.hostname + ":~# ")
		g.state = "shell"
	case "shell":
		g.emit(line + "\r\n")
		if line == "passwd" {
			g.emit("New password: ")
			g.state = "passwd-new"
			return
		}
		if line == "exit" {
			if g.ignoreLogout {
				g.emit("root@" + g.hostname + ":~# ")
				return
			}
			g.emit("logout\r\n" + g.prompt())
			g.state = "login"
			return
		}
		m := commandLine.FindStringSubmatch(line)
		if m == nil {
			g.emit("root@" + g.hostname + ":~# ")
			return
		}
		output, rc := "", "0"
		switch {
		case strings.HasPrefix(m[1], `ogcli update system/hostname hostname=\"`):
			if g.hostnameFails {
				output, rc = "Error: invalid hostname\r\n", "1"
			} else {
				g.hostname = strings.TrimSuffix(strings.TrimPrefix(m[1], `ogcli update system/hostname hostname=\"`), `\"`)
			}
		case m[1] == "ogcli get system/hostname":
			switch {
			case g.readbackFails:
				output, rc = "Error: not available\r\n", "1"
			case g.readbackWrong:
				output = "  hostname=\"other\"\r\n"
			default:
				output = "  hostname=\"" + g.hostname + "\"\r\n"
			}
		default:
			rc = "127"
		}
		g.emit(output + "\r\n" + m[2] + "_" + rc + "_END\r\nroot@" + g.hostname + ":~# ")
	}
}

var testTimeouts = Timeouts{Boot: 2 * time.Second, Step: 2 * time.Second, Command: 2 * time.Second}

func runGuest(t *testing.T, g *fakeGuest, plan Plan, progress Progress) (Progress, []Progress, error) {
	t.Helper()
	return runGuestRecording(t, g, plan, progress, nil)
}

// runGuestRecording is runGuest whose records fail with fail.
func runGuestRecording(t *testing.T, g *fakeGuest, plan Plan, progress Progress, fail error) (Progress, []Progress, error) {
	t.Helper()
	var records []Progress
	record := func(p Progress) error {
		if fail != nil {
			return fail
		}
		records = append(records, p)
		progress = p
		return nil
	}
	err := Run(g, plan, progress, testTimeouts, record, func(string, ...any) {})
	return progress, records, err
}

var plan = Plan{RootPassword: "Opengear1", Hostname: "og1"}

func TestFirstBoot(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	got, records, err := runGuest(t, g, plan, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	want := Progress{RootPassword: "Opengear1", Hostname: "og1", Complete: true}
	if got != want {
		t.Fatalf("progress %+v, want %+v", got, want)
	}
	// The pending password is recorded before the change, then each step
	// as it completes.
	if len(records) != 4 || records[0] != (Progress{PendingRootPassword: "Opengear1"}) ||
		records[1] != (Progress{RootPassword: "Opengear1"}) {
		t.Fatalf("records %+v", records)
	}
	if g.password != "Opengear1" || g.hostname != "og1" || g.state != "login" {
		t.Fatalf("guest left with password %q, hostname %q, state %s", g.password, g.hostname, g.state)
	}
}

func TestResumesWhenThePasswordWasChangedButNotRecorded(t *testing.T) {
	g := newGuest("Opengear1", false)
	got, _, err := runGuest(t, g, plan, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	if !got.Complete || got.RootPassword != "Opengear1" || g.logins != 1 {
		t.Fatalf("progress %+v after %d logins", got, g.logins)
	}
}

func TestResumesFromRecordedProgress(t *testing.T) {
	g := newGuest("Opengear1", false)
	got, records, err := runGuest(t, g, Plan{RootPassword: "Changed99", Hostname: "og1"}, Progress{RootPassword: "Opengear1"})
	if err != nil {
		t.Fatal(err)
	}
	// The recorded password is used, not a changed request.
	if !got.Complete || g.password != "Opengear1" || len(records) != 2 {
		t.Fatalf("progress %+v, records %+v", got, records)
	}
}

func TestGettyRestart(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.gettyRestarts = 1
	if _, _, err := runGuest(t, g, plan, Progress{}); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedPasswordReturnsToLogin(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	got, _, err := runGuest(t, g, Plan{RootPassword: "short", Hostname: "og1"}, Progress{})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || !strings.Contains(err.Error(), "too short") {
		t.Fatalf("got %v, want a rejection", err)
	}
	var open *ShellOpenError
	if errors.As(err, &open) || g.state != "login" || got.RootPassword != "" {
		t.Fatalf("got %v; guest state %s; progress %+v", err, g.state, got)
	}
}

func TestFailedStepLogsOut(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.hostnameFails = true
	got, _, err := runGuest(t, g, plan, Progress{})
	var open *ShellOpenError
	if err == nil || errors.As(err, &open) || !strings.Contains(err.Error(), "invalid hostname") {
		t.Fatalf("got %v", err)
	}
	if g.state != "login" || got.Complete || got.RootPassword != "Opengear1" {
		t.Fatalf("guest state %s, progress %+v", g.state, got)
	}
}

func TestUnconfirmedLogoutKeepsTheConsole(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.ignoreLogout = true
	got, _, err := runGuest(t, g, plan, Progress{})
	var open *ShellOpenError
	if !errors.As(err, &open) || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestWaitsForTheLoginPrompt(t *testing.T) {
	g := &fakeGuest{out: make(chan []byte, 16)}
	_, _, err := runGuest(t, g, plan, Progress{})
	if err == nil || !strings.Contains(err.Error(), "login prompt") {
		t.Fatalf("got %v", err)
	}
}

func TestCompleteDoesNothing(t *testing.T) {
	g := &fakeGuest{out: make(chan []byte, 16)}
	if _, _, err := runGuest(t, g, plan, Progress{Complete: true}); err != nil {
		t.Fatal(err)
	}
}

func TestFailedRecordLogsOut(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	_, _, err := runGuestRecording(t, g, plan, Progress{}, errors.New("disk full"))
	var open *ShellOpenError
	if err == nil || errors.As(err, &open) || g.state != "login" {
		t.Fatalf("got %v; guest state %s", err, g.state)
	}
}

func TestGettyRestartDuringLogin(t *testing.T) {
	g := newGuest("Opengear1", false)
	g.restartsAfterPassword = 1
	got, _, err := runGuest(t, g, plan, Progress{RootPassword: "Opengear1"})
	if err != nil || !got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestHostnameEndingInLast(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	got, _, err := runGuest(t, g, Plan{RootPassword: "Opengear1", Hostname: "blast"}, Progress{})
	if err != nil || !got.Complete || g.hostname != "blast" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestPasswdWithoutForcedChange(t *testing.T) {
	g := newGuest(FactoryPassword, false)
	got, _, err := runGuest(t, g, plan, Progress{})
	if err != nil || !got.Complete || g.password != "Opengear1" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	g = newGuest(FactoryPassword, false)
	_, _, err = runGuest(t, g, Plan{RootPassword: "short", Hostname: "og1"}, Progress{})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || g.state != "login" {
		t.Fatalf("got %v; guest state %s", err, g.state)
	}
}

func TestGettyRestartTakingThePassword(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.restartsTakingPassword = 1
	if got, _, err := runGuest(t, g, plan, Progress{}); err != nil || !got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestHostnameLast(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	got, _, err := runGuest(t, g, Plan{RootPassword: "Opengear1", Hostname: "last"}, Progress{})
	if err != nil || !got.Complete || g.state != "login" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestKernelMessageAfterAPrompt(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.kernelMessages = true
	if got, _, err := runGuest(t, g, plan, Progress{}); err != nil || !got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestResumesWithThePendingPassword(t *testing.T) {
	// An interrupted change took effect; the request has changed since.
	g := newGuest("Opengear1", false)
	got, _, err := runGuest(t, g, Plan{RootPassword: "Changed99", Hostname: "og1"}, Progress{PendingRootPassword: "Opengear1"})
	if err != nil || !got.Complete || got.RootPassword != "Opengear1" || got.PendingRootPassword != "" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestFailedStepWithUnconfirmedLogout(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.hostnameFails, g.ignoreLogout = true, true
	got, _, err := runGuest(t, g, plan, Progress{})
	var open *ShellOpenError
	if !errors.As(err, &open) || !strings.Contains(err.Error(), "invalid hostname") || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

// writes records what a session sends.
type writes struct {
	fakeGuest
	sent []string
}

func (w *writes) Write(data []byte) (int, error) {
	w.sent = append(w.sent, string(data))
	return len(data), nil
}

func TestNudgesOnlyAQuietConsole(t *testing.T) {
	w := &writes{fakeGuest: fakeGuest{out: make(chan []byte, 16)}}
	s := &session{c: w}
	if _, err := s.expect(350*time.Millisecond, 100*time.Millisecond, loginPrompt); err == nil {
		t.Fatal("matched nothing")
	}
	if len(w.sent) == 0 || w.sent[0] != "\r" {
		t.Fatalf("a quiet console was not nudged: %q", w.sent)
	}
	// Steady output suppresses nudges.
	w.sent = nil
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			case w.out <- []byte("boot message\r\n"):
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	_, _ = s.expect(350*time.Millisecond, 100*time.Millisecond, loginPrompt)
	close(stop)
	if len(w.sent) != 0 {
		t.Fatalf("a busy console was nudged: %q", w.sent)
	}
}

// runGuestFailing runs the transaction with record call number fail (1-based)
// failing.
func runGuestFailing(t *testing.T, g *fakeGuest, fail int) (Progress, error) {
	t.Helper()
	var progress Progress
	calls := 0
	record := func(p Progress) error {
		calls++
		if calls == fail {
			return errors.New("disk full")
		}
		progress = p
		return nil
	}
	err := Run(g, plan, Progress{}, testTimeouts, record, func(string, ...any) {})
	return progress, err
}

func TestFailedRecordsAtAShellLogOut(t *testing.T) {
	// Records: 1 pending password, 2 password set, 3 hostname set.
	for _, fail := range []int{2, 3} {
		g := newGuest(FactoryPassword, true)
		got, err := runGuestFailing(t, g, fail)
		var open *ShellOpenError
		if err == nil || !strings.Contains(err.Error(), "disk full") || errors.As(err, &open) || got.Complete || g.state != "login" {
			t.Errorf("record %d: got %v, progress %+v, guest at %s", fail, err, got, g.state)
		}
	}
}

func TestRejectionReason(t *testing.T) {
	if got := rejection("Retype new password: \r\nSorry, passwords do not match.\r\nlogin: ", ""); got != "Sorry, passwords do not match." {
		t.Fatalf("got %q", got)
	}
}

func TestStalledBannerLogsOut(t *testing.T) {
	g := newGuest(plan.RootPassword, false)
	g.stalledBanner = true
	_, _, err := runGuest(t, g, plan, Progress{})
	var open *ShellOpenError
	if err == nil || errors.As(err, &open) || g.state != "login" {
		t.Fatalf("got %v, guest at %s", err, g.state)
	}
}

// silent is a console that never answers.
type silent struct{}

func (silent) Read(timeout time.Duration) ([]byte, error) {
	time.Sleep(timeout)
	return nil, os.ErrDeadlineExceeded
}

func (silent) Write(data []byte) (int, error) { return len(data), nil }

func TestAbandonWithoutAConfirmedLogin(t *testing.T) {
	cause := errors.New("the cause")
	short := Timeouts{Boot: 50 * time.Millisecond, Step: 50 * time.Millisecond, Command: 50 * time.Millisecond}
	g := newGuest(plan.RootPassword, false)
	<-g.out // its login prompt
	g.state, g.ignoreLogout = "shell", true
	g.emit("\r\nroot@om2248-10g:~# ")
	for name, c := range map[string]Console{"a silent console": silent{}, "an ignored logout": g} {
		s := &session{c: c, t: short, logf: func(string, ...any) {}}
		err := s.abandon(cause)
		var open *ShellOpenError
		if !errors.As(err, &open) || !errors.Is(err, cause) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestRunRefusesAnInvalidHostname(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	bad := plan
	bad.Hostname = "node; id; #"
	if _, _, err := runGuest(t, g, bad, Progress{}); err == nil || g.logins != 0 {
		t.Fatalf("got %v after %d logins", err, g.logins)
	}
}

func TestQuietRefusalIsARejection(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	g.quietRefusal = true
	_, _, err := runGuest(t, g, Plan{RootPassword: "short", Hostname: "og1"}, Progress{})
	var rejected *RejectedError
	if !errors.As(err, &rejected) || g.state != "login" {
		t.Fatalf("got %v; guest state %s", err, g.state)
	}
}

func TestHostnameReadback(t *testing.T) {
	for name, set := range map[string]func(*fakeGuest){
		"failing": func(g *fakeGuest) { g.readbackFails = true },
		"wrong":   func(g *fakeGuest) { g.readbackWrong = true },
	} {
		g := newGuest(FactoryPassword, true)
		set(g)
		got, _, err := runGuest(t, g, plan, Progress{})
		if err == nil || got.Complete || got.Hostname != "" || g.state != "login" {
			t.Errorf("%s readback: got %v, progress %+v, guest at %s", name, err, got, g.state)
		}
	}
}

func TestRunRefusesUntypeablePasswords(t *testing.T) {
	for name, c := range map[string]struct {
		plan     Plan
		progress Progress
	}{
		"requested": {Plan{RootPassword: "a\rb", Hostname: "og1"}, Progress{}},
		"pending":   {plan, Progress{PendingRootPassword: "a\nexit"}},
		"recorded":  {plan, Progress{RootPassword: "\xff\xfe"}},
	} {
		err := Run(noIO{t}, c.plan, c.progress, testTimeouts, func(Progress) error { return nil }, func(string, ...any) {})
		if err == nil || !strings.Contains(err.Error(), "control character or invalid UTF-8") {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

// noIO is a console the test must not use.
type noIO struct{ t *testing.T }

func (c noIO) Read(time.Duration) ([]byte, error) {
	c.t.Error("read the console")
	return nil, errors.New("no console")
}

func (c noIO) Write([]byte) (int, error) {
	c.t.Error("wrote to the console")
	return 0, errors.New("no console")
}
