// Package provision runs first-boot provisioning: one console transaction
// that logs in as root, does the firmware's forced password change, gives
// ports their static addresses, sets the hostname, applies a startup config
// and logs out again, confirming the logout.
package provision

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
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
	// Addresses are the static addresses the address step gives, recorded
	// as it starts, so that an interrupted step resumes with them; each
	// records whether it was given.
	Addresses []Address
	// AddressesDone: the address step is done.
	AddressesDone bool
	// Hostname is the hostname set, once the hostname step is done.
	Hostname string
	// StartupConfig is the SHA256 of the startup config being imported,
	// recorded just before its import starts, so that an interrupted import
	// is known about.
	StartupConfig string
	// StartupConfigApplied: its import succeeded.
	StartupConfigApplied bool
	// StartupConfigPartial: its import was interrupted and could not be
	// applied again, so the guest may hold only part of it.
	StartupConfigPartial bool
	// ImportCrashed is the SHA256 of a startup config that ogcli import
	// crashed on once, and RestoreCrashed whether ogcli restore crashed as
	// it undid an interrupted import; each is tried once more, at the next
	// boot.
	ImportCrashed  string
	RestoreCrashed bool
	// CrashedStartupConfig is the SHA256 of a startup config that ogcli
	// import crashed on twice, which is not imported again, and
	// StartupConfigCrash the exception it crashed with.
	CrashedStartupConfig, StartupConfigCrash string
	// IdentityRegenerated: the identity step is done.
	IdentityRegenerated bool
	// Complete: every step is done and the root shell has ended. Run holds
	// the console until getty prompts after that, and returns a
	// ShellOpenError if it does not.
	Complete bool
}

// Plan is what to provision.
type Plan struct {
	RootPassword string
	// FactoryFirst avoids a refused login when the guest is known to be
	// in its factory state. Empty progress alone doesn't establish that.
	FactoryFirst bool
	// Addresses are the static addresses to give ports.
	Addresses []Address
	// FactoryStatic is the port with the factory's static address,
	// FactoryAddress.
	FactoryStatic string
	Hostname      string
	// StartupConfig is a script in the format of ogcli export, which ogcli
	// import applies after every other step; empty for none.
	StartupConfig []byte
	// RegenerateIdentity: a clone of a golden image replaces the identity
	// it shares with the golden image's other clones (see
	// regenerateIdentity), right after the root password step and before
	// the other steps.
	RegenerateIdentity bool
}

// MaxStartupConfig bounds a startup config, which is copied to the guest
// through the console.
const MaxStartupConfig = 1 << 20

// Address is a static IPv4 address for a port, with an optional gateway.
type Address struct {
	Port    string
	Prefix  netip.Prefix
	Gateway netip.Addr
	// Connection is the id of the connection being updated, recorded
	// before it is, so that a resumed step updates the same one however
	// far the update got.
	Connection string
	// Applied: the guest has it.
	Applied bool
}

func (a Address) String() string {
	if a.Gateway.IsValid() {
		return fmt.Sprintf("%s %s via %s", a.Port, a.Prefix, a.Gateway)
	}
	return fmt.Sprintf("%s %s", a.Port, a.Prefix)
}

// FactoryAddress is the factory's static address, on the model's
// FactoryStatic port.
var FactoryAddress = netip.MustParsePrefix("192.168.0.1/24")

// Timeouts bound each wait.
type Timeouts struct {
	// Boot bounds the wait for the first login prompt.
	Boot time.Duration
	// Step bounds the wait for each prompt after that.
	Step time.Duration
	// Command bounds each shell command.
	Command time.Duration
	// Import bounds ogcli import, export and restore of a whole
	// configuration.
	Import time.Duration
}

// DefaultTimeouts suit a KVM guest. The first boot of an OM2248-10G with
// firmware 26.11.1 took 5.5 minutes to the login prompt on an idle host,
// and more than 15 on a busy one.
var DefaultTimeouts = Timeouts{Boot: 45 * time.Minute, Step: 45 * time.Second, Command: 2 * time.Minute, Import: 10 * time.Minute}

// EmulatedTimeouts suit an emulated (TCG) guest, which boots and runs
// commands many times slower: a CM8148-10G restores its whole
// configuration in about 7 minutes.
var EmulatedTimeouts = Timeouts{Boot: 45 * time.Minute, Step: 3 * time.Minute, Command: 10 * time.Minute, Import: 45 * time.Minute}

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
	// A space or a new line comes before getty's login prompt and login's
	// password prompt. That tells them from the root prompt of a host named
	// like edge-login or edge-password, where a read may end.
	loginPrompt = regexp.MustCompile(`\slogin: *$`)
	// login's banner begins like the prompt of a host named last, but with a
	// capital letter.
	lastLoginBanner = regexp.MustCompile(`(^|[\r\n])Last login: *$`)
	passwordPrompt  = regexp.MustCompile(`(?i)(^|\s)password: *$`)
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
	// conns are the guest's network connections, as the last address's
	// read-back listed them.
	conns []connection
	// shell is true while the console is at a root shell.
	shell bool
	// afterPassword is true while waiting for the outcome of a login.
	afterPassword bool
	// answered is true from an answer to sizeQuery to the next line sent.
	answered bool
}

