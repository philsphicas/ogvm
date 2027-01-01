package provision

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/philsphicas/ogvm/internal/config"
	"github.com/philsphicas/ogvm/internal/model"
	"github.com/philsphicas/ogvm/internal/tool"
)

func TestSetupStick(t *testing.T) {
	if err := tool.Require("mkfs.ext4", "debugfs", "openssl"); err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "setup.img")
	m, err := model.Lookup("OM2248-10G")
	if err != nil {
		t.Fatal(err)
	}
	const password = `test $'"\ password`
	startup := []byte("ogcli update services/lldp <<'END'\n  enabled=true\nEND\n")
	s := config.Settings{RootPassword: password, Hostname: "og1"}
	if err := Make(t.Context(), dir, path, "1234", m, s, startup, false); err != nil {
		t.Fatal(err)
	}
	read := func(command string) string {
		t.Helper()
		out, err := tool.Run(t.Context(), nil, 0, "debugfs", "-R", command, path)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("host image: %v, %v", info, err)
	}
	root := strings.Join(strings.Fields(read("stat /")), " ")
	if !strings.Contains(root, "Mode: 0700") || !strings.Contains(root, "User: 0 Group: 0") {
		t.Fatalf("guest root: %s", root)
	}
	if image, err := os.ReadFile(path); err != nil || bytes.Contains(image, []byte(password)) {
		t.Fatalf("cannot read image or password in clear: %v", err)
	}
	if read("cat manifest.og") != "script=setup.sh\n" || read("cat startup-config.cfg") != string(startup) {
		t.Fatal("wrong manifest or startup config")
	}
	if !strings.Contains(read("cat root.cfg"), `users[0].hashed_password="$6$`) {
		t.Fatal("root's password is not a SHA-512 crypt hash")
	}
	// The firmware traces every command by default.
	sh := read("cat setup.sh")
	if strings.Contains(sh, "$6$") || strings.Contains(sh, "services/lldp") || strings.Index(sh, "./root.cfg") >= strings.Index(sh, "./startup-config.cfg") {
		t.Fatal("script includes credentials, embeds the startup config or imports in the wrong order")
	}
	if _, err := tool.Run(t.Context(), strings.NewReader(sh), 0, "sh", "-n"); err != nil {
		t.Fatal(err)
	}
}

