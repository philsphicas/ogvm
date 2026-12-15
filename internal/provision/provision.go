// Package provision runs first-boot provisioning: one console transaction
// that logs in as root, does the firmware's forced password change, sets the
// hostname and logs out again, confirming the logout.
package provision

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/philsphicas/ogvm/internal/config"
)

// FactoryPassword is root's password in the factory state, which the
// firmware makes the user change at the first login.
const FactoryPassword = "default"

// Console is exclusive use of the VM's console.
type Console interface {
	// Read returns console output, waiting at most timeout; it returns
	// os.ErrDeadlineExceeded if there is none.
	Read(timeout time.Duration) ([]byte, error)
	Write(data []byte) (int, error)
}

// Progress is what provisioning has done, as recorded in vm.json.
type Progress struct {
	// PendingRootPassword is the password being set, recorded just before
	// the change can take effect, so an interrupted change can resume with
	// it even if the request has changed meanwhile.
	PendingRootPassword string
	// RootPassword is the password set, once the password step is done.
	RootPassword string
	// Hostname is the hostname set, once the hostname step is done.
	Hostname string
	// Complete: every step is done and the console was logged out.
	Complete bool
}

// Plan is what to provision.
type Plan struct {
	RootPassword string
	Hostname     string
}

// Timeouts bound each wait.
type Timeouts struct {
	// Boot bounds the wait for the first login prompt.
	Boot time.Duration
	// Step bounds the wait for each prompt after that.
	Step time.Duration
	// Command bounds each shell command.
	Command time.Duration
}

// DefaultTimeouts suit a KVM guest.
var DefaultTimeouts = Timeouts{Boot: 15 * time.Minute, Step: 45 * time.Second, Command: 2 * time.Minute}

// EmulatedTimeouts suit an emulated (TCG) guest, which boots and runs
// commands many times slower.
var EmulatedTimeouts = Timeouts{Boot: 45 * time.Minute, Step: 3 * time.Minute, Command: 10 * time.Minute}

// ShellOpenError means provisioning failed while logged in and could not
// confirm the logout: the console may still hold a root shell, so it must
// not be handed to a client.
type ShellOpenError struct{ Err error }

func (e *ShellOpenError) Error() string {
	return e.Err.Error() + "; the console may still hold a root shell"
}

func (e *ShellOpenError) Unwrap() error { return e.Err }

// RejectedError means the firmware refused the new password.
type RejectedError struct{ Reason string }

func (e *RejectedError) Error() string {
	if e.Reason == "" {
		return "the firmware rejected the new root password"
	}
	return "the firmware rejected the new root password: " + e.Reason
}

var (
	loginPrompt     = regexp.MustCompile(`login: *$`)
	lastLoginBanner = regexp.MustCompile(`(?i)(^|[\r\n])last login: *$`)
	passwordPrompt  = regexp.MustCompile(`(?i)password: *$`)
	currentPrompt   = regexp.MustCompile(`(?i)current password: *$`)
	newPrompt       = regexp.MustCompile(`(?i)new password: *$`)
	retypePrompt    = regexp.MustCompile(`(?i)retype new password: *$`)
	shellPrompt     = regexp.MustCompile(`root@[^\r\n]*# *$`)
	loginIncorrect  = regexp.MustCompile(`(?i)login incorrect`)
	kernelMessage   = regexp.MustCompile(`(\[ *[0-9]+\.[0-9]+\] [^\r\n]*|\*\* [^\r\n*]+ \*\*)\r?\n`)
	changeRefused   = regexp.MustCompile(`(?i)bad password|do not match|manipulation error|exhausted maximum`)
)

// session is one provisioning transaction.
type session struct {
	c        Console
	t        Timeouts
	buf      []byte
	last     string
	progress Progress
	record   func(Progress) error
	logf     func(string, ...any)
	// shell is true while the console is at a root shell.
	shell bool
	// afterPassword is true while waiting for the outcome of a login.
	afterPassword bool
}