// Run provisions the guest on c, which must hold the console from before
// the guest starts. It resumes from progress, calling record after each step
// so that an interrupted run resumes where it stopped. Recorded passwords
// take precedence over the plan's login order. If it fails after logging
// in, it logs out; if it cannot confirm that, it returns a ShellOpenError.
func Run(c Console, plan Plan, progress Progress, t Timeouts, record func(Progress) error, logf func(string, ...any)) error {
	// The caller's record of the addresses is its own.
	progress.Addresses = slices.Clone(progress.Addresses)
	s := &session{c: c, t: t, progress: progress, record: record, logf: logf}
	if progress.Complete {
		return nil
	}
	// The hostname goes into a shell command line, and a password must
	// answer one prompt: refuse anything else before touching the console.
	if !config.ValidHostname(plan.Hostname) {
		return fmt.Errorf("invalid hostname %q", plan.Hostname)
	}
	for _, a := range append(slices.Clone(plan.Addresses), progress.Addresses...) {
		if !portName.MatchString(a.Port) || !a.Prefix.IsValid() || !a.Prefix.Addr().Is4() || a.Gateway.IsValid() && !a.Gateway.Is4() {
			return fmt.Errorf("invalid address %s", a)
		}
	}
	for _, password := range []string{plan.RootPassword, progress.PendingRootPassword, progress.RootPassword} {
		if !utf8.ValidString(password) || strings.ContainsFunc(password, unicode.IsControl) {
			return errors.New("a root password contains a control character or invalid UTF-8")
		}
	}
	if len(plan.StartupConfig) > MaxStartupConfig {
		return fmt.Errorf("the startup config is %d bytes, more than %d", len(plan.StartupConfig), MaxStartupConfig)
	}
	if _, err := s.expect(t.Boot, 15*time.Second, loginPrompt); err != nil {
		return fmt.Errorf("waiting for the login prompt: %w", err)
	}
	logf("first boot: logging in on the console")
	err := s.login(plan)
	if errors.Is(err, errRootPasswordChanged) {
		// No shell was opened: there is nothing to log out of.
		return s.rootPasswordChanged()
	}
	if err == nil {
		err = s.configure(plan)
	}
	if err == nil {
		return s.complete()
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
	if s.answered {
		// If the answer came too late, this line begins with it.
		text = killLine + text
	}
	_, err := s.c.Write([]byte(text + "\r"))
	if err == nil {
		s.answered = false
	}
	return err
}

// sizeQuery is how the firmware's profile asks the terminal of a serial
// console for its size, before the shell of a login prompts: it sends the
// cursor far off and asks where it is. It waits 3 seconds for an answer.
// usualSize is what the shell assumes without one. An answer that comes too
// late begins the shell's next line, which killLine empties, and what the
// shell echoes of it follows its prompt (answeredPrompt).
var (
	sizeQuery      = regexp.MustCompile(`\x1b\[999;999H\x1b\[6n$`)
	answeredPrompt = regexp.MustCompile(`root@[^\r\n]*# *(?:[^\s#]*R)?$`)
)

const (
	usualSize = "\x1b[24;80R"
	killLine  = "\x15"
)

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

// expectLogin is expect, for what a login comes to. Once the password is
// sent (afterPassword), it answers sizeQuery, if that comes first.
func (s *session) expectLogin(patterns ...*regexp.Regexp) (int, error) {
	if !s.afterPassword {
		return s.expect(s.t.Step, 0, patterns...)
	}
	i, err := s.expect(s.t.Step, 0, append(patterns, sizeQuery)...)
	if err != nil || i < len(patterns) {
		return i, err
	}
	s.answered = true
	if _, err := s.c.Write([]byte(usualSize)); err != nil {
		return -1, err
	}
	if n := slices.Index(patterns, shellPrompt); n >= 0 {
		patterns[n] = answeredPrompt
	}
	return s.expect(s.t.Step, 0, patterns...)
}

// AwaitLoginPrompt waits, for at most timeout, for the console's login
// prompt, without logging in: it sends only empty lines, which redraw the
// prompt when later output has hidden it.
func AwaitLoginPrompt(c Console, timeout time.Duration) error {
	s := &session{c: c}
	if _, err := s.expect(timeout, 15*time.Second, loginPrompt); err != nil {
		return fmt.Errorf("waiting for the login prompt: %w", err)
	}
	return nil
}

// login logs in as root, doing the forced password change if it is still
// pending, and leaves a root shell.
func (s *session) login(plan Plan) error {
	// Avoid a refused login on a new VM. On resume, prefer the pending
	// password, then the requested one, as the change may have taken effect.
	first, second := plan.RootPassword, FactoryPassword
	if plan.FactoryFirst && s.progress.PendingRootPassword == "" {
		first, second = FactoryPassword, plan.RootPassword
	}
	var candidates []string
	for _, p := range []string{s.progress.PendingRootPassword, first, second} {
		if p != "" && !slices.Contains(candidates, p) {
			candidates = append(candidates, p)
		}
	}
	if s.progress.RootPassword != "" {
		candidates = []string{s.progress.RootPassword}
		if s.progress.StartupConfig != "" {
			// A refusal would end provisioning: be sure of it.
			candidates = append(candidates, s.progress.RootPassword)
		}
	}
	atLogin, restarts, refusals := true, 0, 0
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
		i, err := s.expectLogin(shellPrompt, currentPrompt, loginIncorrect, loginPrompt, passwordPrompt)
		s.afterPassword = false
		if err != nil {
			// The password was sent: where the console is is unknown.
			return s.abandon(fmt.Errorf("logging in: %w", err))
		}
		if i == 2 {
			refusals++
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
				return s.save()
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
		if refusals == len(candidates) && s.progress.StartupConfig != "" {
			return errRootPasswordChanged
		}
		return errors.New("cannot log in as root with the password provisioning recorded")
	}
	return errors.New("cannot log in as root with the pending, requested or factory password")
}

// errRootPasswordChanged means the password provisioning set no longer logs
// in after the startup config's import started: the startup config changed
// it.
var errRootPasswordChanged = errors.New("the root password provisioning set no longer works")

// rootPasswordChanged ends provisioning when the startup config has changed
// root's password, so that it cannot log in again. Every other step is
// done, since the startup config's comes last. If the import was
// interrupted, it cannot be undone and applied again: the guest holds part
// of it, at least.
func (s *session) rootPasswordChanged() error {
	if s.progress.StartupConfigApplied {
		s.logf("first boot: the root password provisioning set no longer works: the startup config changed it; "+
			"if the last run stopped before removing it, %s, the configuration from before the startup config, is left: remove it as root", guestSnapshot)
	} else {
		s.logf("warning: first boot: the root password provisioning set no longer works, presumably changed by the interrupted import of the startup config, "+
			"so ogvm cannot log in to undo it and apply it again; the guest keeps whatever that import applied "+
			"(as root, ogcli restore %s restores the configuration from before it)", guestSnapshot)
		s.progress.StartupConfigPartial = true
	}
	s.progress.Complete = true
	return s.save()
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
			if err := s.save(); err != nil {
				return s.abandon(err)
			}
		}
		if err := s.send(step.send); err != nil {
			return s.abandon(err)
		}
		// Once the password is changed, "Last login:" can be a banner.
		s.afterPassword = n == len(steps)-1
		// After a refused new password, the firmware asks for one again
		// (newPrompt also matches the retype prompt, which comes first).
		i, err := s.expectLogin(step.expect, loginIncorrect, loginPrompt, newPrompt)
		s.afterPassword = false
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
	return s.save()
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
	if err := s.save(); err != nil {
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
	return s.save()
}

// configure applies the steps that need a root shell.
func (s *session) configure(plan Plan) error {
	if _, err := s.command(prepareShell); err != nil {
		return fmt.Errorf("preparing the root shell: %w", err)
	}
	if plan.RegenerateIdentity && !s.progress.IdentityRegenerated {
		if err := s.regenerateIdentity(); err != nil {
			return err
		}
	}
	if !s.progress.AddressesDone {
		if err := s.addresses(plan); err != nil {
			return err
		}
	}
	if s.progress.Hostname == "" {
		if err := s.hostname(plan.Hostname); err != nil {
			return err
		}
	}
	return s.startupConfig(plan.StartupConfig)
}

// prepareShell is the root shell's first command. It gives provisioning's
// work about ten times the default CPU weight until the shell exits: the
// rest of the first boot, such as loading container images and starting
// Salt, keeps all of the guest's CPUs busy. Where it cannot, the work only
// takes longer.
//
// The shell takes the weight back as it exits, even if that is because the
// console hung up, and then says that it ends (sayExit). A shell that has
// something of its own to do as it exits is left to that. It saves no
// history of this.
const prepareShell = `unset HISTFILE; case $(trap) in *EXIT*) ;; *) set --; ` +
	`trap '` + restoreCPU + `; ` + sayExit + `' EXIT; ` + raiseCPU + `;; esac; :`

// guestCgroups is where the guest mounts its cgroups.
const guestCgroups = "/sys/fs/cgroup"

// raiseCPU raises the CPU weight of the units that do provisioning's work:
// the slice of the serial gettys, which holds the root shell and what it
// runs, and the firmware's configuration server, which runs the
// configurators for ogcli. It writes only to the running cgroups, to
// version 1's cpu.shares or version 2's cpu.weight, and only where the
// weight is the default. The files it writes to become the shell's
// arguments. (systemd's name for the slice is
// system-serial\x2dgetty.slice.)
const raiseCPU = `for u in system-serial*getty.slice ogconfig-srv.service; do ` +
	`for f in ` + guestCgroups + `/cpu/system.slice/$u/cpu.shares ` + guestCgroups + `/system.slice/$u/cpu.weight; do ` +
	`read -r w <"$f" && case ${f##*.}$w in ` +
	`shares1024) set -- "$@" "$f"; echo 10001 >"$f";; weight100) set -- "$@" "$f"; echo 1001 >"$f";; esac; ` +
	`done; done 2>/dev/null`

// restoreCPU gives the files that raiseCPU wrote to the default weight
// again, unless they no longer hold its odd value, as those of a unit
// restarted since. A reboot undoes raiseCPU too.
const restoreCPU = `for f in "$@"; do read -r w <"$f" && case ${f##*.}$w in ` +
	`shares10001) echo 1024 >"$f";; weight1001) echo 100 >"$f";; esac; done 2>/dev/null`

// sayExit prints the marker that complete gives the shell with its exit, if
// it did. The shell runs this only once it can no longer stay, as it can
// after printing "logout".
const sayExit = `[ -z "$ogvm" ] || printf "\n%s_EXIT\n" "$ogvm"`

// regenerateIdentity has the firmware make a new SSH certificate authority
// and SSH host keys signed by it, a new self-signed HTTPS certificate and a
// new machine ID, the way its first boot made those of the golden image,
// and has the web server use the new certificate (sshd reads its host keys
// for each connection). Running it again, after an interruption, makes
// them anew.
func (s *session) regenerateIdentity() error {
	s.logf("first boot: making the clone's own SSH keys, HTTPS certificate and machine ID")
	if _, err := s.commandWithin(s.t.Import, regenerateIdentityCommand); err != nil {
		return fmt.Errorf("making the clone's own SSH keys, HTTPS certificate and machine ID: %w", err)
	}
	s.progress.IdentityRegenerated = true
	return s.save()
}

// regenerateIdentityCommand is the command regenerateIdentity runs: the
// firmware's own first-boot scripts, after removing what they would keep.
const regenerateIdentityCommand = "rm -f /etc/ssh/ssh_ca /etc/ssh/ssh_ca.pub /etc/ssh/ssh_host_*" +
	" && /etc/scripts/initialboot/initialboot-post-config-overlay.75.mk_ssh_files" +
	" && /usr/libexec/openssh/sshd_check_keys" +
	" && rm -f /etc/config/cert/default.*" +
	" && /etc/scripts/initialboot/initialboot-post-config-overlay.71.mk_ssl_certs" +
	" && systemctl reload-or-restart nginx" +
	" && rm -f /etc/machine-id && systemd-machine-id-setup" +
	" && sync"

// hostname sets the hostname, and checks it.
func (s *session) hostname(hostname string) error {
	s.logf("first boot: setting the hostname to %s", hostname)
	set := fmt.Sprintf(`hostname="%s"`, hostname)
	out, err := s.command(fmt.Sprintf(`ogcli update system/hostname hostname=\"%s\"`, hostname))
	if err != nil {
		return fmt.Errorf("setting the hostname: %w", err)
	}
	// ogcli update prints what it leaves, as ogcli get would. Unless that is
	// the hostname set, ogcli get decides.
	if !slices.Contains(lines(out), set) {
		if out, err = s.command("ogcli get system/hostname"); err != nil {
			return fmt.Errorf("reading back the hostname: %w", err)
		}
		if !strings.Contains(out, set) {
			return fmt.Errorf("the hostname did not change: ogcli reports %q", strings.TrimSpace(out))
		}
	}
	s.progress.Hostname = hostname
	return s.save()
}

// guestDir is the directory, root's alone and made afresh, on the guest's
// tmpfs, for the startup config's copy (guestStartupConfig) and ogcli's
// output (guestOutput).
const (
	guestDir           = "/tmp/ogvm-startup"
	guestStartupConfig = guestDir + "/config"
	guestOutput        = guestDir + "/output"
)

// freshGuestDir makes guestDir afresh; mkdir fails rather than use one
// someone else made meanwhile.
const freshGuestDir = "rm -rf " + guestDir + " && mkdir -m 0700 " + guestDir

// uploadChunk is how many base64 characters each command line copies.
const uploadChunk = 1024

// guestSnapshot is where the guest's configuration from before the
// startup config's import is kept, as ogcli export writes it, on the
// guest's persistent /etc, until the import's outcome is recorded.
const guestSnapshot = "/etc/ogvm-before-startup-config"

// ConfigRefusedError means ogcli import refused the startup config, or
// (Crashed) crashed on it twice. The firmware rolls a refused import back;
// ogvm undoes a crashed one.
type ConfigRefusedError struct {
	Reason  string
	Crashed bool
}

func (e *ConfigRefusedError) Error() string {
	if e.Crashed {
		return "the firmware's ogcli import crashed on the startup config, twice: " + e.Reason
	}
	return "the firmware refused the startup config: " + e.Reason
}

// traceback starts a Python traceback. bounded prints a line with
// tracebackMarker for output with one, which its middle may otherwise
// lose: "[MARKER: EXCEPTION]", with the last traceback's exception, from
// all of the output. It comes last, where a console's buffer keeps it.
const (
	traceback       = "Traceback (most recent call last)"
	tracebackMarker = "[ogvm: the output has a Python traceback"
)

// crashed reports whether a command that exited with status, printing
// output, crashed: it printed a Python traceback, or died of SIGSEGV,
// SIGABRT or SIGBUS. (SIGKILL, as of the OOM killer, is an interruption.)
func crashed(status, output string) bool {
	if status == "137" {
		// Killed, as by the OOM killer, perhaps after a traceback it
		// caught and logged: an interruption.
		return false
	}
	return strings.Contains(output, tracebackMarker) || strings.Contains(output, traceback) ||
		status == "139" || status == "134" || status == "135"
}

// exception is the line of a crash's output that names its exception, in
// at most 200 bytes: as bounded's marker gives it, or else the first
// unindented line after the last traceback's start (output flushed later
// may follow it), or else the output's last line.
func exception(output string) string {
	marker := func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), tracebackMarker) }
	line := ""
	for _, l := range lines(output) {
		if marker(l) {
			// Empty if the traceback stopped before its exception.
			line = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(l, tracebackMarker), ":"), "]"))
			break
		}
	}
	raw := strings.Split(output, "\n")
	for i := len(raw) - 1; i >= 0 && line == ""; i-- {
		if !strings.HasPrefix(raw[i], traceback) {
			continue
		}
		for j := i + 1; j < len(raw); j++ {
			if r := raw[j]; strings.TrimSpace(r) == "[...]" {
				// bounded's cut, and the line it may start in.
				j++
			} else if r != "" && r[0] != ' ' && r[0] != '\t' && !marker(r) && len(lines(r)) == 1 {
				line = lines(r)[0]
				break
			}
		}
		break
	}
	if line == "" {
		all := slices.DeleteFunc(lines(output), marker)
		if len(all) == 0 {
			return "no output"
		}
		line = all[len(all)-1]
	}
	if len(line) > 200 {
		line = strings.ToValidUTF8(line[:200], "") + "..."
	}
	return line
}

