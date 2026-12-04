package serverlist

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const fixture = "testdata/servers.json"

// defaultExclude is exitswitch's default: no Tor, Secure Core or free servers.
var defaultExclude = Flags{Tor: true, SecureCore: true, Free: true}

func TestLoad(t *testing.T) {
	servers, err := Load(fixture, "examplevpn")
	if err != nil {
		t.Fatal(err)
	}
	if len(servers) != 20 {
		t.Fatalf("got %d servers, want 20", len(servers))
	}
	tor := servers[2]
	if tor.Hostname != "nl-03-tor.example.net" || !tor.Tor || !tor.PortForward || tor.SecureCore || tor.VPN != "wireguard" {
		t.Errorf("tor server = %+v", tor)
	}
	if s := servers[3]; !s.SecureCore || s.Tor || s.ServerName != "CH-NL#1" || s.Hostname != "nl-02.example.net" {
		t.Errorf("secure core server = %+v", s)
	}

	// The provider key is matched case-insensitively and other providers
	// are skipped, before or after it.
	other, err := Load(fixture, "OtherVPN")
	if err != nil || len(other) != 1 || other[0].Hostname != "nl-1.other.example" {
		t.Errorf("Load(othervpn) = %+v, %v", other, err)
	}
}

func TestLoadErrors(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	tests := []struct {
		name     string
		path     string
		provider string
		want     string
	}{
		{"missing file", filepath.Join(dir, "nope.json"), "examplevpn", "no such file"},
		{"directory", dir, "examplevpn", "not a regular file"},
		{"unknown provider", fixture, "nosuchvpn", "provider not found"},
		{"not an object", write("array.json", `[1,2]`), "examplevpn", "not a JSON object"},
		{"truncated", write("trunc.json", `{"version":1,"examplevpn":{"servers":[{"vpn":`), "examplevpn", "decoding"},
		{"bad sibling", write("sibling.json", `{"a":{"servers":[}`), "examplevpn", "decoding"},
		{"empty", write("empty.json", ``), "examplevpn", "decoding"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(tc.path, tc.provider)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	if _, err := Load(fixture, "nosuchvpn"); !errors.Is(err, ErrProviderNotFound) {
		t.Errorf("unknown provider error = %v, want ErrProviderNotFound", err)
	}
}

func TestSelect(t *testing.T) {
	servers, err := Load(fixture, "examplevpn")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		f    Filter
		want Allowed
	}{
		{
			name: "tor, secure core and free are excluded; a secure core entry sharing a hostname adds names",
			f:    Filter{VPN: "wireguard", Countries: []string{"Netherlands"}, Exclude: defaultExclude},
			want: Allowed{
				Hostnames: []string{"nl-01.example.net", "nl-02.example.net"},
				Names:     []string{"NL#1", "NL#2"},
			},
		},
		{
			name: "no exclusions keeps every kind but not servers without a hostname, and needs no names",
			f:    Filter{VPN: "wireguard", Countries: []string{"Netherlands"}},
			want: Allowed{Hostnames: []string{"nl-01.example.net", "nl-02.example.net", "nl-03-tor.example.net", "nl-free-01.example.net"}},
		},
		{
			name: "only tor excluded: its hostname is not shared, so no names",
			f:    Filter{VPN: "wireguard", Countries: []string{"Netherlands"}, Exclude: Flags{Tor: true}},
			want: Allowed{Hostnames: []string{"nl-01.example.net", "nl-02.example.net", "nl-free-01.example.net"}},
		},
		{
			name: "VPN type must match",
			f:    Filter{VPN: "openvpn", Countries: []string{"Netherlands"}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"nl-01.example.net", "nl-06.example.net"}},
		},
		{
			name: "countries and cities compare case-insensitively and hostnames dedupe",
			f:    Filter{VPN: "wireguard", Countries: []string{"JAPAN"}, Cities: []string{"Tokyo"}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"jp-01.example.net"}},
		},
		{
			name: "no city matches every city of the country",
			f:    Filter{VPN: "wireguard", Countries: []string{"japan"}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"jp-01.example.net", "jp-02.example.net"}},
		},
		{
			name: "several countries",
			f:    Filter{VPN: "wireguard", Countries: []string{"Japan", "Netherlands"}, Cities: []string{"Osaka", "Amsterdam"}, Exclude: defaultExclude},
			want: Allowed{
				Hostnames: []string{"jp-02.example.net", "nl-01.example.net", "nl-02.example.net"},
				Names:     []string{"JP#2", "NL#1", "NL#2"},
			},
		},
		{
			name: "an excluded server matching both a hostname and a name withdraws that hostname",
			f:    Filter{VPN: "wireguard", Countries: []string{"Sweden"}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"se-02.example.net"}, Names: []string{"SE#2"}},
		},
		{
			name: "with names needed, allowed servers without a name are dropped",
			f:    Filter{VPN: "wireguard", Countries: []string{"Norway"}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"no-02.example.net"}, Names: []string{"NO#2"}},
		},
		{
			name: "gluetun's port_forward_only toggle is honored",
			f:    Filter{VPN: "wireguard", Countries: []string{"Netherlands"}, Require: Flags{PortForward: true}, Exclude: defaultExclude},
			want: Allowed{Hostnames: []string{"nl-01.example.net"}},
		},
		{
			name: "a required kind that is also excluded leaves nothing",
			f:    Filter{VPN: "wireguard", Countries: []string{"Netherlands"}, Require: Flags{Tor: true}, Exclude: defaultExclude},
		},
		{
			name: "a location with only excluded servers leaves nothing",
			f:    Filter{VPN: "wireguard", Countries: []string{"Canada"}, Exclude: defaultExclude},
		},
		{
			name: "unknown country",
			f:    Filter{VPN: "wireguard", Countries: []string{"Atlantis"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Select(servers, tc.f)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Select = %+v\nwant     %+v", got, tc.want)
			}
			if leaked := pickable(servers, tc.f, got); len(leaked) > 0 {
				t.Errorf("gluetun could still pick excluded servers %v", leaked)
			}
		})
	}
}

// pickable mirrors gluetun's filter with the selected hostnames and names
// ANDed in and returns the excluded servers it would still let through.
func pickable(servers []Server, f Filter, a Allowed) []string {
	var leaked []string
	for _, s := range servers {
		if !f.candidate(s) || !s.hasAny(f.Exclude) || len(a.Hostnames) == 0 {
			continue
		}
		if oneOf(s.Hostname, a.Hostnames) && oneOf(s.ServerName, a.Names) {
			leaked = append(leaked, s.ServerName)
		}
	}
	return leaked
}