// Run provisions the guest on c, which must hold the console from before
// the guest starts. It resumes from progress, calling record after each step
// so that an interrupted run resumes where it stopped. It logs in with the
// requested password, else the factory one: the password may already have
// been changed by an interrupted run. If it fails after logging in, it logs
// out; if it cannot confirm that, it returns a ShellOpenError.
func Run(c Console, plan Plan, progress Progress, t Timeouts, record func(Progress) error, logf func(string, ...any)) error {
	s := &session{c: c, t: t, progress: progress, record: record, logf: logf}
	if progress.Complete {
		return nil
	}
	// The hostname goes into a shell command line, and a password must
	// answer one prompt: refuse anything else before touching the console.
	if !config.ValidHostname(plan.Hostname) {
		return fmt.Errorf("invalid hostname %q", plan.Hostname)
	}
	for _, password := range []string{plan.RootPassword, progress.PendingRootPassword, progress.RootPassword} {
		if !utf8.ValidString(password) || strings.ContainsFunc(password, unicode.IsControl) {
			return errors.New("a root password contains a control character or invalid UTF-8")
		}
	}
	if _, err := s.expect(t.Boot, 15*time.Second, loginPrompt); err != nil {
		return fmt.Errorf("waiting for the login prompt: %w", err)
	}
	logf("first boot: logging in on the console")
	err := s.login(plan)
	if err == nil {
		err = s.configure(plan)
	}
	if err == nil {
		if err := s.logout(); err != nil {
			return &ShellOpenError{err}
		}
		s.progress.Complete = true
		return s.record(s.progress)
	}
	// Never leave a root shell behind a failure.
	var open *ShellOpenError
	if s.shell && !errors.As(err, &open) {
		if logoutErr := s.logout(); logoutErr != nil {
			return &ShellOpenError{fmt.Errorf("%w; logging out: %w", err, logoutErr)}
		}
	}
	return err
}

func (s *session) send(text string) error {
	_, err := s.c.Write([]byte(text + "\r"))
	return err
}

// expect waits for output matching one of patterns and returns its index.
// Output up to the end of the match is consumed. With nudge, it sends an
// empty line, to redraw a prompt, after every nudge interval in which the
// console was quiet.
func (s *session) expect(timeout, nudge time.Duration, patterns ...*regexp.Regexp) (int, error) {
	end := time.Now().Add(timeout)
	lastNudge, lastOutput := time.Now(), time.Now()
	for {
		for i, re := range patterns {
			// "Last login: " ends like getty's prompt.
			if re == loginPrompt && s.afterPassword && lastLoginBanner.Match(s.buf) {
				continue
			}
			if loc := re.FindIndex(s.buf); loc != nil {
				s.last = string(s.buf[:loc[1]])
				s.buf = append([]byte(nil), s.buf[loc[1]:]...)
				return i, nil
			}
		}
		if !time.Now().Before(end) {
			return -1, errors.New("timed out")
		}
		data, err := s.c.Read(min(time.Second, time.Until(end)))
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return -1, err
		}
		if len(data) > 0 {
			lastOutput = time.Now()
			// Kernel messages can follow a prompt on the console; they are
			// not the guest's answer.
			s.buf = kernelMessage.ReplaceAll(append(s.buf, data...), nil)
			if len(s.buf) > 16384 {
				s.buf = s.buf[len(s.buf)-16384:]
			}
			continue
		}
		// Only a quiet console is nudged: a nudge right after a prompt
		// would make getty print another.
		if nudge > 0 && time.Since(lastNudge) >= nudge && time.Since(lastOutput) >= nudge {
			lastNudge = time.Now()
			if err := s.send(""); err != nil {
				return -1, err
			}
		}
	}
}

