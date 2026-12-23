package provision

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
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
	// asksSize: a login asks for the terminal's size before its shell
	// prompts. sizeLate: the answer comes too late, and begins the shell's
	// line; sizeEchoed: the shell has echoed it.
	asksSize, sizeLate, sizeEchoed bool
	// quietRefusal: a refused new password only gets the prompt again.
	quietRefusal bool
	// conns are the network connections, in ogcli's order.
	conns []map[string]string
	// connsIgnored: ogcli update and create conn succeed without effect.
	connsIgnored bool
	// createFails: ogcli create conn exits 1.
	createFails bool
	// listFails: ogcli get conns lists two connections, then exits 1.
	listFails bool
	// ignoredFields are fields that ogcli update and create leave as
	// they are.
	ignoredFields []string
	// tmp and etc stand in for the guest's /tmp and /etc, for the startup
	// config's copy and the configuration saved before it.
	tmp, etc string
	// imported are the startup configs ogcli import applied: the guest's
	// configuration, which ogcli export saves as their count.
	imported [][]byte
	// importRefuses: ogcli import refuses the config and rolls back.
	importRefuses bool
	// importHangs: ogcli import never returns, as a guest that stopped;
	// with importApplies, after applying the config.
	importHangs, importApplies bool
	// importSetsPassword: ogcli import changes root's password to it.
	importSetsPassword string
	// restoreFails: ogcli restore fails; restoreHangs: it never returns.
	restoreFails, restoreHangs bool
	// importCrashes and restoreCrashes: ogcli import, after applying the
	// config, and ogcli restore crash that many more times.
	importCrashes, restoreCrashes int
	// importCrashOutput, if set, is what a crashing ogcli import prints.
	importCrashOutput string
	// rollback: a crashed import left its rollback file, for which ogcli
	// restore refuses to run until the guest reboots.
	rollback bool
	// importTries counts the imports run.
	importTries int
	// importKilled: ogcli import dies, after applying the config, without
	// refusing it.
	importKilled bool
	// corruptUpload: the base64 copy loses a character; chunkFails: writing
	// it fails, as on a full /tmp; dirFails: making the directory for it
	// fails.
	corruptUpload, chunkFails, dirFails bool
	// outputFails: ogcli restore cannot run, for want of a file for its
	// output.
	outputFails bool
	// identities counts the clone identities made, the last with the
	// hostname identityHostname; identityFails: making one fails.
	identities       int
	identityHostname string
	identityFails    bool
	// commands are those the root shell ran.
	commands []string
	// hostnameKept: ogcli update leaves the hostname as it is;
	// updateQuiet: it prints nothing.
	hostnameKept, updateQuiet bool
	// gettySilent: getty does not prompt after the root shell has exited.
	gettySilent bool
}

// startupConfigCommand answers the commands that copy, import and undo
// the startup config: those that copy and remove files run in bash, on
// g.tmp and g.etc.
func (g *fakeGuest) startupConfigCommand(command string) (string, string, bool) {
	dir := filepath.Join(g.tmp, filepath.Base(guestDir))
	config := filepath.Join(dir, filepath.Base(guestStartupConfig))
	snapshot := filepath.Join(g.etc, filepath.Base(guestSnapshot))
	switch {
	case !strings.Contains(command, guestDir) && !strings.Contains(command, guestSnapshot):
		return "", "", false
	case g.tmp == "":
		// A guest that knows nothing of startup configs has none to remove.
		return "", "0", true
	case command == bounded("ogcli --no-color import "+guestStartupConfig):
		if g.importRefuses {
			return "VERSION check passed\r\nSKU check passed\r\nrunning import\r\nimport failed with the following error(s):\r\n" +
				"Error(s) detected during MERGE operation on users\r\n* Error: Field 'password' cannot be deobfuscated\r\n" +
				"rolling back config\r\nrollback successful\r\n", "1", true
		}
		data, err := os.ReadFile(config)
		if err != nil {
			return "Error: " + err.Error() + "\r\n", "1", true
		}
		g.importTries++
		if g.importCrashes > 0 {
			g.importCrashes--
			g.imported = append(g.imported, data)
			g.rollback = true
			if g.importCrashOutput != "" {
				return g.importCrashOutput, "1", true
			}
			return crashOutput, "1", true
		}
		if g.importHangs && !g.importApplies {
			return "", "", true
		}
		g.imported = append(g.imported, data)
		if g.importSetsPassword != "" {
			g.password = g.importSetsPassword
		}
		if g.importHangs {
			return "", "", true
		}
		if g.importKilled {
			return "running import\r\nKilled\r\n", "137", true
		}
		return "running import\r\nimport successful\r\n", "0", true
	case strings.Contains(command, "ogcli --no-color export "+guestSnapshot+".new"):
		if err := os.WriteFile(snapshot, []byte(strconv.Itoa(len(g.imported))), 0o600); err != nil {
			return err.Error(), "1", true
		}
		return "", "0", true
	case strings.Contains(command, bounded("ogcli --no-color restore "+guestSnapshot)):
		data, err := os.ReadFile(snapshot)
		if err != nil {
			return "the configuration from before it was not saved\r\n", "1", true
		}
		if g.outputFails {
			return "bash: " + guestOutput + ": No space left on device\r\n", notRun, true
		}
		if g.rollback {
			return "A rollback file '/tmp/rollback.db' was found on the system.\r\n" +
				"This may indicate that a restore or import process is in progress.\r\n", "1", true
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err.Error(), "1", true
		}
		if g.restoreHangs {
			return "", "", true
		}
		if g.restoreFails {
			return "running restore\r\nrestore failed with the following error(s):\r\n* Error: no\r\n", "1", true
		}
		if g.restoreCrashes > 0 {
			g.restoreCrashes--
			return crashOutput, "1", true
		}
		n, _ := strconv.Atoi(string(data))
		g.imported = g.imported[:n]
		return "SKU check passed\r\nrunning restore\r\nrestore successful\r\n", "0", true
	case g.dirFails && strings.HasPrefix(command, freshGuestDir):
		return "mkdir: cannot create directory: No space left on device\r\n", "1", true
	default:
		command = strings.ReplaceAll(strings.ReplaceAll(command, guestDir, dir), guestSnapshot, snapshot)
		if g.chunkFails && strings.HasPrefix(command, "printf") {
			return "bash: write error: No space left on device\r\n", "1", true
		}
		if g.corruptUpload && strings.HasPrefix(command, "printf") {
			// Another base64 character in place of the first.
			i := strings.Index(command, "' ") + 2
			c := byte('A')
			if command[i] == 'A' {
				c = 'B'
			}
			command = command[:i] + string(c) + command[i+1:]
		}
		out, err := exec.Command("bash", "-c", command).CombinedOutput()
		rc := "0"
		if err != nil {
			rc = "1"
		}
		return strings.ReplaceAll(string(out), "\n", "\r\n"), rc, true
	}
}

// factoryConns are the factory's network connections on an OM2248-10G.
func factoryConns() []map[string]string {
	conns := []map[string]string{}
	add := func(physif, mode string, fields ...string) {
		c := map[string]string{"id": fmt.Sprintf("system_net_conns-%d", len(conns)+1), "physif": physif, "mode": mode}
		for i := 0; i < len(fields); i += 2 {
			c[fields[i]] = fields[i+1]
		}
		conns = append(conns, c)
	}
	add("net1", "dhcp")
	add("net1", "ipv6_automatic")
	add("net2", "dhcp")
	add("net2", "ipv6_automatic")
	add("net3", "static", "ipv4_static_settings.address", "192.168.0.1", "ipv4_static_settings.netmask", "255.255.255.0")
	add("net3", "dhcp")
	add("net3", "ipv6_automatic")
	return conns
}

var (
	ogcliSetting = regexp.MustCompile(`([a-z0-9_.]+)=\\"([^"\\]*)\\"`)
	ogcliUpdate  = regexp.MustCompile(`^ogcli update conn ([A-Za-z0-9_-]+) (.*)$`)
)