// startupConfig applies the startup config with ogcli import, after every
// other step, so that it wins. The firmware commits an import in several
// steps, and its services take some of them up only later, so an
// interrupted import can leave part of it applied, perhaps not yet in
// effect. So the guest's configuration is exported first, to its
// persistent storage; the next boot restores it, which undoes whatever
// part an interrupted import applied, then imports the startup config
// again.
func (s *session) startupConfig(config []byte) error {
	if s.progress.StartupConfigPartial {
		return nil
	}
	if s.progress.StartupConfigApplied {
		// The copies may be left from a run interrupted after recording
		// the import's success.
		return s.removeStartupCopies(true)
	}
	if s.progress.StartupConfig != "" {
		if undone, err := s.undoInterruptedImport(); err != nil || !undone {
			return err
		}
		if len(config) == 0 {
			return s.removeStartupCopies(true)
		}
	}
	if len(config) == 0 {
		// Copies may be left from a run that stopped before recording the
		// import, or after recording it refused.
		return s.removeStartupCopies(true)
	}
	digest := sha256.Sum256(config)
	sum := hex.EncodeToString(digest[:])
	if sum == s.progress.CrashedStartupConfig {
		if err := s.removeStartupCopies(true); err != nil {
			return err
		}
		return &ConfigRefusedError{Reason: s.progress.StartupConfigCrash, Crashed: true}
	}
	s.logf("first boot: applying the startup config (%d bytes, sha256 %s)", len(config), sum)
	if err := s.upload(config, sum); err != nil {
		return fmt.Errorf("copying the startup config to the guest: %w", err)
	}
	if _, err := s.commandWithin(s.t.Import, fmt.Sprintf(`rm -f %[1]s.new && (umask 077 && ogcli --no-color export %[1]s.new) && mv %[1]s.new %[1]s && sync`, guestSnapshot)); err != nil {
		return fmt.Errorf("saving the guest's configuration before the startup config: %w", err)
	}
	s.progress.StartupConfig = sum
	if err := s.save(); err != nil {
		return err
	}
	out, err := s.commandWithin(s.t.Import, bounded("ogcli --no-color import "+guestStartupConfig))
	var exit *exitError
	switch {
	case err == nil:
		// The record of another config that crashed goes once this one
		// is applied.
		s.progress.StartupConfigApplied, s.progress.ImportCrashed = true, ""
		s.progress.CrashedStartupConfig, s.progress.StartupConfigCrash = "", ""
	case errors.As(err, &exit) && crashed(exit.status, out) && s.progress.ImportCrashed != sum:
		// As an interrupted import, the next boot undoes it and tries
		// once more.
		s.progress.ImportCrashed = sum
		if err := s.save(); err != nil {
			return err
		}
		return fmt.Errorf("applying the startup config: the firmware's ogcli import crashed (%s); the next boot undoes what it applied and tries once more", exception(out))
	case errors.As(err, &exit) && crashed(exit.status, out):
		// Twice: on this startup config, which is never imported again.
		// What it applied is undone at the next boot, as for an
		// interrupted import: the firmware refuses a restore until then,
		// for the rollback file the crash left.
		crash := exception(out)
		s.progress.CrashedStartupConfig, s.progress.StartupConfigCrash, s.progress.ImportCrashed = sum, crash, ""
		if err := s.save(); err != nil {
			return err
		}
		return &ConfigRefusedError{Reason: crash, Crashed: true}
	case errors.As(err, &exit) && importRefused(out):
		// Nothing of it is applied; the next boot tries again.
		s.progress.StartupConfig = ""
		if err := s.save(); err != nil {
			return err
		}
		if err := s.removeStartupCopies(true); err != nil {
			return err
		}
		return &ConfigRefusedError{Reason: importErrors(out)}
	case errors.As(err, &exit):
		// Not a refusal the firmware rolled back: as an interrupted
		// import, the next boot undoes it and applies it again.
		return fmt.Errorf("applying the startup config: ogcli import failed: %s", importErrors(out))
	default:
		return fmt.Errorf("applying the startup config: %w", err)
	}
	if err := s.save(); err != nil {
		return err
	}
	return s.removeStartupCopies(true)
}