// login logs in as root, doing the forced password change if it is still
// pending, and leaves a root shell.
func (s *session) login(plan Plan) error {
	// The pending password, if a change was interrupted, then the requested
	// one, then the factory one.
	var candidates []string
	for _, p := range []string{s.progress.PendingRootPassword, plan.RootPassword, FactoryPassword} {
		if p != "" && !slices.Contains(candidates, p) {
			candidates = append(candidates, p)
		}
	}
	if s.progress.RootPassword != "" {
		candidates = []string{s.progress.RootPassword}
	}
	atLogin, restarts := true, 0
	for n := 0; n < len(candidates); n++ {
		password := candidates[n]
		if !atLogin {
			if _, err := s.expect(s.t.Step, 0, loginPrompt); err != nil {
				return fmt.Errorf("waiting for the login prompt after a failed login: %w", err)
			}
		}
		if err := s.sendUsername(); err != nil {
			return err
		}
		if err := s.send(password); err != nil {
			// Part of the password may have been sent.
			return s.abandon(err)
		}
		// Only after a password can "Last login:" be a banner rather than
		// a login prompt.
		s.afterPassword = true
		i, err := s.expect(s.t.Step, 0, shellPrompt, currentPrompt, loginIncorrect, loginPrompt, passwordPrompt)
		s.afterPassword = false
		if err != nil {
			// The password was sent: where the console is is unknown.
			return s.abandon(fmt.Errorf("logging in: %w", err))
		}
		if i == 4 {
			// A getty that restarted after asking for the password took it
			// as a user name and asks for that user's password: fail that
			// login, then retry.
			if err := s.send(""); err != nil {
				return s.abandon(err)
			}
			if _, err := s.expect(s.t.Step, 0, loginIncorrect); err != nil {
				return s.abandon(fmt.Errorf("logging in: %w", err))
			}
			i = 2
			if restarts < 2 {
				restarts++
				n--
			}
		}
		switch i {
		case 0:
			s.shell = true
			if s.progress.RootPassword == "" {
				if password == FactoryPassword {
					// No forced change: set the password with passwd.
					return s.passwd(plan.RootPassword)
				}
				s.logf("first boot: the root password was already set")
				s.progress.RootPassword, s.progress.PendingRootPassword = password, ""
				return s.record(s.progress)
			}
			return nil
		case 1:
			if password != FactoryPassword {
				return s.abandon(errors.New("the firmware asked for the current password unexpectedly"))
			}
			return s.forcedChange(plan.RootPassword)
		}
		atLogin = i == 3
		// A login prompt without "Login incorrect" is a getty that
		// restarted during the login: try the same password again.
		if i == 3 && restarts < 2 {
			restarts++
			n--
		}
	}
	if s.progress.RootPassword != "" {
		return errors.New("cannot log in as root with the password provisioning recorded")
	}
	return errors.New("cannot log in as root with the pending, requested or factory password")
}

// sendUsername sends root and waits for the password prompt. The firmware
// restarts the console's getty once, early in the first boot, so a getty
// may print its prompt and then restart; the new one either takes root as
// typeahead and asks for the password, or prompts again.
func (s *session) sendUsername() error {
	for attempt := 0; ; attempt++ {
		if err := s.send("root"); err != nil {
			return err
		}
		i, err := s.expect(s.t.Step, 0, passwordPrompt, loginPrompt)
		if err != nil {
			return fmt.Errorf("waiting for the password prompt: %w", err)
		}
		if i == 0 {
			return nil
		}
		if attempt == 2 {
			return errors.New("the login prompt kept returning")
		}
	}
}

