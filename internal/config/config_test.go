package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseDefaults(t *testing.T) {
	s, warnings, err := Parse(map[string]string{}, false)
	if err != nil || len(warnings) != 0 {
		t.Fatal(err, warnings)
	}
	if s.RootPassword != DefaultRootPassword || s.OptOut || s.CPUs != 0 || s.MemoryMiB != 0 {
		t.Fatalf("%+v", s)
	}
}

func TestParse(t *testing.T) {
	s, _, err := Parse(map[string]string{EnvModel: "OM2248-10G", EnvFirmware: "/fw.raucb", EnvRootPassword: "Secret123",
		EnvHostname: "lab-og1", EnvCPUs: "2", EnvMemory: "4096"}, false)
	if err != nil {
		t.Fatal(err)
	}
	want := Settings{Model: "OM2248-10G", Firmware: "/fw.raucb", RootPassword: "Secret123", Hostname: "lab-og1", CPUs: 2, MemoryMiB: 4096}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got %+v, want %+v", s, want)
	}
}

func TestEmptyPasswordOptsOut(t *testing.T) {
	s, _, err := Parse(map[string]string{EnvRootPassword: ""}, false)
	if err != nil || !s.OptOut || s.RootPassword != "" {
		t.Fatalf("%+v, %v", s, err)
	}
}