var (
	// importInvalid is how ogcli import refuses a config before applying
	// any of it.
	importInvalid = regexp.MustCompile(`Error detected during IMPORT operation`)
	// importFailed is how it reports a failure applying one, which it
	// then rolls back (rolledBack).
	importFailed = regexp.MustCompile(`import failed with the following error`)
	rolledBack   = regexp.MustCompile(`rollback successful`)
)

// importRefused reports whether ogcli import's output says it refused the
// config, leaving none of it applied: before applying any, or with a
// rollback that succeeded.
func importRefused(output string) bool {
	return importInvalid.MatchString(output) || importFailed.MatchString(output) && rolledBack.MatchString(output)
}

// undoInterruptedImport restores the guest's configuration from before an
// interrupted import of the startup config, and reports whether it did. If
// it cannot, the guest keeps what that import applied, and the step ends.
func (s *session) undoInterruptedImport() (bool, error) {
	s.logf("first boot: the import of the startup config (sha256 %s) was interrupted; restoring the configuration from before it", s.progress.StartupConfig)
	if _, err := s.command(freshGuestDir); err != nil {
		return false, fmt.Errorf("preparing to restore the configuration from before the interrupted import of the startup config: %w", err)
	}
	out, err := s.commandWithin(s.t.Import, fmt.Sprintf(`if test -s %[1]s; then %[2]s; `+
		`else echo "the configuration from before it was not saved"; false; fi`, guestSnapshot, bounded("ogcli --no-color restore "+guestSnapshot)))
	var exit *exitError
	if err != nil && (!errors.As(err, &exit) || exit.status == notRun) {
		return false, fmt.Errorf("restoring the configuration from before the interrupted import of the startup config: %w", err)
	}
	if err != nil && crashed(exit.status, out) && !s.progress.RestoreCrashed {
		// A crash is not a refusal: the restore can be repeated.
		s.progress.RestoreCrashed = true
		if err := s.save(); err != nil {
			return false, err
		}
		return false, fmt.Errorf("restoring the configuration from before the interrupted import of the startup config: "+
			"the firmware's ogcli restore crashed (%s); the next boot tries once more", exception(out))
	}
	if err != nil {
		reason := importErrors(out)
		if crashed(exit.status, out) {
			reason = "the firmware's ogcli restore crashed twice: " + exception(out)
		}
		s.logf("warning: first boot: cannot restore the configuration from before the interrupted import of the startup config: %s; "+
			"the guest keeps whatever that import applied, perhaps none or part of it", reason)
		s.progress.StartupConfigPartial, s.progress.RestoreCrashed, s.progress.ImportCrashed = true, false, ""
		if err := s.save(); err != nil {
			return false, err
		}
		// What was saved stays, to restore by hand.
		return false, s.removeStartupCopies(false)
	}
	s.progress.StartupConfig, s.progress.RestoreCrashed = "", false
	return true, s.save()
}