// forcedChange answers the firmware's forced password change, which follows
// the factory login.
func (s *session) forcedChange(password string) error {
	s.logf("first boot: changing the factory root password")
	rules := passwordRules(s.last)
	steps := []struct {
		send   string
		expect *regexp.Regexp
	}{
		{FactoryPassword, newPrompt},
		{password, retypePrompt},
		{password, shellPrompt},
	}
	for n, step := range steps {
		if n == len(steps)-1 {
			// The retyped password makes the change.
			s.progress.PendingRootPassword = password
			if err := s.record(s.progress); err != nil {
				return s.abandon(err)
			}
		}
		if err := s.send(step.send); err != nil {
			return s.abandon(err)
		}
		// After a refused new password, the firmware asks for one again
		// (newPrompt also matches the retype prompt, which comes first).
		i, err := s.expect(s.t.Step, 0, step.expect, loginIncorrect, loginPrompt, newPrompt)
		if err != nil {
			err = fmt.Errorf("changing the password: %w", err)
			if n == len(steps)-1 {
				// The guest may have taken the change.
				return s.abandon(fmt.Errorf("the root password may already be changed: %w", err))
			}
			return s.abandon(err)
		}
		switch {
		case i == 0:
			continue
		case n >= 1 && (i == 3 || changeRefused.MatchString(s.last)):
			// Asked again for a new password, or told why not: refused.
			reason := rejection(s.last, rules)
			if i == 3 {
				return s.abandon(&RejectedError{reason})
			}
			return &RejectedError{reason}
		case i == 3:
			return s.abandon(fmt.Errorf("unexpected prompt for a new password while changing the password"))
		default:
			return errors.New("the guest returned to the login prompt during the password change")
		}
	}
	s.shell = true
	s.progress.RootPassword, s.progress.PendingRootPassword = password, ""
	return s.record(s.progress)
}

// passwd sets root's password with passwd, for a factory login without a
// forced change.
func (s *session) passwd(password string) error {
	s.logf("first boot: setting the root password")
	if err := s.send("passwd"); err != nil {
		return s.abandon(err)
	}
	if _, err := s.expect(s.t.Step, 0, newPrompt); err != nil {
		return s.abandon(fmt.Errorf("passwd: %w", err))
	}
	if err := s.send(password); err != nil {
		return s.abandon(err)
	}
	// A refused password gets the new password prompt again.
	i, err := s.expect(s.t.Step, 0, retypePrompt, newPrompt)
	if err != nil {
		return s.abandon(fmt.Errorf("passwd: %w", err))
	}
	if i == 1 {
		return s.abandon(&RejectedError{rejection(s.last, "")})
	}
	s.progress.PendingRootPassword = password
	if err := s.record(s.progress); err != nil {
		return s.abandon(err)
	}
	if err := s.send(password); err != nil {
		return s.abandon(err)
	}
	if _, err := s.expect(s.t.Step, 0, shellPrompt); err != nil {
		return s.abandon(fmt.Errorf("passwd: %w", err))
	}
	if !strings.Contains(strings.ToLower(s.last), "updated successfully") {
		return s.abandon(&RejectedError{rejection(s.last, "")})
	}
	s.progress.RootPassword, s.progress.PendingRootPassword = password, ""
	return s.record(s.progress)
}

// configure applies the steps that need a root shell.
func (s *session) configure(plan Plan) error {
	if s.progress.Hostname != "" {
		return nil
	}
	s.logf("first boot: setting the hostname to %s", plan.Hostname)
	if _, err := s.command(fmt.Sprintf(`ogcli update system/hostname hostname=\"%s\"`, plan.Hostname)); err != nil {
		return fmt.Errorf("setting the hostname: %w", err)
	}
	out, err := s.command("ogcli get system/hostname")
	if err != nil {
		return fmt.Errorf("reading back the hostname: %w", err)
	}
	if !strings.Contains(out, fmt.Sprintf(`hostname="%s"`, plan.Hostname)) {
		return fmt.Errorf("the hostname did not change: ogcli reports %q", strings.TrimSpace(out))
	}
	s.progress.Hostname = plan.Hostname
	return s.record(s.progress)
}

// command runs a shell command and returns its output; it fails unless the
// command exits 0.
func (s *session) command(command string) (string, error) {
	nonce := make([]byte, 4)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	marker := "OGVM_" + strings.ToUpper(hex.EncodeToString(nonce))
	// The marker and status are printed with printf, so the echoed command
	// line does not match the marker's pattern.
	if err := s.send(fmt.Sprintf(`%s; printf '\n%%s_%%s_END\n' %s "$?"`, command, marker)); err != nil {
		return "", err
	}
	done := regexp.MustCompile(`(?s)\n` + marker + `_([0-9]+)_END\r?\n.*root@[^\r\n]*# *$`)
	if _, err := s.expect(s.t.Command, 0, done); err != nil {
		return "", err
	}
	m := done.FindStringSubmatch(s.last)
	output := s.last[:strings.LastIndex(s.last, "\n"+marker)]
	// Drop the echoed command line.
	if i := strings.Index(output, "\n"); i >= 0 {
		output = output[i+1:]
	} else {
		output = ""
	}
	if m[1] != "0" {
		return output, fmt.Errorf("%q exited with status %s: %s", command, m[1], strings.TrimSpace(output))
	}
	return output, nil
}

