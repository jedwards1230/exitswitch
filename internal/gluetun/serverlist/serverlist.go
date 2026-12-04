// Package serverlist reads gluetun's server list file (servers.json) and
// computes which servers of a location exitswitch lets gluetun pick.
//
// gluetun's server filters only ever narrow a selection TO special servers
// (TOR_ONLY, SECURE_CORE_ONLY, FREE_ONLY, ...); none excludes them, so a plain
// country selection can land on a Tor, Secure Core or free-tier server. Its
// hostnames and names filters are ANDed with the countries and cities, so
// sending the hostnames (and, when needed, the server names) of the
// location's acceptable servers is the way to exclude the others. Names are
// needed because a Secure Core entry reuses the hostname of the server it
// exits through (it differs in server name and entry IPs), so a hostname
// alone would let gluetun pick it.
//
// Matching mirrors gluetun v3.41.3 (internal/provider/utils/filtering.go):
// the VPN type must be equal, the *_only toggles require their flag, and
// countries, cities, hostnames and names are compared case-insensitively, an
// empty filter list matching everything.
package serverlist

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// MaxFileSize bounds the server list file Load accepts. gluetun's file for
// all providers is a few MiB.
const MaxFileSize = 64 << 20

// ErrProviderNotFound is returned by Load when the file has no entry for the
// provider.
var ErrProviderNotFound = errors.New("provider not found in the server list")

// Flags are the boolean server properties gluetun's list records. A field
// absent from the file is false.
type Flags struct {
	Tor         bool `json:"tor"`
	SecureCore  bool `json:"secure_core"`
	Free        bool `json:"free"`
	Premium     bool `json:"premium"`
	Stream      bool `json:"stream"`
	PortForward bool `json:"port_forward"`
	Owned       bool `json:"owned"`
	MultiHop    bool `json:"multihop"`
}

// hasAll reports whether f has every flag set in want.
func (f Flags) hasAll(want Flags) bool {
	return (!want.Tor || f.Tor) && (!want.SecureCore || f.SecureCore) &&
		(!want.Free || f.Free) && (!want.Premium || f.Premium) &&
		(!want.Stream || f.Stream) && (!want.PortForward || f.PortForward) &&
		(!want.Owned || f.Owned) && (!want.MultiHop || f.MultiHop)
}

// hasAny reports whether f has any flag set in other.
func (f Flags) hasAny(other Flags) bool {
	return (other.Tor && f.Tor) || (other.SecureCore && f.SecureCore) ||
		(other.Free && f.Free) || (other.Premium && f.Premium) ||
		(other.Stream && f.Stream) || (other.PortForward && f.PortForward) ||
		(other.Owned && f.Owned) || (other.MultiHop && f.MultiHop)
}

// Server is the part of a server list entry exitswitch reads. IPs, keys and
// the remaining fields are not decoded.
type Server struct {
	VPN        string `json:"vpn"`
	Country    string `json:"country"`
	City       string `json:"city"`
	Hostname   string `json:"hostname"`
	ServerName string `json:"server_name"`
	Flags
}

// Load reads gluetun's server list at path and returns the servers listed
// for provider (gluetun's provider name, matched case-insensitively). The
// file is a JSON object keyed by provider name; only the provider's entry is
// decoded. It must be a regular file of at most MaxFileSize bytes.
func Load(path, provider string) ([]Server, error) {
	clean := filepath.Clean(path)
	f, err := os.Open(clean)
	if err != nil {
		return nil, fmt.Errorf("reading server list: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("reading server list: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("reading server list: %s is not a regular file", clean)
	}
	if fi.Size() > MaxFileSize {
		return nil, fmt.Errorf("reading server list: %s is larger than %d bytes", clean, MaxFileSize)
	}
	servers, err := decode(io.LimitReader(f, MaxFileSize), provider)
	if err != nil {
		return nil, fmt.Errorf("server list %s: %w", clean, err)
	}
	return servers, nil
}

// decode streams the top-level object and decodes only provider's entry.
func decode(r io.Reader, provider string) ([]Server, error) {
	dec := json.NewDecoder(r)
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decoding: %w", err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("decoding: not a JSON object")
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decoding: %w", err)
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("decoding: unexpected token in object")
		}
		if !strings.EqualFold(key, provider) {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, fmt.Errorf("decoding %q: %w", key, err)
			}
			continue
		}
		var entry struct {
			Servers []Server `json:"servers"`
		}
		if err := dec.Decode(&entry); err != nil {
			return nil, fmt.Errorf("decoding %q: %w", key, err)
		}
		return entry.Servers, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrProviderNotFound, provider)
}

