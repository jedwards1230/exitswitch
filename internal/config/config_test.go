package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const validYAML = `listen: "127.0.0.1:8080"
opsListen: "0.0.0.0:9090"
gluetun:
  url: "http://127.0.0.1:8000/"
stateFile: "/var/lib/exitswitch/state.json"
auth:
  identityHeader: Tailscale-User-Login
  allow: [" alice "]
default: nl
locations:
  - id: nl
    label: Netherlands
    countries: ["Netherlands"]
    cities: []
  - id: jp
    countries: ["Japan"]
    cities: ["Tokyo"]
`

func TestParseValid(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if c.Gluetun.URL != "http://127.0.0.1:8000" {
		t.Errorf("gluetun.url = %q, want the trailing slash trimmed", c.Gluetun.URL)
	}
	if c.Auth.Allow[0] != "alice" {
		t.Errorf("allow = %q, want trimmed", c.Auth.Allow)
	}
	jp, ok := c.Location("jp")
	if !ok || jp.Label != "jp" {
		t.Errorf("jp = %+v, want label defaulted to the id", jp)
	}
	if !reflect.DeepEqual(c.IDs(), []string{"nl", "jp"}) {
		t.Errorf("IDs = %v", c.IDs())
	}
}

func TestParseDefaultsGluetunURL(t *testing.T) {
	c, err := Parse([]byte("listen: 127.0.0.1:8080\ndefault: nl\nlocations:\n  - id: nl\n    countries: [Netherlands]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Gluetun.URL != DefaultGluetunURL {
		t.Errorf("gluetun.url = %q, want %q", c.Gluetun.URL, DefaultGluetunURL)
	}
}

func TestParseInvalid(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(string) string
		wantErr string
	}{
		{"empty document", func(string) string { return "" }, "config is empty"},
		{"unknown key", func(s string) string { return s + "extra: 1\n" }, "field extra not found"},
		{"listen missing", func(s string) string { return strings.Replace(s, `listen: "127.0.0.1:8080"`, "", 1) }, "listen is required"},
		{"listen without port", func(s string) string { return strings.Replace(s, `"127.0.0.1:8080"`, `"127.0.0.1"`, 1) }, "listen"},
		{"opsListen equals listen", func(s string) string { return strings.Replace(s, `"0.0.0.0:9090"`, `"127.0.0.1:8080"`, 1) }, "opsListen must differ"},
		{"gluetun url scheme", func(s string) string { return strings.Replace(s, "http://127.0.0.1:8000/", "ftp://x", 1) }, "must use http or https"},
		{"gluetun url query", func(s string) string { return strings.Replace(s, "8000/", "8000/?api_key=x", 1) }, "must not contain"},
		{"bad identity header", func(s string) string { return strings.Replace(s, "Tailscale-User-Login", "Bad Header", 1) }, "not a valid header name"},
		{"empty allow entry", func(s string) string { return strings.Replace(s, `" alice "`, `""`, 1) }, "auth.allow[0] is empty"},
		{"no identity header on a wildcard listen", func(s string) string {
			s = strings.Replace(s, "  identityHeader: Tailscale-User-Login\n", "", 1)
			return strings.Replace(s, `"127.0.0.1:8080"`, `":8080"`, 1)
		}, "not a loopback address"},
		{"uppercase id", func(s string) string { return strings.Replace(s, "id: jp", "id: JP", 1) }, "must match"},
		{"id with a slash", func(s string) string { return strings.Replace(s, "id: jp", "id: j/p", 1) }, "must match"},
		{"id too long", func(s string) string { return strings.Replace(s, "id: jp", "id: "+strings.Repeat("a", 33), 1) }, "must match"},
		{"duplicate id", func(s string) string { return strings.Replace(s, "id: jp", "id: nl", 1) }, "duplicated"},
		{"no countries", func(s string) string { return strings.Replace(s, `countries: ["Japan"]`, "countries: []", 1) }, "at least one country"},
		{"blank country", func(s string) string { return strings.Replace(s, `["Japan"]`, `[" "]`, 1) }, "countries[0] is empty"},
		{"blank city", func(s string) string { return strings.Replace(s, `["Tokyo"]`, `[""]`, 1) }, "cities[0] is empty"},
		{"default missing", func(s string) string { return strings.Replace(s, "default: nl", "", 1) }, "default is required"},
		{"default unknown", func(s string) string { return strings.Replace(s, "default: nl", "default: se", 1) }, `default "se" is not a configured location`},
		{"no locations", func(s string) string { return s[:strings.Index(s, "locations:")] + "locations: []\n" }, "locations must not be empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.edit(validYAML)))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Parse error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

func TestMismatchRetries(t *testing.T) {
	base := "listen: 127.0.0.1:8080\ndefault: nl\nlocations:\n  - id: nl\n    countries: [Netherlands]\n"
	tests := []struct {
		name    string
		extra   string
		want    int
		wantErr string
	}{
		{name: "absent uses the default", want: DefaultMismatchRetries},
		{name: "empty swap section uses the default", extra: "swap: {}\n", want: DefaultMismatchRetries},
		{name: "zero disables retries", extra: "swap:\n  mismatchRetries: 0\n", want: 0},
		{name: "explicit value", extra: "swap:\n  mismatchRetries: 5\n", want: 5},
		{name: "maximum", extra: "swap:\n  mismatchRetries: 10\n", want: 10},
		{name: "negative", extra: "swap:\n  mismatchRetries: -1\n", wantErr: "swap.mismatchRetries -1 must be between 0 and 10"},
		{name: "above maximum", extra: "swap:\n  mismatchRetries: 11\n", wantErr: "must be between 0 and 10"},
		{name: "not an integer", extra: "swap:\n  mismatchRetries: two\n", wantErr: "cannot unmarshal"},
		{name: "unknown swap key", extra: "swap:\n  retries: 1\n", wantErr: "field retries not found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Parse([]byte(base + tc.extra))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Parse error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.MismatchRetries(); got != tc.want {
				t.Errorf("MismatchRetries = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestExclusions(t *testing.T) {
	base := "listen: 127.0.0.1:8080\ndefault: nl\nlocations:\n  - id: nl\n    countries: [Netherlands]\n"
	tests := []struct {
		name    string
		extra   string
		want    Exclusions
		wantErr string
	}{
		{name: "absent excludes every kind", want: Exclusions{Tor: true, SecureCore: true, Free: true}},
		{name: "empty exclude section keeps the defaults", extra: "swap:\n  exclude: {}\n", want: Exclusions{Tor: true, SecureCore: true, Free: true}},
		{name: "each kind can be allowed", extra: "swap:\n  exclude:\n    secureCore: false\n    free: false\n", want: Exclusions{Tor: true}},
		{name: "everything allowed", extra: "swap:\n  exclude: {tor: false, secureCore: false, free: false}\n", want: Exclusions{}},
		{name: "explicit true", extra: "swap:\n  exclude:\n    tor: true\n", want: Exclusions{Tor: true, SecureCore: true, Free: true}},
		{name: "unknown kind", extra: "swap:\n  exclude:\n    stream: true\n", wantErr: "field stream not found"},
		{name: "not a boolean", extra: "swap:\n  exclude:\n    tor: maybe\n", wantErr: "cannot unmarshal"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Parse([]byte(base + tc.extra))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Parse error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.Exclusions(); got != tc.want {
				t.Errorf("Exclusions = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestServersFile(t *testing.T) {
	c, err := Parse([]byte(validYAML))
	if err != nil || c.Gluetun.ServersFile != "" {
		t.Fatalf("absent serversFile = %q (%v), want empty (filtering off)", c.Gluetun.ServersFile, err)
	}
	c, err = Parse([]byte(strings.Replace(validYAML, `url: "http://127.0.0.1:8000/"`, "url: \"http://127.0.0.1:8000/\"\n  serversFile: \" /gluetun/servers.json \"", 1)))
	if err != nil || c.Gluetun.ServersFile != "/gluetun/servers.json" {
		t.Fatalf("serversFile = %q (%v), want it trimmed", c.Gluetun.ServersFile, err)
	}
}

func TestIsLoopback(t *testing.T) {
	tests := map[string]bool{
		"127.0.0.1:8080": true,
		"127.1.2.3:8080": true,
		"[::1]:8080":     true,
		"localhost:8080": true,
		"LOCALHOST:8080": true,
		":8080":          false,
		"0.0.0.0:8080":   false,
		"[::]:8080":      false,
		"10.0.0.5:8080":  false,
		"example:8080":   false,
		"127.0.0.1":      false,
	}
	for addr, want := range tests {
		if got := IsLoopback(addr); got != want {
			t.Errorf("IsLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestLocationMatches(t *testing.T) {
	loc := Location{ID: "jp", Countries: []string{"Japan"}, Cities: []string{"Tokyo"}}
	none := Location{ID: "nl", Countries: []string{"Netherlands"}}
	tests := []struct {
		name              string
		loc               Location
		countries, cities []string
		want              bool
	}{
		{"exact", loc, []string{"Japan"}, []string{"Tokyo"}, true},
		{"case-insensitive", loc, []string{"JAPAN"}, []string{"tokyo"}, true},
		{"city differs", loc, []string{"Japan"}, []string{"Osaka"}, false},
		{"gluetun has no city", loc, []string{"Japan"}, nil, false},
		{"extra country", loc, []string{"Japan", "Canada"}, []string{"Tokyo"}, false},
		{"nil and empty cities are equal", none, []string{"Netherlands"}, []string{}, true},
		{"gluetun has a stale city", none, []string{"Netherlands"}, []string{"Amsterdam"}, false},
		{"order and duplicates ignored", Location{Countries: []string{"Sweden", "Canada"}}, []string{"canada", "sweden", "Canada"}, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.loc.Matches(tc.countries, tc.cities); got != tc.want {
				t.Errorf("Matches = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAllowed(t *testing.T) {
	c := &Config{}
	if !c.Allowed("anyone") {
		t.Error("an empty allow list must admit any login")
	}
	c.Auth.Allow = []string{"Alice", "kate"}
	tests := map[string]bool{
		"alice":          true,
		"ALICE":          true,
		"Kate":           true,
		"bob":            false,
		"alice ":         false,
		"\u212Aate":      false, // Kelvin sign folds to "k" under Unicode rules
		"\u212A" + "ATE": false,
	}
	for login, want := range tests {
		if got := c.Allowed(login); got != want {
			t.Errorf("Allowed(%q) = %v, want %v", login, got, want)
		}
	}
}

func TestHostIsLoopback(t *testing.T) {
	tests := map[string]bool{
		"127.0.0.1:8080":             true,
		"127.0.0.1":                  true,
		"localhost:8080":             true,
		"localhost":                  true,
		"[::1]:8080":                 true,
		"[::1]":                      true,
		"":                           false,
		"rebind.attacker.example":    false,
		"attacker.example:8080":      false,
		"localhost.attacker.example": false,
		"0.0.0.0:8080":               false,
		"10.0.0.5":                   false,
	}
	for host, want := range tests {
		if got := HostIsLoopback(host); got != want {
			t.Errorf("HostIsLoopback(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestRestartRequiredChanges(t *testing.T) {
	a, err := Parse([]byte(validYAML))
	if err != nil {
		t.Fatal(err)
	}
	b := *a
	b.Listen = "127.0.0.1:1"
	b.OpsListen = ""
	b.Gluetun.URL = "http://127.0.0.1:2"
	b.Gluetun.ServersFile = "/gluetun/servers.json"
	b.StateFile = ""
	b.Auth.IdentityHeader = "X-Other"
	b.Default = "jp"
	got := RestartRequiredChanges(a, &b)
	want := []string{"listen", "opsListen", "gluetun.url", "gluetun.serversFile", "stateFile", "auth.identityHeader"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("RestartRequiredChanges = %v, want %v", got, want)
	}
	eff := b.WithRestartFieldsFrom(a)
	if len(RestartRequiredChanges(a, eff)) != 0 || eff.Default != "jp" {
		t.Errorf("WithRestartFieldsFrom = %+v", eff)
	}
}

func TestLoadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(validYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	c, sum, err := LoadFile(path)
	if err != nil || c == nil || sum == ([32]byte{}) {
		t.Fatalf("LoadFile = %v, %x, %v", c, sum, err)
	}
	if _, _, err := LoadFile(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Error("LoadFile of a missing file should fail")
	}
	if _, _, err := LoadFile(dir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("LoadFile of a directory = %v", err)
	}
	big := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(big, make([]byte, MaxFileSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadFile(big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("LoadFile of an oversized file = %v", err)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	c, _, err := LoadFile(filepath.Join("..", "..", "examples", "config.yaml"))
	if err != nil {
		t.Fatalf("examples/config.yaml: %v", err)
	}
	if got := c.IDs(); !reflect.DeepEqual(got, []string{"nl", "jp", "ca", "se"}) {
		t.Errorf("example ids = %v", got)
	}
}