// ogcliConns answers the ogcli conn commands provisioning uses.
func (g *fakeGuest) ogcliConns(command string) (string, string, bool) {
	settings := func(text string) map[string]string {
		fields := map[string]string{}
		for _, m := range ogcliSetting.FindAllStringSubmatch(text, -1) {
			fields[m[1]] = m[2]
		}
		return fields
	}
	switch {
	case command == listConns:
		// The real pipeline, on what ogcli prints.
		var out strings.Builder
		for i, c := range g.conns {
			fmt.Fprintf(&out, "ogcli get conn \"conn-%d\"\n  description=\"A connection, with spaces\"\n", i+1)
			var keys []string
			for k := range c {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Fprintf(&out, "  %s=\"%s\"\n", k, c[k])
			}
			fmt.Fprintf(&out, "  runtime_status.addresses[0].id=\"%s-address-1\"\n  runtime_status.status=\"running\"\n", c["id"])
		}
		fail := "0"
		if g.listFails {
			fail = "1"
		}
		cmd := exec.Command("bash", "-c", `ogcli() { if [ "$FAIL" = 1 ]; then printf '%s' "$OUT" | head -8; return 1; fi; printf '%s' "$OUT"; }; `+command)
		cmd.Env = append(os.Environ(), "OUT="+out.String(), "FAIL="+fail)
		listed, err := cmd.Output()
		rc := "0"
		if err != nil {
			rc = "1"
		}
		return strings.ReplaceAll(string(listed), "\n", "\r\n"), rc, true
	case ogcliUpdate.MatchString(command):
		m := ogcliUpdate.FindStringSubmatch(command)
		for _, c := range g.conns {
			if c["id"] == m[1] {
				if !g.connsIgnored {
					for k, v := range settings(m[2]) {
						if slices.Contains(g.ignoredFields, k) {
							continue
						}
						if v == "" {
							delete(c, k)
						} else {
							c[k] = v
						}
					}
				}
				return "", "0", true
			}
		}
		return "  Error: no such conn\r\n", "1", true
	case strings.HasPrefix(command, "ogcli create conn "):
		if g.createFails {
			return "  Error: '10.8.0.300' is not a valid network address\r\n", "1", true
		}
		if !g.connsIgnored {
			c := settings(command)
			c["id"] = fmt.Sprintf("system_net_conns-%d", len(g.conns)+1)
			g.conns = append(g.conns, c)
		}
		return "", "0", true
	}
	return "", "", false
}

func newGuest(password string, forced bool) *fakeGuest {
	g := &fakeGuest{out: make(chan []byte, 1024), state: "login", hostname: "om2248-10g",
		password: password, forced: forced, minLength: 8, conns: factoryConns()}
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
		if b == '\x15' {
			g.line = ""
			continue
		}
		if b != '\r' {
			g.line += string([]byte{b})
			// The answer about the terminal's size does not end the line.
			if g.state != "size" || b != 'R' {
				continue
			}
		}
		line := g.line
		g.line = ""
		g.handle(line)
	}
	return len(data), nil
}

var commandLine = regexp.MustCompile(`^(.*); printf '\\n%s_%s_END\\n' (OGVM_[0-9A-F]+) "\$\?"$`)

// exitLine is how the root shell is told to exit, with complete's marker or
// without one.
var exitLine = regexp.MustCompile(`^(?:ogvm=(OGVM_[A-Z2-7]{8}); )?exit$`)

func (g *fakeGuest) prompt() string { return "\r\n" + g.hostname + " login: " }