func TestGoldenMake(t *testing.T) {
	for _, env := range []map[string]string{{EnvGoldenMake: "1"}, {EnvGoldenMake: "1", EnvRootPassword: ""}} {
		s, _, err := Parse(env, false)
		if err != nil || !s.GoldenMake || !s.OptOut || s.RootPassword != "" {
			t.Fatalf("%v: %+v, %v", env, s, err)
		}
	}
	// A golden image is provisioned with nothing.
	for name, env := range map[string]map[string]string{
		"value":          {EnvGoldenMake: "yes"},
		"password":       {EnvGoldenMake: "1", EnvRootPassword: "Opengear1"},
		"hostname":       {EnvGoldenMake: "1", EnvHostname: "og1"},
		"startup config": {EnvGoldenMake: "1", EnvStartupConfig: "x"},
		"address":        {EnvGoldenMake: "1", "OGVM_NET1_ADDR": "10.0.1.2/24"},
		"gateway":        {EnvGoldenMake: "1", "OGVM_NET1_GATEWAY": "10.0.1.1"},
	} {
		if _, _, err := Parse(env, false); err == nil || !strings.Contains(err.Error(), EnvGoldenMake) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestGolden(t *testing.T) {
	if s, _, err := Parse(map[string]string{EnvGolden: "/golden/"}, false); err != nil || s.Golden != "/golden" {
		t.Fatalf("%+v, %v", s, err)
	}
	for name, env := range map[string]map[string]string{
		"relative":    {EnvGolden: "golden"},
		"dot dot":     {EnvGolden: "/lab/current/../golden"},
		"golden make": {EnvGolden: "/golden", EnvGoldenMake: "1"},
	} {
		if _, _, err := Parse(env, false); err == nil || !strings.Contains(err.Error(), EnvGolden) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCheckProvisioning(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"control character": {EnvRootPassword: "a\nb"},
		"long password":     {EnvRootPassword: strings.Repeat("x", 129)},
		"bad hostname":      {EnvHostname: "-og1"},
		"dotted hostname":   {EnvHostname: "og1.lab"},
	} {
		s, _, err := Parse(env, false)
		if err != nil {
			t.Fatalf("%s: Parse: %v", name, err)
		}
		if s.CheckProvisioning() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for _, env := range []map[string]string{{}, {EnvRootPassword: ""}, {EnvHostname: ""}, {EnvHostname: "og-1"},
		{EnvRootPassword: "", EnvHostname: "og1.lab"}} {
		s, _, _ := Parse(env, false)
		if err := s.CheckProvisioning(); err != nil {
			t.Errorf("%v: %v", env, err)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for name, env := range map[string]map[string]string{
		"zero CPUs":         {EnvCPUs: "0"},
		"CPUs not a number": {EnvCPUs: "two"},
		"memory with unit":  {EnvMemory: "4G"},
		"leading zero":      {EnvMemory: "04096"},
	} {
		if _, _, err := Parse(env, false); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestCheckWarnings(t *testing.T) {
	warnings := Check(map[string]string{
		EnvModel: "x", "OGVM_MOD": "x", "OGVM_INITIAL_ROOT_PASSWORD": "x", "OGVM_NET1_LINK": "x", "OGVM_NET2_LNK": "x",
		"OGVM_SOMETHING_ELSE": "x", "PATH": "/bin",
	})
	want := []string{
		"OGVM_INITIAL_ROOT_PASSWORD is not used: use OGVM_ROOT_PASSWORD",
		"OGVM_MOD is not an ogvm variable; did you mean OGVM_MODEL?",
		"OGVM_NET2_LNK is not an ogvm variable; did you mean OGVM_NET2_LINK?",
		"OGVM_SOMETHING_ELSE is not an ogvm variable",
	}
	if strings.Join(warnings, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(warnings, "\n"), strings.Join(want, "\n"))
	}
}

func TestDir(t *testing.T) {
	wd, _ := os.Getwd()
	for _, tc := range []struct {
		arg         string
		env         map[string]string
		inContainer bool
		want        string
	}{
		{"/vm/a", map[string]string{EnvDir: "/vm/b"}, true, "/vm/a"},
		{"", map[string]string{EnvDir: "/vm/b"}, true, "/vm/b"},
		{"", nil, true, "/data"},
		{"", nil, false, wd},
		{"rel", nil, false, filepath.Join(wd, "rel")},
	} {
		got, err := Dir(tc.arg, tc.env, tc.inContainer)
		if err != nil || got != tc.want {
			t.Errorf("Dir(%q, %v, %v) = %q, %v; want %q", tc.arg, tc.env, tc.inContainer, got, err, tc.want)
		}
	}
	if _, err := Dir("/", nil, false); err == nil {
		t.Error("/ accepted")
	}
}

func TestNodeAndGuestHostname(t *testing.T) {
	name, _ := NodeName(map[string]string{clabNodeName: "og1"}, true, "/data")
	if name != "og1" {
		t.Fatalf("containerlab node name: %q", name)
	}
	if name, _ := NodeName(nil, false, "/labs/og2"); name != "og2" {
		t.Fatalf("native node name: %q", name)
	}
	for _, bad := range []string{"..", "../etc", "a/b"} {
		if _, err := NodeName(map[string]string{clabNodeName: bad}, true, "/data"); err == nil {
			t.Errorf("node name %q accepted", bad)
		}
	}
	if h, err := (Settings{}).GuestHostname("og2"); err != nil || h != "og2" {
		t.Fatal(h, err)
	}
	if h, err := (Settings{Hostname: "x1"}).GuestHostname("not valid"); err != nil || h != "x1" {
		t.Fatal(h, err)
	}
	if _, err := (Settings{}).GuestHostname("my vm"); err == nil || !strings.Contains(err.Error(), EnvHostname) {
		t.Fatalf("an invalid node name needs OGVM_HOSTNAME: %v", err)
	}
}

func TestLoadStartupConfig(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "startup.cfg")
	config := "ogcli update services/lldp <<'END'\n  enabled=true\nEND\n"
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.cfg")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{config, file, link} {
		got, err := Settings{StartupConfig: value}.LoadStartupConfig(1024)
		if err != nil || string(got) != config {
			t.Fatalf("%q: got %q, %v", value, got, err)
		}
	}
	if got, err := (Settings{}).LoadStartupConfig(1024); got != nil || err != nil {
		t.Fatalf("unset: got %q, %v", got, err)
	}
	for _, name := range []string{"empty", "blank", "binary"} {
		content := map[string]string{"empty": "", "blank": " \n", "binary": "a\x00b\n"}[name]
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for value, want := range map[string]string{
		filepath.Join(dir, "missing"): "a path, since it has no line break",
		filepath.Join(dir, "empty"):   "non-empty",
		filepath.Join(dir, "blank"):   "is blank",
		filepath.Join(dir, "binary"):  "is not text",
		dir:                           "regular file",
		"\n\n":                        "is blank",
		strings.Repeat("x\n", 600):    "more than 1024",
	} {
		if _, err := (Settings{StartupConfig: value}).LoadStartupConfig(1024); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.20q: got %v, want %q", value, err, want)
		}
	}
}

func TestCheckStartupConfig(t *testing.T) {
	export := "VERSION=\"25.11.9\"\nSKU=\"OM2248-10G\"\nogcli --secrets=obfuscate merge users <<'END'\nSKU=\"OM2216\"\nEND\n"
	if err := CheckStartupConfig([]byte(export), "OM2248-10G", "25.11.9"); err != nil {
		t.Fatal(err)
	}
	if err := CheckStartupConfig([]byte(export), "OM2248-10G", ""); err != nil {
		t.Fatalf("an unknown version: %v", err)
	}
	if err := CheckStartupConfig([]byte(export), "OM2248-10G-US", "25.11.9"); err == nil || !strings.Contains(err.Error(), "is for a OM2248-10G (its SKU line), but this VM is a OM2248-10G-US") {
		t.Fatalf("another SKU: %v", err)
	}
	if err := CheckStartupConfig([]byte(" VERSION=\"25.11.8\" \r\n"+export), "OM2248-10G", "25.11.9"); err == nil || !strings.Contains(err.Error(), "firmware 25.11.8") {
		t.Fatalf("another version: %v", err)
	}
}
