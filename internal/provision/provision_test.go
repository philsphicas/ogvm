package provision

import (
	"bytes"
	"os"
	"path/filepath"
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
	// A rollback can end the whole script rather than just the command.
	for _, stop := range []string{"return 1", "exit 0"} {
		t.Run(stop, func(t *testing.T) {
			dir := t.TempDir()
			sh := strings.NewReplacer("\r\n", "\n", "/dev/console", "console", "/tmp/", "./").Replace(script)
			sh += `
ogcli() {
	printf 'Running import\rhashed_password="hidden"\nInvalid value for enabled\nRollback successful\n'
	` + stop + `
}
begin ogvm-test
run 'the firmware refused the startup config' ogcli --no-color import ./startup-config.cfg
finish
`
			_, err := tool.RunIn(t.Context(), dir, strings.NewReader(sh), 0, "sh", "-s", "apply")
			if (err != nil) != (stop == "return 1") {
				t.Fatalf("script: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "console"))
			if err != nil || strings.TrimSpace(string(got)) != "ogvm-test failed the firmware refused the startup config: Invalid value for enabled" {
				t.Fatalf("console: %q, %v", got, err)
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