func TestRefusedImport(t *testing.T) {
	// It stands in for systemd-run, which runs the command once the
	// service named by After= has ended, and fails for broken.service.
	const systemdRun = `#!/bin/sh
for arg; do
	case $arg in
	After=broken.service) exit 1 ;;
	After=*) echo "$arg" >after ;;
	-*) ;;
	*) break ;;
	esac
	shift
done
exec "$@"
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "systemd-run"), []byte(systemdRun), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// A rollback can end the whole script rather than just the command.
	for _, stop := range []string{"return 1", "exit 0"} {
		// Without systemd, with the USB service the script runs in, with a
		// systemd-run that fails, and without room for the result to wait
		// in: the last two report directly.
		for _, service := range []string{"", "ztp-over-usb@sda.service", "broken.service", "full.service"} {
			t.Run(stop+" "+service, func(t *testing.T) {
				dir := t.TempDir()
				sh := strings.NewReplacer("\r\n", "\n", ">/dev/console", ">>console", "/tmp/", "./", "/sys/fs/cgroup/", "./cgroup/").Replace(script)
				sh += `
ogcli() {
	[ "$service" != full.service ] || mkdir "$work/result"
	printf 'Running import\rhashed_password="hidden"\nInvalid value for enabled\nRollback successful\n'
	` + stop + `
}
begin ogvm-test
run 'applying the startup config' ogcli --no-color import ./startup-config.cfg
finish
`
				_, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", service)
				if (err != nil) != (stop == "return 1") {
					t.Fatalf("script: %v", err)
				}
				const console = "\nogvm-test started\n\nogvm-test failed applying the startup config: Invalid value for enabled\n"
				got, err := os.ReadFile(filepath.Join(dir, "console"))
				if err != nil || string(got) != console {
					t.Fatalf("console: %q, %v", got, err)
				}
				want := ""
				if service == "ztp-over-usb@sda.service" {
					want = "After=" + service + "\n"
				}
				if after, _ := os.ReadFile(filepath.Join(dir, "after")); string(after) != want {
					t.Fatalf("ordered %q, not %q", after, want)
				}
				if _, err := os.Stat(filepath.Join(dir, "ogvm-test")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("work directory left behind: %v", err)
				}
			})
		}
	}
}

func TestUmask(t *testing.T) {
	// On 25.11.9, the first ogcli creates the folder of access rights that
	// the login of every user but root reads. The firmware's commands get
	// the usual umask; the work directory, with what the firmware said,
	// stays private.
	dir := t.TempDir()
	sh := strings.NewReplacer("\r\n", "\n", ">/dev/console", ">>console", "/tmp/", "./", "/sys/fs/cgroup/", "./cgroup/").Replace(script) + `
ogcli() {
	umask >umask
	find "$work" -prune -perm /077 >open
}
begin ogvm-test
run 'setting the hostname' ogcli update system/hostname 'hostname="og1"'
result=complete
`
	if _, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", ""); err != nil {
		t.Fatal(err)
	}
	if umask, err := os.ReadFile(filepath.Join(dir, "umask")); err != nil || string(umask) != "0022\n" {
		t.Fatalf("umask of the firmware's commands: %q, %v", umask, err)
	}
	if open, err := os.ReadFile(filepath.Join(dir, "open")); err != nil || len(open) != 0 {
		t.Fatalf("work directory open to others: %q, %v", open, err)
	}
}

func TestHTTPSKey(t *testing.T) {
	if err := tool.Require("python3"); err != nil {
		t.Skip(err)
	}
	// It stands in for the firmware's configuration, and refuses a
	// certificate with another key.
	const libogconfig = `
import json

class Map(dict):
    def set_blob(self, name, value):
        self[name] = value.decode()

class Config:
    def __init__(self):
        self.https = Map()
    def get_by_path(self, path):
        return self.https if path == "services.https" else None
    def commit(self):
        if self.https != {"certificate": "own certificate", "private_key": "own key"}:
            raise ValueError("commit returned zero")
        with open("configuration", "w") as f:
            json.dump(self.https, f)

def cfg_connect_secure(path, name):
    return Config()
`
	// The firmware's script makes a clone's HTTPS key and certificate with
	// the caller's umask. Only root may read the key, but anyone may read
	// the certificate, and the firmware's later commands get the usual
	// umask again. The fake makes the key 600 itself, as umask 077 would,
	// because a default ACL on TMPDIR would override the umask.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "libogconfig.py"), []byte(libogconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"etc/scripts/initialboot/initialboot-post-config-overlay.75.mk_ssh_files": "",
		"usr/libexec/openssh/sshd_check_keys":                                     "",
		"etc/scripts/initialboot/initialboot-post-config-overlay.71.mk_ssl_certs": "umask >key.umask && cd etc/config/cert && " +
			"printf 'own key' >default.key.pem && chmod 600 default.key.pem && printf \"$CERTIFICATE\" >default.cert.pem",
		"bin/systemctl":                "",
		"bin/systemd-machine-id-setup": "",
	}
	for name, body := range fakes {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "etc", "config", "cert"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(dir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	sh := strings.NewReplacer("\r\n", "\n", ">/dev/console", ">>console", "/tmp/", "./", "/sys/fs/cgroup/", "./cgroup/",
		"/etc/", "./etc/", "/usr/libexec/", "./usr/libexec/").Replace(script) + `
begin ogvm-test
identity
umask >umask
result=complete
`
	t.Setenv("CERTIFICATE", "own certificate")
	if _, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", ""); err != nil {
		t.Fatal(err)
	}
	// The firmware writes the files again from its configuration.
	const want = `{"certificate": "own certificate", "private_key": "own key"}`
	if got, err := os.ReadFile(filepath.Join(dir, "configuration")); err != nil || string(got) != want {
		t.Fatalf("configuration: %s, %v, not %s", got, err, want)
	}
	if umask, err := os.ReadFile(filepath.Join(dir, "key.umask")); err != nil || string(umask) != "0077\n" {
		t.Fatalf("umask of the HTTPS key: %q, %v", umask, err)
	}
	if umask, err := os.ReadFile(filepath.Join(dir, "umask")); err != nil || string(umask) != "0022\n" {
		t.Fatalf("umask after the certificate: %q, %v", umask, err)
	}
	for name, want := range map[string]os.FileMode{"default.key.pem": 0o600, "default.cert.pem": 0o644} {
		if info, err := os.Stat(filepath.Join(dir, "etc", "config", "cert", name)); err != nil {
			t.Fatal(err)
		} else if info.Mode().Perm() != want {
			t.Fatalf("%s: %v, not %v", name, info.Mode(), want)
		}
	}

	// Without its own certificate there, a clone isn't set up.
	t.Setenv("CERTIFICATE", "another certificate")
	if _, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", ""); err == nil {
		t.Fatal("the setup went on without the certificate in the configuration")
	}
	const failed = "\nogvm-test failed saving the HTTPS certificate in the configuration: ValueError: commit returned zero\n"
	if console, err := os.ReadFile(filepath.Join(dir, "console")); err != nil || !strings.HasSuffix(string(console), failed) {
		t.Fatalf("console: %q, %v", console, err)
	}
}

func TestReport(t *testing.T) {
	// The reason leaves out ogcli's help and, of a Python traceback, all but
	// the exception. Until the result, ogconfig-srv.service has more CPU
	// weight where it had the default, and only that is put back.
	shares := filepath.Join("cgroup", "cpu", "system.slice", "ogconfig-srv.service", "cpu.shares")
	weight := filepath.Join("cgroup", "system.slice", "ogconfig-srv.service", "cpu.weight")
	const help = "Type 'ogcli help system/hostname' for examples specific to this entity.\n"
	// How ogcli import crashes, shortened.
	const crash = "running import\nTraceback (most recent call last):\n" +
		"  File \"/usr/bin/ogcli\", line 3, in <module>\n    exit(ogcli.main())\n         ^^^^^^^^^^^^\n"
	const exception = "ogshared.rest_exceptions.RestStatusError: {'error': {}}"
	for i, tc := range []struct {
		shares, weight, output, reason, during string
	}{
		{"1024", "100", "  error={}\n" + help, "error={}", "10001\n1001\n"},
		{"10001", "50", "Invalid value for hostname\n" + help, "Invalid value for hostname", "10001\n50\n"},
		// Also where CRs leave blank lines in the traceback.
		{"1024", "100", strings.ReplaceAll(crash+exception+"\n", "\n", "\r\n"), exception, "10001\n1001\n"},
	} {
		dir := t.TempDir()
		for path, value := range map[string]string{shares: tc.shares + "\n", weight: tc.weight + "\n", "ogcli.out": tc.output} {
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(path)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, path), []byte(value), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		sh := strings.NewReplacer("\r\n", "\n", ">/dev/console", ">>console", "/tmp/", "./", "/sys/fs/cgroup/", "./cgroup/").Replace(script) + `
ogcli() {
	cat "$shares" "$weight" >weights
	cat ogcli.out >&2
	return 1
}
begin ogvm-test
run 'setting the hostname' ogcli update system/hostname 'hostname="og1"'
finish
`
		if _, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", ""); err == nil {
			t.Fatal("script succeeded")
		}
		for path, want := range map[string]string{
			"console": "\nogvm-test started\n\nogvm-test failed setting the hostname: " + tc.reason + "\n",
			"weights": tc.during,
			shares:    tc.shares + "\n",
			weight:    tc.weight + "\n",
		} {
			if got, err := os.ReadFile(filepath.Join(dir, path)); err != nil || string(got) != want {
				t.Errorf("case %d: %s: %q, %v; want %q", i, path, got, err, want)
			}
		}
	}
}

func TestReason(t *testing.T) {
	// The secrets in these errors, as from ogcli import, begin with Blue.
	const (
		failed = "import failed with the following error(s):\n"
		error1 = "Error detected during IMPORT operation when attempting to validate the contents. "
		help   = "Type 'ogcli help users' for examples specific to this entity.\nrunning import\n"
	)
	var many strings.Builder
	for i := range 40 {
		fmt.Fprintf(&many, "* Error: '10.1.1.%d' is not a valid network address\n", 300+i)
	}
	for _, tc := range []struct{ name, output, want string }{
		{"a password without quotes", failed + "Failed to parse user-supplied record: line 2, near column 29: ^^^lue-4711\n^^^, Failed to parse key for value: Blue-4711\n" + help,
			"Failed to parse user-supplied record: line 2, near column 29; Failed to parse key for value; see ogcli help users"},
		{"a missing quote", failed + "Failed to parse user-supplied record: line 3, near column 26: ^^^=\"Blue^^^, 1^^^, Missing = or invalid value\n" + help,
			"Failed to parse user-supplied record: line 3, near column 26; Missing = or invalid value; see ogcli help users"},
		{"lines of the config", failed + error1 + "ogcli command didn't have a heredoc.\n     |\n   1 | # Blue\n   2 | ogcli update services/snmpd 'rocommunity=\"Blue\"'\n" +
			"     | ^^^^^\n     | Must be:\n     | ogcli update services/snmpd 'rocommunity=\"Blue\"' <<'END'\n     |    field=value\n     | END\n",
			error1 + "ogcli command didn't have a heredoc.; line 2; The line must end with <<'END'"},
		{"text outside a command", failed + error1 + "'users[1].password=\"Blue-4711\"' is not a valid import command!\n     |\n   6 | users[1].password=\"Blue-4711\"\n     | ^^^\n     | Should be ogcli\n" +
			error1 + "Disallowed variable \"Blue4711\" declared.\n",
			error1 + "Not a valid import command!; line 6; Should be ogcli; " + error1 + "Disallowed variable declared."},
		{"values", failed + "  Error:  \"-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnBlue\n-----END OPENSSH PRIVATE KEY-----\" is not a valid SSH key\n" +
			"  Error:  'Blue-4711' is not in the list of allowed values\n  Error:  'radiuslocal' is not in the list of allowed values\n" +
			"  Error:  '" + strings.Repeat("radiuslocal", 75) + "' is not a valid network address\n" +
			"  Error:  Required field 'priv_protocol' was not provided in the request\n* Error: Password complexity failure: The password contains less than 1 digits.\n" + help,
			"Error: a value is not a valid SSH key; Error: a value is not in the list of allowed values; Error:  'radiuslocal' is not in the list of allowed values; Error: a value is not a valid network address; " +
				"Error:  Required field 'priv_protocol' was not provided in the request; * Error: Password complexity failure: The password contains less than 1 digits.; see ogcli help users"},
		{"an exception", "Traceback (most recent call last):\n  File \"/usr/bin/ogcli\", line 3, in <module>\nValueError: invalid literal for int() with base 10: 'Blue'\n{password=Blue}\n$6$Blue$x\n", "ValueError"},
		{"many errors", failed + many.String(), "* Error: '10.1.1.300' is not a valid network address" + strings.Repeat("; * Error: '10.1.1.300' is not a valid network address", 12) + "; and 27 more lines"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sh := strings.NewReplacer("\r\n", "\n", ">/dev/console", ">>console", "/tmp/", "./").Replace(script) + `
begin ogvm-test
run 'applying the startup config' sh -c 'cat ogcli.out >&2; exit 1'
`
			if err := os.WriteFile(filepath.Join(dir, "ogcli.out"), []byte(tc.output), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply", ""); err == nil {
				t.Fatal("script succeeded")
			}
			got, err := os.ReadFile(filepath.Join(dir, "console"))
			got = regexp.MustCompile(`10\.1\.1\.3\d\d`).ReplaceAll(got, []byte("10.1.1.300"))
			if want := "\nogvm-test started\n\nogvm-test failed applying the startup config: " + tc.want + "\n"; err != nil || string(got) != want {
				t.Fatalf("got  %s, %v\nwant %s", got, err, want)
			}
		})
	}
}

func TestLastAsHostname(t *testing.T) {
	first, later := Observe("", true), Observe("", false)
	for _, w := range []*Watch{first, later} {
		_, _ = w.Write([]byte("Last login: "))
	}
	if len(first.Prompt) != 0 || len(later.Prompt) != 1 {
		t.Fatal("only the later boot could be prompting as Last")
	}
}

func TestObserve(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    Result
	}{
		{"factory", Result{Factory: true}},
		{"complete", Result{}},
		{"failed setting net1: invalid address", Result{Failure: "setting net1: invalid address"}},
	} {
		t.Run(tc.message, func(t *testing.T) {
			w := Observe("1234", true)
			feed := func(text string) {
				for i := range len(text) {
					_, _ = w.Write([]byte{text[i]})
				}
			}
			feed("Last login: yesterday\r\nogvm-1234 complete\n")
			if len(w.Prompt)+len(w.Result)+len(w.Started) != 0 {
				t.Fatal("unrelated output signalled readiness")
			}
			feed("og1 login: ")
			if len(w.Prompt) != 1 {
				t.Fatal("missed unterminated login prompt")
			}
			<-w.Prompt
			feed("\r\nogvm-5678 complete\n+ echo ogvm-1234 complete\n")
			feed("ogvm-1234 started\r\nogvm-1234 " + tc.message + "\r\n")
			if len(w.Prompt) != 0 || len(w.Started) != 1 || len(w.Result) != 1 || <-w.Result != tc.want {
				t.Fatal("wrong setup notifications")
			}
			feed("ogvm-1234 complete\nog1 login: ")
			if len(w.Result) != 0 || len(w.Prompt) != 0 {
				t.Fatal("reported twice")
			}
		})
	}
}