// logout exits the root shell and waits for the login prompt: closing the
// console earlier can drop input the guest has not read yet, leaving a root
// shell open.
func (s *session) logout() error {
	// One exit: a second could be taken as a user name by the getty the
	// first one brought back.
	if err := s.send("exit"); err != nil {
		return err
	}
	if _, err := s.expect(s.t.Step, 0, loginPrompt); err != nil {
		return fmt.Errorf("the logout was not confirmed: %w", err)
	}
	s.shell = false
	return nil
}

// abandonSettle is how long abandon reads what the console has already
// printed before it sends anything.
const abandonSettle = 300 * time.Millisecond

// abandon returns the console to the login prompt after cause, a failure
// partway through the password change. It answers the change's prompts with
// empty passwords until login gives up and getty prompts again; a root shell
// is logged out. It returns cause, or a ShellOpenError if the login prompt
// does not return.
func (s *session) abandon(cause error) error {
	// A password may have been sent: a "Last login: " banner may follow.
	s.afterPassword = true
	defer func() { s.afterPassword = false }()
	for attempt := 0; attempt < 6; attempt++ {
		// First, where the console already is: a prompt it has printed,
		// or is printing, must not be answered twice.
		timeout := abandonSettle
		if attempt > 0 {
			if err := s.send(""); err != nil {
				return &ShellOpenError{fmt.Errorf("%w; %w", cause, err)}
			}
			timeout = s.t.Step
		}
		i, err := s.expect(timeout, 0, loginPrompt, newPrompt, passwordPrompt, shellPrompt)
		if err != nil {
			continue
		}
		switch i {
		case 0:
			s.shell = false
			return cause
		case 3:
			// A shell is open: what follows is no banner.
			s.shell, s.afterPassword = true, false
			if err := s.logout(); err != nil {
				return &ShellOpenError{fmt.Errorf("%w; %w", cause, err)}
			}
			return cause
		}
	}
	return &ShellOpenError{fmt.Errorf("%w; the login prompt did not return", cause)}
}

// rejection returns the firmware's reason for refusing a password: its last
// "BAD PASSWORD: ..." line, and the password rules it listed.
func rejection(output, rules string) string {
	// The firmware's last "BAD PASSWORD: ..." line, else its last line
	// saying why it refused the change.
	reason, refused := "", ""
	for _, line := range lines(output) {
		if strings.HasPrefix(strings.ToUpper(line), "BAD PASSWORD") {
			reason = line
		} else if changeRefused.MatchString(line) {
			refused = line
		}
	}
	if reason == "" {
		reason = refused
	}
	if len(reason) > 200 {
		reason = reason[:200]
	}
	if rules != "" {
		reason = strings.TrimSpace(reason + " (the firmware requires: " + rules + ")")
	}
	return strings.ToValidUTF8(reason, "")
}

// passwordRules returns the requirements the firmware lists before asking
// for the current password, as lines "-> Must ...".
func passwordRules(output string) string {
	var rules []string
	for _, line := range lines(output) {
		if rule, ok := strings.CutPrefix(line, "-> "); ok && len(rules) < 16 {
			rules = append(rules, strings.TrimSpace(rule))
		}
	}
	joined := strings.Join(rules, "; ")
	if len(joined) > 400 {
		joined = joined[:400]
	}
	return joined
}

// lines splits console output into its non-empty lines, without control
// characters.
func lines(output string) []string {
	var result []string
	for _, line := range strings.FieldsFunc(output, func(r rune) bool { return r == '\r' || r == '\n' }) {
		line = strings.TrimSpace(strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, line))
		if line != "" {
			result = append(result, line)
		}
	}
	return result
}