// openShell ends a login in a root shell, unless it stalls in its banner or
// first asks for the terminal's size.
func (g *fakeGuest) openShell() {
	switch {
	case g.stalledBanner:
		g.emit("\r\nLast login: ")
		g.state = "banner"
	case g.asksSize:
		g.emit("\r\n\x1b7\x1b[r\x1b[999;999H\x1b[6n")
		g.state = "size"
	default:
		g.emit("\r\nroot@" + g.hostname + ":~# ")
		g.state = "shell"
	}
}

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
	case "size":
		if line != usualSize {
			return
		}
		echo := ""
		if g.sizeLate {
			g.line = ";80R"
			if g.sizeEchoed {
				echo = "\a" + g.line
			}
		}
		g.emit("\x1b8root@" + g.hostname + ":~# " + echo)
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
		case line == g.password:
			g.openShell()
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
		g.openShell()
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
		if m := exitLine.FindStringSubmatch(line); m != nil {
			if g.ignoreLogout {
				g.emit("logout\r\nThere are stopped jobs.\r\nroot@" + g.hostname + ":~# ")
				return
			}
			g.emit("logout\r\n")
			if m[1] != "" && slices.Contains(g.commands, prepareShell) {
				g.emit("\r\n" + m[1] + "_EXIT\r\n")
			}
			if !g.gettySilent {
				g.emit(g.prompt())
			}
			g.state = "login"
			return
		}
		m := commandLine.FindStringSubmatch(line)
		if m == nil {
			g.emit("root@" + g.hostname + ":~# ")
			return
		}
		g.commands = append(g.commands, m[1])
		output, rc := "", "0"
		if out, code, ok := g.ogcliConns(m[1]); ok {
			g.emit(out + "\r\n" + m[2] + "_" + code + "_END\r\nroot@" + g.hostname + ":~# ")
			return
		}
		if out, code, ok := g.startupConfigCommand(m[1]); ok {
			if code == "" {
				// It never returns: the shell takes no more input.
				g.state = "hung"
				return
			}
			g.emit(out + "\r\n" + m[2] + "_" + code + "_END\r\nroot@" + g.hostname + ":~# ")
			return
		}
		switch {
		case m[1] == prepareShell:
		case strings.HasPrefix(m[1], `ogcli update system/hostname hostname=\"`):
			if g.hostnameFails {
				output, rc = "Error: invalid hostname\r\n", "1"
				break
			}
			if !g.hostnameKept {
				g.hostname = strings.TrimSuffix(strings.TrimPrefix(m[1], `ogcli update system/hostname hostname=\"`), `\"`)
			}
			if !g.updateQuiet {
				output = "ogcli get system/hostname\r\n  hostname=\"" + g.hostname + "\"\r\n"
			}
		case m[1] == regenerateIdentityCommand:
			if g.identityFails {
				output, rc = "Generating SSH CA key: failed\r\n", "1"
			} else {
				g.identities++
				g.identityHostname = g.hostname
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

var testTimeouts = Timeouts{Boot: 2 * time.Second, Step: 2 * time.Second, Command: 2 * time.Second, Import: 2 * time.Second}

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
	p := plan
	p.FactoryFirst = true
	got, records, err := runGuest(t, g, p, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	if g.logins != 1 {
		t.Fatalf("fresh VM took %d logins, want 1", g.logins)
	}
	want := Progress{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1", Complete: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("progress %+v, want %+v", got, want)
	}
	// The pending password is recorded before the change, then each step
	// as it completes.
	if len(records) != 5 || !reflect.DeepEqual(records[0], Progress{PendingRootPassword: "Opengear1"}) ||
		!reflect.DeepEqual(records[1], Progress{RootPassword: "Opengear1"}) {
		t.Fatalf("records %+v", records)
	}
	if g.password != "Opengear1" || g.hostname != "og1" || g.state != "login" {
		t.Fatalf("guest left with password %q, hostname %q, state %s", g.password, g.hostname, g.state)
	}
	// The shell was prepared first, and ogcli get did not have to report
	// what ogcli update had.
	if len(g.commands) == 0 || g.commands[0] != prepareShell || slices.Contains(g.commands, "ogcli get system/hostname") {
		t.Fatalf("ran %q", g.commands)
	}
}

func TestFactoryFirstFallsBackToRequestedPassword(t *testing.T) {
	g := newGuest(plan.RootPassword, false)
	p := plan
	p.FactoryFirst = true
	got, _, err := runGuest(t, g, p, Progress{})
	if err != nil || !got.Complete || got.RootPassword != p.RootPassword || g.logins != 2 {
		t.Fatalf("fallback: %v, complete %t after %d logins", err, got.Complete, g.logins)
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
	if !got.Complete || g.password != "Opengear1" || len(records) != 3 {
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

func TestRegeneratesACloneIdentity(t *testing.T) {
	clone := Plan{RootPassword: "Opengear1", Hostname: "og1", RegenerateIdentity: true}
	g := newGuest(FactoryPassword, true)
	got, records, err := runGuest(t, g, clone, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	// First, right after the password change: the firmware's own first
	// boot makes them with the factory hostname too.
	if !got.Complete || !got.IdentityRegenerated || g.identities != 1 || g.identityHostname != "om2248-10g" {
		t.Fatalf("progress %+v after %d identities, the last with hostname %q", got, g.identities, g.identityHostname)
	}
	if !reflect.DeepEqual(records[2], Progress{RootPassword: "Opengear1", IdentityRegenerated: true}) {
		t.Fatalf("records %+v", records)
	}
	// Done once.
	g = newGuest("Opengear1", false)
	if got, _, err := runGuest(t, g, clone, Progress{RootPassword: "Opengear1", IdentityRegenerated: true}); err != nil || !got.Complete || g.identities != 0 {
		t.Fatalf("progress %+v, %v, after %d identities", got, err, g.identities)
	}
	// A failure is not recorded as done, and logs out.
	g = newGuest(FactoryPassword, true)
	g.identityFails = true
	got, _, err = runGuest(t, g, clone, Progress{})
	if err == nil || !strings.Contains(err.Error(), "SSH CA key: failed") || got.IdentityRegenerated || g.state != "login" {
		t.Fatalf("progress %+v, %v, guest state %s", got, err, g.state)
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

// TestCompleteBeforeGettyPrompts: provisioning is complete once its shell
// has ended, but keeps the console until getty prompts, whatever follows.
func TestCompleteBeforeGettyPrompts(t *testing.T) {
	for getty, released := range map[string]bool{"\r\nog1 login: ": true, "\r\nog1 login: \r\nnet1:dhcp  10.0.2.15/24\r\n": true, "": false} {
		g := newGuest(FactoryPassword, true)
		g.gettySilent = true
		var progress Progress
		err := Run(g, plan, Progress{}, testTimeouts, func(p Progress) error {
			if progress = p; p.Complete {
				g.emit(getty)
			}
			return nil
		}, func(string, ...any) {})
		var open *ShellOpenError
		if !progress.Complete || (err == nil) != released || errors.As(err, &open) == released {
			t.Errorf("getty prints %q: got %v, progress %+v", getty, err, progress)
		}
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
	// The prompt of a host named last is not login's "Last login: ".
	for _, hostname := range []string{"om2248-10g", "last"} {
		g := newGuest("Opengear1", false)
		g.hostname, g.restartsAfterPassword = hostname, 1
		got, _, err := runGuest(t, g, plan, Progress{RootPassword: "Opengear1"})
		if err != nil || !got.Complete {
			t.Errorf("%s: got %v, progress %+v", hostname, err, got)
		}
	}
}

func TestHostnameEndingInLast(t *testing.T) {
	g := newGuest(FactoryPassword, true)
	got, _, err := runGuest(t, g, Plan{RootPassword: "Opengear1", Hostname: "blast"}, Progress{})
	if err != nil || !got.Complete || g.hostname != "blast" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

// splitReads is a guest whose console's reads end after each "login:" and
// "password:", as a read can end anywhere.
type splitReads struct {
	*fakeGuest
	rest []byte
}

var promptEnd = regexp.MustCompile(`(?i)(login|password):`)

func (g *splitReads) Read(timeout time.Duration) ([]byte, error) {
	data := g.rest
	g.rest = nil
	if len(data) == 0 {
		var err error
		if data, err = g.fakeGuest.Read(timeout); err != nil {
			return nil, err
		}
	}
	if at := promptEnd.FindIndex(data); at != nil {
		data, g.rest = data[:at[1]], data[at[1]:]
	}
	return data, nil
}

// TestHostnameEndingLikeAPrompt: a read that ends within the root prompt of
// a host named so, as at "root@edge-login:", has found no other prompt. It
// must not end a login with the root shell open, nor confirm a logout whose
// exit was lost.
func TestHostnameEndingLikeAPrompt(t *testing.T) {
	for _, tc := range []struct {
		hostname string
		exitLost bool
	}{{"edge-login", false}, {"edge-login", true}, {"edge-password", false}} {
		g := newGuest("Opengear1", false)
		g.hostname, g.ignoreLogout = tc.hostname, tc.exitLost
		progress := Progress{RootPassword: "Opengear1", AddressesDone: true, Hostname: tc.hostname}
		err := Run(&splitReads{fakeGuest: g}, Plan{RootPassword: "Opengear1", Hostname: tc.hostname}, progress, testTimeouts,
			func(p Progress) error { progress = p; return nil }, func(string, ...any) {})
		var open *ShellOpenError
		if progress.Complete == tc.exitLost || errors.As(err, &open) != tc.exitLost {
			t.Errorf("%+v: got %v, progress %+v, guest at %s", tc, err, progress, g.state)
		}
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
	if g.logins != 1 {
		t.Fatalf("resuming a pending change took %d logins, want 1", g.logins)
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
	// Records: 1 pending password, 2 password set, 3 addresses done,
	// 4 hostname set, 5 complete.
	for _, fail := range []int{2, 3, 5} {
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
	// After a login, and after the forced password change in one.
	for _, g := range []*fakeGuest{newGuest(plan.RootPassword, false), newGuest(FactoryPassword, true)} {
		g.stalledBanner = true
		_, _, err := runGuest(t, g, plan, Progress{})
		var open *ShellOpenError
		if err == nil || errors.As(err, &open) || g.state != "login" {
			t.Errorf("got %v, guest at %s", err, g.state)
		}
	}
}

func TestLoginAnswersTheSizeQuery(t *testing.T) {
	for name, set := range map[string]func(*fakeGuest){
		"in time":          func(*fakeGuest) {},
		"late":             func(g *fakeGuest) { g.sizeLate = true },
		"late, and echoed": func(g *fakeGuest) { g.sizeLate, g.sizeEchoed = true, true },
	} {
		// After a login, and after the forced password change in one.
		for _, g := range []*fakeGuest{newGuest(plan.RootPassword, false), newGuest(FactoryPassword, true)} {
			g.asksSize = true
			set(g)
			if got, _, err := runGuest(t, g, plan, Progress{}); err != nil || !got.Complete {
				t.Errorf("%s: got %v, progress %+v", name, err, got)
			}
		}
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
		"failing": func(g *fakeGuest) { g.updateQuiet, g.readbackFails = true, true },
		"wrong":   func(g *fakeGuest) { g.updateQuiet, g.readbackWrong = true, true },
		"kept":    func(g *fakeGuest) { g.hostnameKept = true },
	} {
		g := newGuest(FactoryPassword, true)
		set(g)
		got, _, err := runGuest(t, g, plan, Progress{})
		if err == nil || got.Complete || got.Hostname != "" || g.state != "login" {
			t.Errorf("%s readback: got %v, progress %+v, guest at %s", name, err, got, g.state)
		}
	}
	// ogcli get decides where ogcli update prints nothing.
	g := newGuest(FactoryPassword, true)
	g.updateQuiet = true
	got, _, err := runGuest(t, g, plan, Progress{})
	if err != nil || !got.Complete || !slices.Contains(g.commands, "ogcli get system/hostname") {
		t.Fatalf("got %v, progress %+v after %q", err, got, g.commands)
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

var addressPlan = Plan{RootPassword: "Opengear1", Hostname: "og1", FactoryStatic: "net3", Addresses: []Address{
	{Port: "net1", Prefix: netip.MustParsePrefix("172.16.0.5/24")},
	{Port: "net3", Prefix: netip.MustParsePrefix("10.0.1.2/30"), Gateway: netip.MustParseAddr("10.0.1.1")},
}}

// static returns the guest's static connections on port.
func (g *fakeGuest) static(port string) []map[string]string {
	var conns []map[string]string
	for _, c := range g.conns {
		if c["physif"] == port && c["mode"] == "static" {
			conns = append(conns, c)
		}
	}
	return conns
}

// needPipeline skips a test whose fake guest runs the guest's shell
// pipelines, without bash or awk.
func needPipeline(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"bash", "awk"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the fake guest needs %s: %v", tool, err)
		}
	}
}

func TestAddresses(t *testing.T) {
	needPipeline(t)
	g := newGuest(FactoryPassword, true)
	got, records, err := runGuest(t, g, addressPlan, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	// The factory's static connection on net3 is updated; net1 gets a new
	// one; DHCP and IPv6 stay.
	net3, net1 := g.static("net3"), g.static("net1")
	if len(net3) != 1 || net3[0]["id"] != "system_net_conns-5" || net3[0]["ipv4_static_settings.address"] != "10.0.1.2" ||
		net3[0]["ipv4_static_settings.netmask"] != "255.255.255.252" || net3[0]["ipv4_static_settings.gateway"] != "10.0.1.1" {
		t.Fatalf("net3 %v", net3)
	}
	if len(net1) != 1 || net1[0]["ipv4_static_settings.address"] != "172.16.0.5" || net1[0]["ipv4_static_settings.netmask"] != "255.255.255.0" ||
		net1[0]["ipv4_static_settings.gateway"] != "" {
		t.Fatalf("net1 %v", net1)
	}
	if len(g.conns) != 8 {
		t.Fatalf("%d connections", len(g.conns))
	}
	if !got.Complete || !got.AddressesDone || len(got.Addresses) != 2 || !got.Addresses[0].Applied || !got.Addresses[1].Applied {
		t.Fatalf("%+v", got)
	}
	// The addresses are recorded before any is given, then each as it is.
	if len(records) < 4 || len(records[2].Addresses) != 2 || records[2].Addresses[0].Applied || !records[3].Addresses[0].Applied ||
		records[3].Addresses[1].Applied {
		t.Fatalf("records %+v", records)
	}
	if g.state != "login" {
		t.Fatal(g.state)
	}
	// Before the first address, and to read each of the two back.
	listed := 0
	for _, command := range g.commands {
		if command == listConns {
			listed++
		}
	}
	if listed != 3 {
		t.Fatalf("listed the connections %d times, want 3", listed)
	}
}

func TestAddressesResume(t *testing.T) {
	needPipeline(t)
	// The step was interrupted after net1's connection was created but
	// before that was recorded: it is not created again.
	g := newGuest("Opengear1", false)
	g.conns = append(g.conns, map[string]string{"id": "system_net_conns-8", "physif": "net1", "mode": "static",
		"ipv4_static_settings.address": "172.16.0.5", "ipv4_static_settings.netmask": "255.255.255.0"})
	recorded := slices.Clone(addressPlan.Addresses)
	// A changed request does not matter: the recorded addresses do.
	changed := addressPlan
	changed.Addresses = []Address{{Port: "net2", Prefix: netip.MustParsePrefix("10.2.2.2/24")}}
	got, _, err := runGuest(t, g, changed, Progress{RootPassword: "Opengear1", Addresses: recorded})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.static("net1")) != 1 || len(g.static("net2")) != 0 || g.static("net3")[0]["ipv4_static_settings.address"] != "10.0.1.2" || !got.Complete {
		t.Fatalf("conns %v, progress %+v", g.conns, got)
	}
	// A connection with the address under another netmask is updated, not
	// duplicated.
	g = newGuest("Opengear1", false)
	g.conns = append(g.conns, map[string]string{"id": "system_net_conns-8", "physif": "net1", "mode": "static",
		"ipv4_static_settings.address": "172.16.0.5", "ipv4_static_settings.netmask": "255.255.0.0"})
	if _, _, err := runGuest(t, g, addressPlan, Progress{RootPassword: "Opengear1"}); err != nil {
		t.Fatal(err)
	}
	if net1 := g.static("net1"); len(net1) != 1 || net1[0]["ipv4_static_settings.netmask"] != "255.255.255.0" {
		t.Fatalf("net1 %v", net1)
	}
	// An address already given is skipped.
	g = newGuest("Opengear1", false)
	recorded = slices.Clone(addressPlan.Addresses)
	recorded[0].Applied = true
	if _, _, err := runGuest(t, g, addressPlan, Progress{RootPassword: "Opengear1", Addresses: recorded}); err != nil {
		t.Fatal(err)
	}
	if len(g.static("net1")) != 0 {
		t.Fatal("an applied address was given again")
	}
}

func TestAddressFailures(t *testing.T) {
	needPipeline(t)
	for name, setup := range map[string]func(*fakeGuest){
		"not read back": func(g *fakeGuest) { g.connsIgnored = true },
		"create fails":  func(g *fakeGuest) { g.createFails = true },
	} {
		g := newGuest("Opengear1", false)
		setup(g)
		got, _, err := runGuest(t, g, addressPlan, Progress{RootPassword: "Opengear1"})
		var open *ShellOpenError
		if err == nil || errors.As(err, &open) || !strings.Contains(err.Error(), "giving net1 172.16.0.5/24") {
			t.Errorf("%s: %v", name, err)
		}
		if got.Complete || got.AddressesDone || got.Hostname != "" || g.state != "login" {
			t.Errorf("%s: progress %+v, guest %s", name, got, g.state)
		}
	}
}

func TestAddressesNeedTheWholeList(t *testing.T) {
	needPipeline(t)
	g := newGuest("Opengear1", false)
	g.listFails = true
	_, _, err := runGuest(t, g, addressPlan, Progress{RootPassword: "Opengear1"})
	if err == nil || !strings.Contains(err.Error(), "exited with status 1") || len(g.static("net1")) != 0 {
		t.Fatalf("%v; net1 %v", err, g.static("net1"))
	}
}

func TestConnectionsCountsTheList(t *testing.T) {
	for out, ok := range map[string]bool{
		"C id=a mode=dhcp physif=net1\r\nN 1\r\n": true,
		"C id=a mode=dhcp physif=net1\r\nN 2\r\n": false, // cut short
		"C id=a mode=dhcp physif=net1\r\n":        false, // no count
		"N 0\r\n":                                 false,
	} {
		g := &listGuest{out: out}
		_, err := (&session{c: g, t: testTimeouts}).connections()
		if (err == nil) != ok {
			t.Errorf("%q: %v", out, err)
		}
	}
}

// listGuest answers every command with out.
type listGuest struct {
	out     string
	pending []byte
}

func (g *listGuest) Read(time.Duration) ([]byte, error) {
	if g.pending == nil {
		return nil, os.ErrDeadlineExceeded
	}
	data := g.pending
	g.pending = nil
	return data, nil
}

func (g *listGuest) Write(data []byte) (int, error) {
	m := commandLine.FindStringSubmatch(strings.TrimSuffix(string(data), "\r"))
	g.pending = []byte(m[1] + "\r\n" + g.out + "\r\n" + m[2] + "_0_END\r\nroot@og1:~# ")
	return len(data), nil
}

func TestAddressReadBack(t *testing.T) {
	needPipeline(t)
	net3 := Plan{RootPassword: "Opengear1", Hostname: "og1", FactoryStatic: "net3", Addresses: []Address{
		{Port: "net3", Prefix: netip.MustParsePrefix("10.0.1.2/30"), Gateway: netip.MustParseAddr("10.0.1.1")}}}
	for name, tc := range map[string]struct {
		setup func(*fakeGuest)
		want  string
	}{
		"netmask unchanged": {func(g *fakeGuest) { g.ignoredFields = []string{"ipv4_static_settings.netmask"} }, "does not report it"},
		"gateway unchanged": {func(g *fakeGuest) { g.ignoredFields = []string{"ipv4_static_settings.gateway"} }, "does not report it"},
		// A connection of the user's with the address leaves the
		// factory's in place.
		"factory address kept": {func(g *fakeGuest) {
			g.conns = append(g.conns, map[string]string{"id": "system_net_conns-8", "physif": "net3", "mode": "static",
				"ipv4_static_settings.address": "10.0.1.2", "ipv4_static_settings.netmask": "255.255.255.0"})
		}, "still has the factory address 192.168.0.1/24"},
		// Another connection with the requested settings does not stand
		// for the one updated.
		"update not taken": {func(g *fakeGuest) {
			g.ignoredFields = []string{"ipv4_static_settings.netmask"}
			g.conns[4]["ipv4_static_settings.address"] = "10.0.1.2"
			g.conns = append(g.conns, map[string]string{"id": "system_net_conns-8", "physif": "net3", "mode": "static",
				"ipv4_static_settings.address": "10.0.1.2", "ipv4_static_settings.netmask": "255.255.255.252",
				"ipv4_static_settings.gateway": "10.0.1.1"})
		}, "does not report it"},
	} {
		g := newGuest("Opengear1", false)
		tc.setup(g)
		got, _, err := runGuest(t, g, net3, Progress{RootPassword: "Opengear1"})
		if err == nil || !strings.Contains(err.Error(), tc.want) || got.AddressesDone || got.Complete {
			t.Errorf("%s: %v, %+v", name, err, got)
		}
	}
}

func TestAddressClearsAGateway(t *testing.T) {
	needPipeline(t)
	g := newGuest("Opengear1", false)
	g.conns = append(g.conns, map[string]string{"id": "system_net_conns-8", "physif": "net1", "mode": "static",
		"ipv4_static_settings.address": "172.16.0.5", "ipv4_static_settings.netmask": "255.255.255.0",
		"ipv4_static_settings.gateway": "172.16.0.1"})
	plan := Plan{RootPassword: "Opengear1", Hostname: "og1", FactoryStatic: "net3",
		Addresses: []Address{{Port: "net1", Prefix: netip.MustParsePrefix("172.16.0.5/24")}}}
	got, _, err := runGuest(t, g, plan, Progress{RootPassword: "Opengear1"})
	if err != nil || !got.Complete {
		t.Fatal(err, got)
	}
	if net1 := g.static("net1"); len(net1) != 1 || net1[0]["ipv4_static_settings.gateway"] != "" {
		t.Fatalf("net1 %v", net1)
	}
}

func TestAddressResumesWithTheConnectionChosen(t *testing.T) {
	needPipeline(t)
	net3 := Plan{RootPassword: "Opengear1", Hostname: "og1", FactoryStatic: "net3", Addresses: []Address{
		{Port: "net3", Prefix: netip.MustParsePrefix("10.0.1.2/30"), Gateway: netip.MustParseAddr("10.0.1.1")}}}
	// An update that took the netmask, not the address: the factory's
	// connection is no longer recognizable but by its id.
	g := newGuest("Opengear1", false)
	g.conns[4]["ipv4_static_settings.netmask"] = "255.255.255.252"
	recorded := slices.Clone(net3.Addresses)
	recorded[0].Connection = "system_net_conns-5"
	got, _, err := runGuest(t, g, net3, Progress{RootPassword: "Opengear1", Addresses: recorded})
	if err != nil || !got.Complete {
		t.Fatal(err, got)
	}
	if static := g.static("net3"); len(static) != 1 || static[0]["id"] != "system_net_conns-5" || static[0]["ipv4_static_settings.address"] != "10.0.1.2" {
		t.Fatalf("net3 %v", static)
	}
	// The connection chosen is recorded before it is updated.
	g = newGuest("Opengear1", false)
	_, records, err := runGuest(t, g, net3, Progress{RootPassword: "Opengear1"})
	if err != nil || len(records) < 2 || records[1].Addresses[0].Connection != "system_net_conns-5" || records[1].Addresses[0].Applied {
		t.Fatalf("%v: %+v", err, records)
	}
	// Gone, it is not replaced by another.
	g = newGuest("Opengear1", false)
	recorded[0].Connection = "system_net_conns-99"
	if _, _, err := runGuest(t, g, net3, Progress{RootPassword: "Opengear1", Addresses: recorded}); err == nil || len(g.static("net3")) != 1 {
		t.Fatal(err, g.static("net3"))
	}
}

func TestRefusesInvalidAddressesBeforeConsole(t *testing.T) {
	v4 := netip.MustParseAddr("10.0.1.2")
	for name, a := range map[string]Address{
		"port":         {Port: "net1;reboot", Prefix: netip.PrefixFrom(v4, 24)},
		"IPv6":         {Port: "net1", Prefix: netip.MustParsePrefix("2001:db8::1/64")},
		"prefix 33":    {Port: "net1", Prefix: netip.PrefixFrom(v4, 33)},
		"no prefix":    {Port: "net1"},
		"IPv6 gateway": {Port: "net1", Prefix: netip.PrefixFrom(v4, 24), Gateway: netip.MustParseAddr("fe80::1")},
	} {
		for _, c := range []struct {
			plan     Plan
			progress Progress
		}{
			{Plan{RootPassword: "Opengear1", Hostname: "og1", Addresses: []Address{a}}, Progress{}},
			{Plan{RootPassword: "Opengear1", Hostname: "og1"}, Progress{Addresses: []Address{a}}},
		} {
			err := Run(noIO{t}, c.plan, c.progress, testTimeouts, func(Progress) error { return nil }, func(string, ...any) {})
			if err == nil || !strings.Contains(err.Error(), "invalid address") {
				t.Errorf("%s: got %v", name, err)
			}
		}
	}
}

// startupConfig is a startup config of several upload chunks, with the
// quoting and characters an export has.
var startupConfig = []byte(`VERSION="25.11.9"
SKU="OM2248-10G"
ogcli --secrets=obfuscate replace system/banner <<'END'
  banner="Lab unit \u00b7 'quoted' \\ $HOME ` + strings.Repeat("x", 3*uploadChunk) + `"
END
`)

// startupGuest is a guest whose console is past the password change, with
// a /tmp and an /etc for the startup config.
func startupGuest(t *testing.T, password string) *fakeGuest {
	t.Helper()
	needPipeline(t)
	for _, tool := range []string{"base64", "sha256sum"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the fake guest needs %s: %v", tool, err)
		}
	}
	g := newGuest(password, false)
	g.tmp, g.etc = t.TempDir(), t.TempDir()
	return g
}

// rebooted is g after a reboot: its /etc and configuration, with an empty
// /tmp.
func rebooted(t *testing.T, g *fakeGuest) *fakeGuest {
	t.Helper()
	next := startupGuest(t, g.password)
	next.etc, next.imported = g.etc, g.imported
	return next
}

// leftovers are the files the startup config left in the guest.
func leftovers(g *fakeGuest) []string {
	tmp, _ := filepath.Glob(filepath.Join(g.tmp, "*"))
	etc, _ := filepath.Glob(filepath.Join(g.etc, "*"))
	return append(tmp, etc...)
}

// beforeStartupConfig is the progress of a first boot whose every step but
// the startup config's is done.
var beforeStartupConfig = Progress{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1"}

// sameProgress compares progress, taking no addresses as none.
func sameProgress(a, b Progress) bool {
	if len(a.Addresses) == 0 && len(b.Addresses) == 0 {
		a.Addresses, b.Addresses = nil, nil
	}
	return reflect.DeepEqual(a, b)
}

func startupConfigSum() string {
	sum := sha256.Sum256(startupConfig)
	return hex.EncodeToString(sum[:])
}

var startupPlan = Plan{RootPassword: "Opengear1", Hostname: "og1", StartupConfig: startupConfig}

func TestStartupConfig(t *testing.T) {
	g := startupGuest(t, FactoryPassword)
	g.forced = true
	got, records, err := runGuest(t, g, startupPlan, Progress{})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.imported) != 1 || !bytes.Equal(g.imported[0], startupConfig) {
		t.Fatalf("imported %q", g.imported)
	}
	want := Progress{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1", StartupConfig: startupConfigSum(), StartupConfigApplied: true, Complete: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("progress %+v, want %+v", got, want)
	}
	// The import is recorded as it starts, after the other steps.
	n := len(records)
	if n < 3 || !sameProgress(records[n-3], Progress{RootPassword: "Opengear1", AddressesDone: true, Hostname: "og1", StartupConfig: startupConfigSum()}) {
		t.Fatalf("records %+v", records)
	}
	if left := leftovers(g); len(left) != 0 || g.state != "login" {
		t.Fatalf("left %v in the guest, and the console in state %s", left, g.state)
	}
}

func TestStartupConfigChangesRootPassword(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importSetsPassword = "Lab-Root9"
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	if err != nil || !got.Complete || !got.StartupConfigApplied || g.state != "login" {
		t.Fatalf("got %v, progress %+v, console in state %s", err, got, g.state)
	}
	// The logout was not confirmed: the next boot finds root's password
	// changed, by the startup config, which is done.
	g = rebooted(t, g)
	progress := got
	progress.Complete = false
	got, _, err = runGuest(t, g, startupPlan, progress)
	if err != nil || !got.Complete || got.StartupConfigPartial || len(g.imported) != 1 || g.state != "login" {
		t.Fatalf("got %v, progress %+v, imported %d, console in state %s", err, got, len(g.imported), g.state)
	}
}

func TestStartupConfigUnconfirmedLogoutAfterTheImport(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importSetsPassword = "Lab-Root9"
	g.ignoreLogout = true
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	var open *ShellOpenError
	if !errors.As(err, &open) || got.Complete || !got.StartupConfigApplied || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
	// The next boot finds root's password changed, and is done.
	g = rebooted(t, g)
	got, _, err = runGuest(t, g, startupPlan, got)
	if err != nil || !got.Complete || !got.StartupConfigApplied || got.StartupConfigPartial || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
}

func TestStartupConfigResumedOnceDecided(t *testing.T) {
	// The import was recorded applied, or partly, before the logout:
	// resumed, nothing is copied, imported or restored again. Applied, the
	// copies are removed; partly, the saved configuration stays, to restore
	// by hand.
	for _, applied := range []bool{true, false} {
		g := startupGuest(t, "Opengear1")
		g.imported = [][]byte{startupConfig}
		snapshot := filepath.Join(g.etc, filepath.Base(guestSnapshot))
		if err := os.WriteFile(snapshot, []byte("0"), 0o600); err != nil {
			t.Fatal(err)
		}
		progress := beforeStartupConfig
		progress.StartupConfig = startupConfigSum()
		progress.StartupConfigApplied, progress.StartupConfigPartial = applied, !applied
		got, _, err := runGuest(t, g, startupPlan, progress)
		_, statErr := os.Stat(snapshot)
		if err != nil || !got.Complete || len(g.imported) != 1 || applied != os.IsNotExist(statErr) {
			t.Fatalf("applied %v: got %v, progress %+v, imported %d, saved configuration: %v", applied, err, got, len(g.imported), statErr)
		}
	}
}

func TestStartupConfigRefused(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importRefuses = true
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	var refused *ConfigRefusedError
	if !errors.As(err, &refused) || refused.Reason != "import failed with the following error(s):; "+
		"Error(s) detected during MERGE operation on users; * Error: Field 'password' cannot be deobfuscated" {
		t.Fatalf("got %v", err)
	}
	// Rolled back: nothing of it is applied, and the next boot tries again.
	if left := leftovers(g); !sameProgress(got, beforeStartupConfig) || g.state != "login" || len(left) != 0 {
		t.Fatalf("progress %+v, console in state %s, left %v in the guest", got, g.state, left)
	}
}

func TestStartupConfigInterrupted(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importHangs, g.importApplies = true, true
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	// The shell is busy: the console is kept from clients.
	var open *ShellOpenError
	if !errors.As(err, &open) || got.StartupConfig != startupConfigSum() || got.StartupConfigApplied || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	// The next boot restores the configuration from before the import,
	// then applies it again: it is applied once.
	g = rebooted(t, g)
	got, _, err = runGuest(t, g, startupPlan, got)
	if err != nil || !got.Complete || !got.StartupConfigApplied || got.StartupConfigPartial || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
	if left := leftovers(g); len(left) != 0 {
		t.Fatalf("left %v in the guest", left)
	}
}

func TestStartupConfigInterruptedThenRemoved(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importHangs, g.importApplies = true, true
	got, _, _ := runGuest(t, g, startupPlan, beforeStartupConfig)
	// Without a startup config now, the interrupted import is undone.
	g = rebooted(t, g)
	got, _, err := runGuest(t, g, plan, got)
	if err != nil || !got.Complete || got.StartupConfig != "" || got.StartupConfigPartial || len(g.imported) != 0 || len(leftovers(g)) != 0 {
		t.Fatalf("got %v, progress %+v, imported %d, left %v", err, got, len(g.imported), leftovers(g))
	}
}

func TestStartupConfigImportFailingUnrefused(t *testing.T) {
	// ogcli import fails without refusing the config, which it may have
	// applied: as an interrupted import, the next boot undoes it.
	g := startupGuest(t, "Opengear1")
	g.importKilled = true
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	var refused *ConfigRefusedError
	if err == nil || errors.As(err, &refused) || got.StartupConfig != startupConfigSum() || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	g.importKilled = false
	g = rebooted(t, g)
	got, _, err = runGuest(t, g, startupPlan, got)
	if err != nil || !got.StartupConfigApplied || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
}

func TestStartupConfigRestoreInterrupted(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importHangs, g.importApplies = true, true
	got, _, _ := runGuest(t, g, startupPlan, beforeStartupConfig)
	g = rebooted(t, g)
	g.restoreHangs = true
	got, _, err := runGuest(t, g, startupPlan, got)
	var open *ShellOpenError
	if !errors.As(err, &open) || got.StartupConfig != startupConfigSum() || got.StartupConfigPartial || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	g = rebooted(t, g)
	got, _, err = runGuest(t, g, startupPlan, got)
	if err != nil || !got.StartupConfigApplied || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
}

func TestStartupConfigRestoreNotStarted(t *testing.T) {
	// The restore cannot start, for want of its directory, or of a file
	// for its output: the next boot tries again.
	g := startupGuest(t, "Opengear1")
	g.importHangs, g.importApplies = true, true
	got, _, _ := runGuest(t, g, startupPlan, beforeStartupConfig)
	g = rebooted(t, g)
	g.dirFails = true
	got, _, err := runGuest(t, g, startupPlan, got)
	if err == nil || !strings.Contains(err.Error(), "preparing to restore") || got.StartupConfigPartial || got.Complete || got.StartupConfig != startupConfigSum() {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	g = rebooted(t, g)
	g.outputFails = true
	got, _, err = runGuest(t, g, startupPlan, got)
	if err == nil || !strings.Contains(err.Error(), "No space left") || got.StartupConfigPartial || got.Complete || got.StartupConfig != startupConfigSum() {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	g = rebooted(t, g)
	if got, _, err = runGuest(t, g, startupPlan, got); err != nil || !got.StartupConfigApplied || len(g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(g.imported))
	}
}

func TestStartupConfigInterruptedCannotBeUndone(t *testing.T) {
	interrupted := beforeStartupConfig
	interrupted.StartupConfig = startupConfigSum()
	for name, edit := range map[string]func(*fakeGuest){
		"no saved configuration": func(*fakeGuest) {},
		"a failed restore": func(g *fakeGuest) {
			g.restoreFails = true
			if err := os.WriteFile(filepath.Join(g.etc, filepath.Base(guestSnapshot)), []byte("0"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		g := startupGuest(t, "Opengear1")
		g.imported = [][]byte{startupConfig}
		edit(g)
		got, _, err := runGuest(t, g, startupPlan, interrupted)
		if err != nil || !got.Complete || got.StartupConfigApplied || !got.StartupConfigPartial || got.StartupConfig != startupConfigSum() || len(g.imported) != 1 {
			t.Fatalf("%s: got %v, progress %+v, imported %d", name, err, got, len(g.imported))
		}
		// What was saved stays, to restore by hand.
		if saved, _ := filepath.Glob(filepath.Join(g.etc, "*")); g.restoreFails && len(saved) != 1 {
			t.Fatalf("%s: left %v in /etc", name, saved)
		}
	}
}

func TestStartupConfigInterruptedAfterChangingRootPassword(t *testing.T) {
	// The interrupted import changed root's password: it cannot be undone
	// and applied again.
	g := startupGuest(t, "Lab-Root9")
	progress := beforeStartupConfig
	progress.StartupConfig = startupConfigSum()
	got, _, err := runGuest(t, g, startupPlan, progress)
	if err != nil || !got.Complete || got.StartupConfigApplied || !got.StartupConfigPartial || len(g.imported) != 0 || g.state != "login" {
		t.Fatalf("got %v, progress %+v, imported %d, console in state %s", err, got, len(g.imported), g.state)
	}
	// Without an interrupted import, a refused password is an error.
	g = startupGuest(t, "Lab-Root9")
	if _, _, err := runGuest(t, g, startupPlan, beforeStartupConfig); err == nil || !strings.Contains(err.Error(), "cannot log in") {
		t.Fatalf("got %v", err)
	}
}

func TestStartupConfigRootPasswordNeedsTwoRefusals(t *testing.T) {
	// Getty restarts use up one of the two tries: one refusal is not
	// enough to take root's password as changed.
	g := startupGuest(t, "Lab-Root9")
	g.restartsAfterPassword = 3
	progress := beforeStartupConfig
	progress.StartupConfig = startupConfigSum()
	got, _, err := runGuest(t, g, startupPlan, progress)
	if err == nil || errors.Is(err, errRootPasswordChanged) || got.StartupConfigPartial || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestStartupConfigCopyIsChecked(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.corruptUpload = true
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	if err == nil || !strings.Contains(err.Error(), "SHA256") || len(g.imported) != 0 || !sameProgress(got, beforeStartupConfig) || g.state != "login" {
		t.Fatalf("got %v, progress %+v, imported %d, console in state %s", err, got, len(g.imported), g.state)
	}
}

func TestRunRefusesAStartupConfigTooLarge(t *testing.T) {
	p := plan
	p.StartupConfig = make([]byte, MaxStartupConfig+1)
	if _, _, err := runGuest(t, newGuest(FactoryPassword, true), p, Progress{}); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("got %v", err)
	}
}

func TestImportRefused(t *testing.T) {
	for output, want := range map[string]bool{
		"Error detected during IMPORT operation when attempting to validate the contents. Duplicate endpoint": true,
		"import failed with the following error(s):\n* Error: no\nrolling back config\nrollback successful":   true,
		"import failed with the following error(s):\n  Error:  Required field 'servers' was not provided":     false,
		"import failed with the following error(s):\n* Error: no\nrolling back config\nrollback failed":       false,
		"running import\nKilled": false,
	} {
		if got := importRefused(output); got != want {
			t.Errorf("%q: got %v", output, got)
		}
	}
}

func TestStartupConfigCopyErrorsHoldNoConfig(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.chunkFails = true
	_, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	chunk := base64.StdEncoding.EncodeToString(startupConfig)[:64]
	if err == nil || !strings.Contains(err.Error(), "No space left") || strings.Contains(err.Error(), chunk) {
		t.Fatalf("got %v", err)
	}
}

func TestLeftCopiesAreRemovedWithoutAStartupConfig(t *testing.T) {
	// A run stopped before recording the import left the saved
	// configuration.
	g := startupGuest(t, "Opengear1")
	if err := os.WriteFile(filepath.Join(g.etc, filepath.Base(guestSnapshot)), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGuest(t, g, plan, beforeStartupConfig); err != nil || len(leftovers(g)) != 0 {
		t.Fatalf("got %v, left %v", err, leftovers(g))
	}
}

func TestBoundedOutputKeepsItsEnds(t *testing.T) {
	needPipeline(t)
	dir := t.TempDir()
	command := strings.ReplaceAll(bounded(`printf 'Error detected during IMPORT operation\n'; head -c 20000 /dev/zero | tr '\0' x; printf '\nrollback successful\n'; false`),
		guestOutput, filepath.Join(dir, "output"))
	out, err := exec.Command("bash", "-c", command).Output()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(out) > 8300 ||
		!strings.HasPrefix(string(out), "Error detected during IMPORT operation") || !strings.HasSuffix(string(out), "rollback successful\n") {
		t.Fatalf("got %v, %d bytes: %.80q ... %q", err, len(out), out, out[max(0, len(out)-40):])
	}
}

// TestPrepareShell runs prepareShell in a real shell, on files as each
// version of cgroups has them: once the shell has ended, they are as they
// were.
func TestPrepareShell(t *testing.T) {
	needPipeline(t)
	for _, v := range []struct{ file, usual, raised, server string }{
		{"cpu/system.slice/%s/cpu.shares", "1024", "10001", "1024"},
		{"system.slice/%s/cpu.weight", "100", "1001", "100"},
		// The configuration server has a weight of its own: as much as it
		// would get, or the other version's default. It stays.
		{"cpu/system.slice/%s/cpu.shares", "1024", "10001", "10001"},
		{"cpu/system.slice/%s/cpu.shares", "1024", "10001", "100"},
	} {
		// How the shell begins and ends, and what is printed then: last,
		// its exit status.
		for _, shell := range []struct{ first, last, then string }{
			{"", "exit", "0"},
			// complete tells it to exit, and it says that it ends.
			{"", "ogvm=OGVM_1; exit", "\nOGVM_1_EXIT\n0"},
			// A signal ends it, as when the console hangs up.
			{"", "kill -TERM $$", "143"},
			// It has something of its own to do as it exits.
			{"set -- mine; trap 'echo $1' EXIT; ", "exit", "mine\n0"},
		} {
			root := t.TempDir()
			for unit, weight := range map[string]string{
				"docker.service": v.usual, "ogconfig-srv.service": v.server, `system-serial\x2dgetty.slice`: v.usual,
			} {
				path := filepath.Join(root, fmt.Sprintf(v.file, unit))
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(weight+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			raised, server := v.raised, v.server
			if shell.first != "" {
				raised = v.usual
			}
			if server == v.usual {
				server = raised
			}
			// The weights of the three, in that order, before the shell
			// ends and after it has.
			show := "; cat " + fmt.Sprintf(v.file, "*")
			script := shell.first + strings.ReplaceAll(prepareShell, guestCgroups, ".") + show + "; " + shell.last
			cmd := exec.Command("bash", "-c", `bash -c "$0"; echo $?`+show, script)
			cmd.Dir = root
			out, err := cmd.Output()
			want := strings.Join([]string{v.usual, server, raised, shell.then, v.usual, v.server, v.usual, ""}, "\n")
			if err != nil || string(out) != want {
				t.Errorf("%+v, %+v: %v, printed %q, want %q", v, shell, err, out, want)
			}
		}
	}
	// Without cgroups, there is nothing to change, or to say.
	cmd := exec.Command("bash", "-c", strings.ReplaceAll(prepareShell, guestCgroups, "."))
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	if made, _ := os.ReadDir(cmd.Dir); err != nil || len(out) != 0 || len(made) != 0 {
		t.Errorf("without cgroups: %v, printed %q, made %v", err, out, made)
	}
}

// crashOutput is how ogcli crashes, as the firmware's does on some
// startup configs.
const crashOutput = "running import\r\nTraceback (most recent call last):\r\n" +
	"  File \"/usr/lib/python3/site-packages/ogcli/mergelist.py\", line 79, in validate_input\r\n" +
	"UnboundLocalError: cannot access local variable 'key' where it is not associated with a value\r\n"

const crashException = "UnboundLocalError: cannot access local variable 'key' where it is not associated with a value"

// crashedGuest is a guest whose ogcli import crashes crashes times, and
// restore restoreCrashes times, from now on, across reboots.
type crashedGuest struct {
	g                 *fakeGuest
	imports, restores int
	t                 *testing.T
	log               strings.Builder
}

func (c *crashedGuest) boot(progress Progress) (Progress, error) {
	c.g = rebooted(c.t, c.g)
	c.g.importCrashes, c.g.restoreCrashes = c.imports, c.restores
	record := func(p Progress) error { progress = p; return nil }
	err := Run(c.g, startupPlan, progress, testTimeouts, record, func(format string, args ...any) { fmt.Fprintf(&c.log, format+"\n", args...) })
	c.imports, c.restores = c.g.importCrashes, c.g.restoreCrashes
	return progress, err
}

func TestStartupConfigImportCrashIsTriedOnceMore(t *testing.T) {
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 1, t: t}
	got, err := c.boot(beforeStartupConfig)
	if err == nil || !strings.Contains(err.Error(), "crashed ("+crashException+"); the next boot undoes") || got.ImportCrashed != startupConfigSum() || got.Complete {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	// The next boot undoes what it applied, and imports it again.
	if got, err = c.boot(got); err != nil || !got.StartupConfigApplied || got.ImportCrashed != "" || len(c.g.imported) != 1 {
		t.Fatalf("got %v, progress %+v, imported %d", err, got, len(c.g.imported))
	}
}

func TestStartupConfigImportCrashingTwiceIsNotTriedAgain(t *testing.T) {
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 99, t: t}
	got, _ := c.boot(beforeStartupConfig)
	got, err := c.boot(got)
	var refused *ConfigRefusedError
	if !errors.As(err, &refused) || !refused.Crashed || !strings.HasSuffix(err.Error(), "twice: "+crashException) {
		t.Fatalf("got %v", err)
	}
	// Recorded; what it applied is undone at the next boot.
	if got.CrashedStartupConfig != startupConfigSum() || got.StartupConfigCrash != crashException || got.StartupConfig != startupConfigSum() ||
		got.ImportCrashed != "" || got.Complete {
		t.Fatalf("progress %+v", got)
	}
	// The next boot undoes it, and does not import it again.
	if got, err = c.boot(got); !errors.As(err, &refused) || !refused.Crashed || c.g.importTries != 0 || got.Complete {
		t.Fatalf("got %v, imports %d, progress %+v", err, c.g.importTries, got)
	}
	if got.StartupConfig != "" || len(c.g.imported) != 0 || len(leftovers(c.g)) != 0 {
		t.Fatalf("progress %+v, imported %d, left %v", got, len(c.g.imported), leftovers(c.g))
	}
	// Another startup config is imported.
	c.g = rebooted(t, c.g)
	other := startupPlan
	other.StartupConfig = append([]byte("# fixed\n"), startupConfig...)
	got, _, err = runGuest(t, c.g, other, got)
	if err != nil || !got.StartupConfigApplied || got.CrashedStartupConfig != "" || got.StartupConfigCrash != "" {
		t.Fatalf("another config: got %v, progress %+v", err, got)
	}
}

func TestStartupConfigRestoreCrashIsTriedOnceMore(t *testing.T) {
	for _, crashes := range []int{1, 2} {
		g := startupGuest(t, "Opengear1")
		g.importHangs, g.importApplies = true, true
		got, _, _ := runGuest(t, g, startupPlan, beforeStartupConfig)
		c := &crashedGuest{g: g, restores: crashes, t: t}
		got, err := c.boot(got)
		if err == nil || !strings.Contains(err.Error(), "ogcli restore crashed ("+crashException+"); the next boot tries once more") || !got.RestoreCrashed {
			t.Fatalf("%d crashes: got %v, progress %+v", crashes, err, got)
		}
		got, err = c.boot(got)
		if crashes == 1 {
			if err != nil || !got.StartupConfigApplied || got.RestoreCrashed || len(c.g.imported) != 1 {
				t.Fatalf("got %v, progress %+v, imported %d", err, got, len(c.g.imported))
			}
			continue
		}
		// Twice: it cannot be undone, as for any restore that fails.
		if err != nil || !got.Complete || !got.StartupConfigPartial || got.RestoreCrashed {
			t.Fatalf("twice: got %v, progress %+v", err, got)
		}
		if !strings.Contains(c.log.String(), "ogcli restore crashed twice: "+crashException) {
			t.Fatalf("twice: logged %q", c.log.String())
		}
	}
}

func TestStartupConfigCrashedTwiceStaysRecordedThroughAFailedUndo(t *testing.T) {
	// The undo after the second crash crashes too: the boot after undoes
	// it, and the startup config is imported no third time.
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 2, t: t}
	got, _ := c.boot(beforeStartupConfig)
	got, _ = c.boot(got)
	imports := 2
	c.restores = 1
	got, err := c.boot(got)
	imports += c.g.importTries
	if err == nil || !strings.Contains(err.Error(), "ogcli restore crashed") || got.CrashedStartupConfig != startupConfigSum() {
		t.Fatalf("got %v, progress %+v", err, got)
	}
	got, err = c.boot(got)
	imports += c.g.importTries
	var refused *ConfigRefusedError
	if !errors.As(err, &refused) || !refused.Crashed || imports != 2 || len(c.g.imported) != 0 || got.StartupConfig != "" {
		t.Fatalf("got %v, %d imports, imported %d, progress %+v", err, imports, len(c.g.imported), got)
	}
}

func TestStartupConfigCrashIsCountedPerConfig(t *testing.T) {
	// A crashes once; B, given before the next boot, crashes once too: its
	// first crash, which the next boot tries once more.
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 2, t: t}
	got, _ := c.boot(beforeStartupConfig)
	c.g = rebooted(t, c.g)
	c.g.importCrashes = c.imports
	b := startupPlan
	b.StartupConfig = append([]byte("# B\n"), startupConfig...)
	got, _, err := runGuest(t, c.g, b, got)
	digest := sha256.Sum256(b.StartupConfig)
	if err == nil || !strings.Contains(err.Error(), "tries once more") || got.ImportCrashed != hex.EncodeToString(digest[:]) || got.CrashedStartupConfig != "" {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestATracebackLostFromTheMiddleIsStillACrash(t *testing.T) {
	// bounded keeps the start and end of long output: a traceback's start
	// may be in the middle it drops, but not its exception.
	dir := t.TempDir()
	long := strings.Repeat("noise\n", 1250) + "Traceback (most recent call last):\n" + strings.Repeat("  frame\n", 300) + crashException + "\n"
	if err := os.WriteFile(filepath.Join(dir, "out"), []byte(long), 0o600); err != nil {
		t.Fatal(err)
	}
	command := strings.ReplaceAll(bounded("cat "+filepath.Join(dir, "out")+"; false"), guestOutput, filepath.Join(dir, "output"))
	out, err := exec.Command("sh", "-c", command).CombinedOutput()
	if err == nil || strings.Contains(string(out), "Traceback (most recent call last):\n") {
		t.Fatalf("the middle was kept, or the status lost: %v", err)
	}
	if !crashed("1", string(out)) || exception(string(out)) != crashException {
		t.Fatalf("crashed %v, exception %q", crashed("1", string(out)), exception(string(out)))
	}
	// Last, where a console's buffer keeps it.
	if all := lines(string(out)); !strings.HasPrefix(all[len(all)-1], tracebackMarker) {
		t.Fatalf("the last line: %q", all[len(all)-1])
	}
	// Killed after a traceback it caught, as by the OOM killer: an
	// interruption.
	if crashed("137", string(out)) {
		t.Fatal("SIGKILL is a crash")
	}
	for _, tc := range []struct{ output, want string }{
		// The exception is in the middle, before flushed output.
		{strings.Repeat("noise\n", 1250) + "Traceback (most recent call last):\n  File \"a.py\", line 1, in f\n    f()\n" +
			crashException + "\n" + strings.Repeat("progress\n", 500), crashException},
		// A long exception, cut in the guest: the marker stays short.
		{strings.Repeat("noise\n", 1250) + "Traceback (most recent call last):\n  File \"a.py\", line 1, in f\n" +
			"ValueError: " + strings.Repeat("x", 20000) + "\n", "ValueError: " + strings.Repeat("x", 188)},
		// Not a traceback: the last line, past the cut.
		{strings.Repeat("noise\n", 2000) + "Segmentation fault\n", "Segmentation fault"},
	} {
		if err := os.WriteFile(filepath.Join(dir, "out"), []byte(tc.output), 0o600); err != nil {
			t.Fatal(err)
		}
		out, _ := exec.Command("sh", "-c", command).CombinedOutput()
		if got := exception(string(out)); got != tc.want {
			t.Errorf("exception = %q, want %q", got, tc.want)
		}
	}
}

func TestTheExceptionIsTheTracebacksLastLine(t *testing.T) {
	for _, output := range []string{
		crashOutput,
		// Progress flushed after the traceback.
		crashOutput + "running import\r\n",
		// A chained exception: the last traceback's.
		"Traceback (most recent call last):\r\n  File \"a.py\", line 1, in f\r\nKeyError: 'x'\r\n\r\n" +
			"During handling of the above exception, another exception occurred:\r\n\r\n" + crashOutput,
		// Cut by bounded inside the frames, in a line.
		"Traceback (most recent call last):\r\n  File \"a.py\", line 1, in f\r\n\n[...]\nsite-packages/b.py\", line 2, in g\r\n" +
			"    g()\r\n" + crashException + "\r\n",
	} {
		if got := exception(output); got != crashException {
			t.Errorf("exception(%q) = %q", output, got)
		}
	}
	// A traceback stopped before its exception: bounded's marker is empty,
	// and never the reason; its last frame is.
	if got := exception("running import\r\nTraceback (most recent call last):\r\n  File \"a.py\", line 1, in f\r\n\r\n" +
		tracebackMarker + ": ]\r\n"); got != `File "a.py", line 1, in f` {
		t.Errorf("an empty marker: %q", got)
	}
	if got := exception("Segmentation fault\r\n"); got != "Segmentation fault" {
		t.Errorf("got %q", got)
	}
}

func TestAnImportCrashWithARefusalIsACrash(t *testing.T) {
	g := startupGuest(t, "Opengear1")
	g.importCrashes, g.importCrashOutput = 1, crashOutput+"Error detected during IMPORT operation\r\n"
	got, _, err := runGuest(t, g, startupPlan, beforeStartupConfig)
	var refused *ConfigRefusedError
	if err == nil || errors.As(err, &refused) || got.ImportCrashed != startupConfigSum() {
		t.Fatalf("got %v, progress %+v", err, got)
	}
}

func TestAFirstCrashStaysCountedThroughAnotherConfig(t *testing.T) {
	// A crashes once; B, given before the next boot, is refused; A, given
	// again, crashes a second time: it is not imported again.
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 1, t: t}
	got, _ := c.boot(beforeStartupConfig)
	c.g = rebooted(t, c.g)
	c.g.importRefuses = true
	b := startupPlan
	b.StartupConfig = append([]byte("# B\n"), startupConfig...)
	got, _, _ = runGuest(t, c.g, b, got)
	if got.ImportCrashed != startupConfigSum() {
		t.Fatalf("B: progress %+v", got)
	}
	c.imports = 1
	got, err := c.boot(got)
	var refused *ConfigRefusedError
	if !errors.As(err, &refused) || !refused.Crashed || got.CrashedStartupConfig != startupConfigSum() {
		t.Fatalf("A again: got %v, progress %+v", err, got)
	}
}

func TestACrashRecordStaysUntilAnotherConfigIsApplied(t *testing.T) {
	// A crashes twice; B is refused; A, given again, is not imported.
	c := &crashedGuest{g: startupGuest(t, "Opengear1"), imports: 2, t: t}
	got, _ := c.boot(beforeStartupConfig)
	got, _ = c.boot(got)
	c.g = rebooted(t, c.g)
	c.g.importRefuses = true
	b := startupPlan
	b.StartupConfig = append([]byte("# B\n"), startupConfig...)
	got, _, err := runGuest(t, c.g, b, got)
	var refused *ConfigRefusedError
	if !errors.As(err, &refused) || refused.Crashed || got.CrashedStartupConfig != startupConfigSum() {
		t.Fatalf("B: got %v, progress %+v", err, got)
	}
	c.g = rebooted(t, c.g)
	got, _, err = runGuest(t, c.g, startupPlan, got)
	if !errors.As(err, &refused) || !refused.Crashed || c.g.importTries != 0 {
		t.Fatalf("A again: got %v, %d imports, progress %+v", err, c.g.importTries, got)
	}
}

// scriptedConsole gives scripted output, then none.
type scriptedConsole struct {
	out   []string
	wrote []string
}

func (c *scriptedConsole) Read(timeout time.Duration) ([]byte, error) {
	if len(c.out) == 0 {
		time.Sleep(min(timeout, 10*time.Millisecond))
		return nil, os.ErrDeadlineExceeded
	}
	data := c.out[0]
	c.out = c.out[1:]
	return []byte(data), nil
}

func (c *scriptedConsole) Write(data []byte) (int, error) {
	c.wrote = append(c.wrote, string(data))
	return len(data), nil
}

func TestAwaitLoginPrompt(t *testing.T) {
	c := &scriptedConsole{out: []string{"[    1.000000] Linux\r\n", "\r\nom2248-10g ", "login: "}}
	if err := AwaitLoginPrompt(c, time.Second); err != nil {
		t.Fatal(err)
	}
	// Nothing is typed: the guest stays in its factory state.
	if len(c.wrote) != 0 {
		t.Fatalf("wrote %q", c.wrote)
	}
	c = &scriptedConsole{out: []string{"Starting...\r\n"}}
	if err := AwaitLoginPrompt(c, 50*time.Millisecond); err == nil {
		t.Fatal("no prompt was accepted")
	}
}