// bounded is a shell command that runs command, with its output in
// guestOutput, and prints that output, but only its first 6 KiB and its
// last 2 KiB if it is longer, where ogcli import and restore put what
// importRefused looks for. Its status is command's, or notRun if it could
// not run command, for want of a file for its output.
func bounded(command string) string {
	return fmt.Sprintf(`{ if : > %[2]s; then { %[1]s; } > %[2]s 2>&1; rc=$?; `+
		`if [ "$(wc -c < %[2]s)" -le 8192 ]; then cat %[2]s; `+
		`else head -c 6144 %[2]s; printf '\n[...]\n'; tail -c 2048 %[2]s; fi; `+
		`t=$(grep -n '`+traceback+`' %[2]s | tail -n 1); if [ -n "$t" ]; then t=${t%%%%:*}; `+
		`printf '\n%%s: %%s]\n' '`+tracebackMarker+`' "$(tail -n +$((t + 1)) %[2]s | grep -v '^[[:space:]]' | grep -m 1 . | cut -c 1-200)"; fi; `+
		`(exit $rc); else (exit %[3]s); fi; }`, command, guestOutput, notRun)
}

// notRun is bounded's status when it could not run its command.
const notRun = "125"

// removeStartupCopies removes the startup config's copy from the guest,
// and with saved, the configuration saved before it.
func (s *session) removeStartupCopies(saved bool) error {
	command := "rm -rf " + guestDir
	if saved {
		command = fmt.Sprintf(`%s %[2]s %[2]s.new && sync`, command, guestSnapshot)
	}
	if _, err := s.command(command); err != nil {
		return fmt.Errorf("removing the startup config's copies: %w", err)
	}
	return nil
}