// Filter selects servers the way gluetun would for a location, minus the
// excluded kinds.
type Filter struct {
	// VPN is gluetun's VPN type ("wireguard" or "openvpn").
	VPN string
	// Countries and Cities are the location's; an empty list matches any.
	Countries []string
	Cities    []string
	// Require mirrors gluetun's *_only toggles: a server must have every
	// flag set here.
	Require Flags
	// Exclude drops a server that has any flag set here.
	Exclude Flags
}

// candidate reports whether gluetun could pick s for the location, given
// its VPN type and *_only toggles. A server without a hostname is never a
// candidate: the hostnames filter cannot select it.
func (f Filter) candidate(s Server) bool {
	return s.Hostname != "" &&
		strings.EqualFold(s.VPN, f.VPN) &&
		s.hasAll(f.Require) &&
		oneOf(s.Country, f.Countries) &&
		oneOf(s.City, f.Cities)
}

// Allowed is what restricts gluetun to the allowed servers: it ANDs both
// lists with the rest of its selection.
type Allowed struct {
	// Hostnames are the allowed servers' hostnames, sorted and de-duplicated
	// case-insensitively. Empty means no server is allowed.
	Hostnames []string
	// Names are the allowed servers' names, set only when an excluded
	// server shares a hostname with an allowed one (a Secure Core entry and
	// its exit server); nil otherwise.
	Names []string
}

// Select returns the hostnames, and names when hostnames alone are
// ambiguous, that let gluetun pick exactly the location's servers the filter
// does not exclude. Any excluded server that would still match both lists
// has its hostname withdrawn, so the result never lets one through.
func Select(servers []Server, f Filter) Allowed {
	var allowed, excluded []Server
	for _, s := range servers {
		switch {
		case !f.candidate(s):
		case s.hasAny(f.Exclude):
			excluded = append(excluded, s)
		default:
			allowed = append(allowed, s)
		}
	}
	hosts := keySet(allowed, func(s Server) string { return s.Hostname })
	ambiguous := false
	for _, x := range excluded {
		if _, ok := hosts[strings.ToLower(x.Hostname)]; ok {
			ambiguous = true
			break
		}
	}
	if !ambiguous {
		return Allowed{Hostnames: sortedValues(hosts)}
	}

	// gluetun's names filter drops a server without a name.
	named := allowed[:0:0]
	for _, s := range allowed {
		if s.ServerName != "" {
			named = append(named, s)
		}
	}
	hosts = keySet(named, func(s Server) string { return s.Hostname })
	names := keySet(named, func(s Server) string { return s.ServerName })
	for _, x := range excluded {
		// An unnamed server cannot pass the names filter.
		_, h := hosts[strings.ToLower(x.Hostname)]
		_, n := names[strings.ToLower(x.ServerName)]
		if h && n && x.ServerName != "" {
			delete(hosts, strings.ToLower(x.Hostname))
		}
	}
	// Keep only the names of servers whose hostname survived.
	kept := named[:0:0]
	for _, s := range named {
		if _, ok := hosts[strings.ToLower(s.Hostname)]; ok {
			kept = append(kept, s)
		}
	}
	if len(kept) == 0 {
		return Allowed{}
	}
	return Allowed{
		Hostnames: sortedValues(hosts),
		Names:     sortedValues(keySet(kept, func(s Server) string { return s.ServerName })),
	}
}

// keySet maps the lower-cased key of each server to its first spelling.
func keySet(servers []Server, key func(Server) string) map[string]string {
	m := make(map[string]string, len(servers))
	for _, s := range servers {
		k := key(s)
		if _, ok := m[strings.ToLower(k)]; !ok {
			m[strings.ToLower(k)] = k
		}
	}
	return m
}

func sortedValues(m map[string]string) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// oneOf is gluetun's filterByPossibilities, inverted: an empty choice list
// matches any value, else the value must equal a choice case-insensitively.
func oneOf(v string, choices []string) bool {
	if len(choices) == 0 {
		return true
	}
	for _, c := range choices {
		if strings.EqualFold(v, c) {
			return true
		}
	}
	return false
}