// upload copies data, whose SHA256 is sum, to guestStartupConfig, in
// base64 lines short enough to type, and checks the copy's SHA256.
func (s *session) upload(data []byte, sum string) error {
	path := guestStartupConfig
	// The shell's history, which it saves as it exits, keeps no copy.
	if _, err := s.command(fmt.Sprintf(`unset HISTFILE; %s && : > %s.b64`, freshGuestDir, path)); err != nil {
		return err
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	for line := 1; len(encoded) > 0; line++ {
		n := min(len(encoded), uploadChunk)
		if _, err := s.command(fmt.Sprintf(`printf '%%s\n' %s >> %s.b64`, encoded[:n], path)); err != nil {
			var exit *exitError
			if errors.As(err, &exit) {
				// Not the command, which holds part of the config.
				return fmt.Errorf("writing line %d of the copy exited with status %s: %s", line, exit.status, exit.output)
			}
			return err
		}
		encoded = encoded[n:]
	}
	out, err := s.command(fmt.Sprintf(`base64 -d %[1]s.b64 > %[1]s && rm %[1]s.b64 && sha256sum %[1]s`, path))
	if err != nil {
		return err
	}
	if !strings.Contains(out, sum+" ") {
		return fmt.Errorf("the copy's SHA256 is not %s: sha256sum reports %q", sum, strings.TrimSpace(out))
	}
	return nil
}

// importProgress matches the lines in which ogcli import reports progress
// rather than errors.
var importProgress = regexp.MustCompile(`(?i)^(running (import|restore)|importing data|rolling back config|rollback successful|(version|sku) check passed)`)

// importErrors returns what ogcli import or restore said about refusing a
// config, without its progress lines.
func importErrors(output string) string {
	var said []string
	for _, line := range lines(output) {
		// Its spinner's frames are braille patterns.
		line = strings.TrimLeftFunc(line, func(r rune) bool { return unicode.Is(unicode.Braille, r) || unicode.IsSpace(r) })
		if line != "" && !importProgress.MatchString(line) {
			said = append(said, line)
		}
	}
	reason := strings.Join(said, "; ")
	if len(reason) > 1000 {
		reason = reason[:1000] + "..."
	}
	if reason == "" {
		reason = "ogcli failed without saying why"
	}
	return strings.ToValidUTF8(reason, "")
}

// save records the progress, as a copy.
func (s *session) save() error {
	p := s.progress
	p.Addresses = slices.Clone(p.Addresses)
	return s.record(p)
}

// portName is what a port's name can be.
var portName = regexp.MustCompile(`^net[1-9][0-9]?$`)

// addresses gives each port its static address. On the factory-static port
// it updates the factory's static connection; elsewhere it creates one.
// DHCP, IPv6 and every other connection are left alone, and so are firewall
// zones.
func (s *session) addresses(plan Plan) error {
	if s.progress.Addresses == nil && len(plan.Addresses) > 0 {
		s.progress.Addresses = slices.Clone(plan.Addresses)
		if err := s.save(); err != nil {
			return err
		}
	}
	for i := range s.progress.Addresses {
		a := &s.progress.Addresses[i]
		if a.Applied {
			continue
		}
		s.logf("first boot: giving %s", a)
		if err := s.address(a, plan.FactoryStatic); err != nil {
			return fmt.Errorf("giving %s: %w", a, err)
		}
		a.Applied = true
		if err := s.save(); err != nil {
			return err
		}
	}
	s.progress.AddressesDone = true
	return s.save()
}

// connection is a network connection, as ogcli reports it.
type connection struct {
	id, mode, physif          string
	address, netmask, gateway string
}

// listConns lists the network connections compactly, one line each
// ("C id=... mode=... physif=..." and the static settings), then their
// count ("N 7"), so that a long list cannot be cut short unnoticed. With
// pipefail, it fails if ogcli does.
const listConns = `(set -o pipefail; ogcli get conns | awk -F'"' '` +
	`/^ogcli get conn /{if(n++)print c; c="C"; next} ` +
	`/^  (id|mode|physif|ipv4_static_settings[.](address|netmask|gateway))="[^" ]*"$/{k=$1; sub(/^  /,"",k); sub(/=$/,"",k); c=c" "k"="$2} ` +
	`END{if(n)print c; print "N " n+0}')`

var (
	connLine  = regexp.MustCompile(`^C(?: [a-z0-9_.]+=[^ ]*)*$`)
	countLine = regexp.MustCompile(`^N ([0-9]+)$`)
)

// connections lists the guest's network connections.
func (s *session) connections() ([]connection, error) {
	out, err := s.command(listConns)
	if err != nil {
		return nil, err
	}
	var conns []connection
	count := -1
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if m := countLine.FindStringSubmatch(line); m != nil {
			count, _ = strconv.Atoi(m[1])
			continue
		}
		if !connLine.MatchString(line) {
			continue
		}
		var c connection
		for _, field := range strings.Fields(line)[1:] {
			key, value, _ := strings.Cut(field, "=")
			switch key {
			case "id":
				c.id = value
			case "mode":
				c.mode = value
			case "physif":
				c.physif = value
			case "ipv4_static_settings.address":
				c.address = value
			case "ipv4_static_settings.netmask":
				c.netmask = value
			case "ipv4_static_settings.gateway":
				c.gateway = value
			}
		}
		conns = append(conns, c)
	}
	switch {
	case count < 0:
		return nil, fmt.Errorf("the list of network connections has no count, so it cannot be known whole (%d listed)", len(conns))
	case count != len(conns):
		return nil, fmt.Errorf("the list of network connections was cut short (%d of %d)", len(conns), count)
	case count == 0:
		return nil, errors.New("ogcli lists no network connections")
	}
	return conns, nil
}

// connID is what a connection's id can be: it goes into a command line,
// and vm.json records it.
var connID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// address gives a port a static address, and reads it back.
func (s *session) address(a *Address, factoryStatic string) error {
	// An address's read-back is the list that the next one starts from.
	var err error
	conns := s.conns
	if conns == nil {
		if conns, err = s.connections(); err != nil {
			return err
		}
	}
	addr, mask := a.Prefix.Addr().String(), netmask(a.Prefix.Bits())
	// The connection to update: the one an interrupted step chose, else one
	// with this address already, whatever its netmask (an earlier
	// configuration), else, on the factory-static port, the factory's.
	var target *connection
	for i, c := range conns {
		if a.Connection != "" && c.id == a.Connection && c.physif == a.Port && c.mode == "static" {
			target = &conns[i]
			break
		}
	}
	if a.Connection != "" && target == nil {
		return fmt.Errorf("the connection %s, which an earlier attempt was updating, is gone", a.Connection)
	}
	for i, c := range conns {
		if target == nil && c.physif == a.Port && c.mode == "static" && c.address == addr {
			target = &conns[i]
			break
		}
	}
	if target == nil && a.Port == factoryStatic {
		for i, c := range conns {
			if c.physif == a.Port && c.mode == "static" && c.address == FactoryAddress.Addr().String() && c.netmask == netmask(FactoryAddress.Bits()) {
				target = &conns[i]
				break
			}
		}
	}
	settings := fmt.Sprintf(`ipv4_static_settings.address=\"%s\" ipv4_static_settings.netmask=\"%s\"`, addr, mask)
	gateway := ""
	if a.Gateway.IsValid() {
		gateway = a.Gateway.String()
	}
	if gateway != "" || target != nil && target.gateway != "" {
		settings += fmt.Sprintf(` ipv4_static_settings.gateway=\"%s\"`, gateway)
	}
	if target != nil {
		if !connID.MatchString(target.id) {
			return fmt.Errorf("unexpected connection id %q", target.id)
		}
		if a.Connection != target.id {
			a.Connection = target.id
			if err := s.save(); err != nil {
				return err
			}
		}
		_, err = s.command(fmt.Sprintf(`ogcli update conn %s %s`, target.id, settings))
	} else {
		_, err = s.command(fmt.Sprintf(`ogcli create conn mode=\"static\" physif=\"%s\" %s`, a.Port, settings))
	}
	if err != nil {
		return err
	}
	if conns, err = s.connections(); err != nil {
		return fmt.Errorf("reading it back: %w", err)
	}
	given := false
	for _, c := range conns {
		if c.physif != a.Port || c.mode != "static" {
			continue
		}
		// An update must have taken in the connection updated.
		if c.address == addr && c.netmask == mask && c.gateway == gateway && (target == nil || c.id == target.id) {
			given = true
		} else if a.Port == factoryStatic && a.Prefix != FactoryAddress &&
			c.address == FactoryAddress.Addr().String() && c.netmask == netmask(FactoryAddress.Bits()) {
			// Another static connection there, as a user may have
			// made, leaves the factory's in place.
			return fmt.Errorf("%s still has the factory address %s, in connection %s", a.Port, FactoryAddress, c.id)
		}
	}
	if !given {
		return errors.New("ogcli does not report it after setting it")
	}
	s.conns = conns
	return nil
}

// netmask returns the dotted netmask of a prefix length.
func netmask(bits int) string {
	m := net.CIDRMask(bits, 32)
	return net.IP(m).String()
}

// command runs a shell command and returns its output; it fails unless the
// command exits 0.
func (s *session) command(command string) (string, error) {
	return s.commandWithin(s.t.Command, command)
}

// commandWithin is command, bounded by timeout.
func (s *session) commandWithin(timeout time.Duration, command string) (string, error) {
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
	if _, err := s.expect(timeout, 0, done); err != nil {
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
		return output, &exitError{command: command, status: m[1], output: strings.TrimSpace(output)}
	}
	return output, nil
}

// exitError is a shell command's exit status other than 0.
type exitError struct{ command, status, output string }

func (e *exitError) Error() string {
	return fmt.Sprintf("%q exited with status %s: %s", e.command, e.status, e.output)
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

// complete logs out, and records that provisioning is complete as soon as
// the root shell says that it ends. It returns only once getty prompts,
// seconds later: with jobs queued, as during the first boot, systemd waits
// for 5 seconds before it starts one. It hangs up the console first: only
// then can nothing that the shell started still read what clients type.
func (s *session) complete() error {
	marker := "OGVM_" + rand.Text()[:8]
	if err := s.send("ogvm=" + marker + "; exit"); err != nil {
		return &ShellOpenError{err}
	}
	i, err := s.expect(s.t.Step, 0, loginPrompt, regexp.MustCompile(`\n`+marker+`_EXIT\r?\n`))
	if err != nil {
		return &ShellOpenError{fmt.Errorf("the logout was not confirmed: %w", err)}
	}
	s.shell, s.progress.Complete = false, true
	saveErr := s.save()
	if i == 1 {
		// Nobody can log in meanwhile, so this is getty's prompt even if
		// other output follows it.
		if _, err := s.expect(s.t.Step, 0, regexp.MustCompile(`(^|[\r\n])\S+ login: `)); err != nil {
			return &ShellOpenError{errors.Join(saveErr, fmt.Errorf("the login prompt did not return: %w", err))}
		}
	}
	return saveErr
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
