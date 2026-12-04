// Package config loads and validates the exitswitch YAML configuration.
package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// DefaultGluetunURL is used when gluetun.url is empty.
const DefaultGluetunURL = "http://127.0.0.1:8000"

// MaxFileSize bounds the config file size accepted by LoadFile.
const MaxFileSize = 1 << 20

// Bounds and default for swap.mismatchRetries.
const (
	DefaultMismatchRetries = 2
	MaxMismatchRetries     = 10
)

var (
	idPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	headerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*$`)
)

// Config is the parsed configuration file.
type Config struct {
	// Listen is the UI + JSON API address. Restart required to change.
	Listen string `yaml:"listen"`
	// OpsListen serves /healthz, /readyz and /metrics; empty disables it.
	// Restart required to change.
	OpsListen string `yaml:"opsListen"`
	// Gluetun holds the gluetun control-server connection settings.
	Gluetun Gluetun `yaml:"gluetun"`
	// StateFile persists the last chosen location id; empty disables persistence.
	// Restart required to change.
	StateFile string `yaml:"stateFile"`
	// Auth configures identity-header authorization.
	Auth Auth `yaml:"auth"`
	// Swap tunes swap behavior. Hot-reloaded.
	Swap Swap `yaml:"swap"`
	// Default is the location id applied when no valid state exists.
	Default string `yaml:"default"`
	// Locations is the list of selectable exit locations.
	Locations []Location `yaml:"locations"`
}

// Gluetun configures the gluetun control-server client.
type Gluetun struct {
	// URL is the base URL of gluetun's control server. Restart required to change.
	URL string `yaml:"url"`
	// ServersFile is the path of gluetun's server list (servers.json, under
	// gluetun's /gluetun directory). When set, every swap also sends the
	// hostnames of the location's servers that swap.exclude allows. Empty
	// disables server filtering. Restart required to change.
	ServersFile string `yaml:"serversFile"`
}

// Auth configures identity-header authorization.
type Auth struct {
	// IdentityHeader names the header a trusted reverse proxy sets to the
	// caller's login. Empty disables auth (only allowed on a loopback listen).
	// Restart required to change.
	IdentityHeader string `yaml:"identityHeader"`
	// Allow lists permitted logins (case-insensitive). Empty allows any
	// request that carries a non-empty identity header.
	Allow []string `yaml:"allow"`
}

// Swap tunes swap behavior.
type Swap struct {
	// MismatchRetries is how many times a swap reconnects gluetun (for a
	// fresh random server) when the exit country is not one of the
	// location's countries. Absent means DefaultMismatchRetries; 0 disables
	// retries. Read it with Config.MismatchRetries.
	MismatchRetries *int `yaml:"mismatchRetries"`
	// Exclude names the server kinds a swap keeps gluetun from picking. It
	// applies only when gluetun.serversFile is set. Read it with
	// Config.Exclusions.
	Exclude Exclude `yaml:"exclude"`
}

// Exclude lists server kinds by gluetun's server-list flags. Each absent
// field defaults to true (excluded).
type Exclude struct {
	// Tor servers route traffic out through a random Tor exit, so the exit
	// country is not the selected one.
	Tor *bool `yaml:"tor"`
	// SecureCore servers are a double hop through another country.
	SecureCore *bool `yaml:"secureCore"`
	// Free servers are the provider's crowded free tier.
	Free *bool `yaml:"free"`
}

// Exclusions is swap.exclude with defaults applied.
type Exclusions struct {
	Tor, SecureCore, Free bool
}

// Exclusions returns swap.exclude with its defaults (true) applied.
func (c *Config) Exclusions() Exclusions {
	def := func(b *bool) bool { return b == nil || *b }
	e := c.Swap.Exclude
	return Exclusions{Tor: def(e.Tor), SecureCore: def(e.SecureCore), Free: def(e.Free)}
}

// MismatchRetries returns swap.mismatchRetries with its default applied.
func (c *Config) MismatchRetries() int {
	if c.Swap.MismatchRetries == nil {
		return DefaultMismatchRetries
	}
	return *c.Swap.MismatchRetries
}

// Location is one selectable exit location.
type Location struct {
	ID        string   `yaml:"id" json:"id"`
	Label     string   `yaml:"label" json:"label"`
	Countries []string `yaml:"countries" json:"countries"`
	Cities    []string `yaml:"cities" json:"cities"`
}

// Parse decodes and validates a YAML config document. Unknown keys are errors.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, fmt.Errorf("decoding config: %w", err)
	}
	c.normalize()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// LoadFile reads, parses and validates the config at path and returns it with
// the SHA-256 of the file content.
func LoadFile(path string) (*Config, [32]byte, error) {
	data, err := ReadFile(path)
	if err != nil {
		return nil, [32]byte{}, err
	}
	sum := sha256.Sum256(data)
	c, err := Parse(data)
	if err != nil {
		return nil, sum, fmt.Errorf("config %s: %w", path, err)
	}
	return c, sum, nil
}

// ReadFile reads the config file at path (following symlinks, as Kubernetes
// ConfigMap mounts use them), refusing files larger than MaxFileSize.
func ReadFile(path string) ([]byte, error) {
	clean := filepath.Clean(path)
	fi, err := os.Stat(clean)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("reading config: %s is not a regular file", clean)
	}
	if fi.Size() > MaxFileSize {
		return nil, fmt.Errorf("reading config: %s is larger than %d bytes", clean, MaxFileSize)
	}
	data, err := os.ReadFile(clean)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	return data, nil
}

func (c *Config) normalize() {
	c.Listen = strings.TrimSpace(c.Listen)
	c.OpsListen = strings.TrimSpace(c.OpsListen)
	c.Gluetun.URL = strings.TrimRight(strings.TrimSpace(c.Gluetun.URL), "/")
	if c.Gluetun.URL == "" {
		c.Gluetun.URL = DefaultGluetunURL
	}
	c.Gluetun.ServersFile = strings.TrimSpace(c.Gluetun.ServersFile)
	c.StateFile = strings.TrimSpace(c.StateFile)
	c.Auth.IdentityHeader = strings.TrimSpace(c.Auth.IdentityHeader)
	for i := range c.Auth.Allow {
		c.Auth.Allow[i] = strings.TrimSpace(c.Auth.Allow[i])
	}
	c.Default = strings.TrimSpace(c.Default)
	for i := range c.Locations {
		l := &c.Locations[i]
		l.ID = strings.TrimSpace(l.ID)
		l.Label = strings.TrimSpace(l.Label)
		if l.Label == "" {
			l.Label = l.ID
		}
		l.Countries = trimAll(l.Countries)
		l.Cities = trimAll(l.Cities)
	}
}

func trimAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = strings.TrimSpace(s)
	}
	return out
}

// Validate checks every rule documented in docs/CONTRACT.md.
func (c *Config) Validate() error {
	var errs []error
	if c.Listen == "" {
		errs = append(errs, errors.New("listen is required"))
	} else if _, _, err := net.SplitHostPort(c.Listen); err != nil {
		errs = append(errs, fmt.Errorf("listen %q: %w", c.Listen, err))
	}
	if c.OpsListen != "" {
		if _, _, err := net.SplitHostPort(c.OpsListen); err != nil {
			errs = append(errs, fmt.Errorf("opsListen %q: %w", c.OpsListen, err))
		} else if c.OpsListen == c.Listen {
			errs = append(errs, errors.New("opsListen must differ from listen"))
		}
	}
	if err := validateGluetunURL(c.Gluetun.URL); err != nil {
		errs = append(errs, err)
	}
	if h := c.Auth.IdentityHeader; h != "" && !headerPattern.MatchString(h) {
		errs = append(errs, fmt.Errorf("auth.identityHeader %q is not a valid header name", h))
	}
	for i, a := range c.Auth.Allow {
		if a == "" {
			errs = append(errs, fmt.Errorf("auth.allow[%d] is empty", i))
		}
	}
	if c.Auth.IdentityHeader == "" && c.Listen != "" && !IsLoopback(c.Listen) {
		errs = append(errs, fmt.Errorf("auth.identityHeader is empty but listen %q is not a loopback address; refusing to serve an unauthenticated control API", c.Listen))
	}
	if len(c.Locations) == 0 {
		errs = append(errs, errors.New("locations must not be empty"))
	}
	seen := make(map[string]bool, len(c.Locations))
	for i, l := range c.Locations {
		if !idPattern.MatchString(l.ID) {
			errs = append(errs, fmt.Errorf("locations[%d].id %q must match %s", i, l.ID, idPattern))
		}
		if seen[l.ID] {
			errs = append(errs, fmt.Errorf("locations[%d].id %q is duplicated", i, l.ID))
		}
		seen[l.ID] = true
		if len(l.Countries) == 0 {
			errs = append(errs, fmt.Errorf("locations[%d] (%s) needs at least one country", i, l.ID))
		}
		for j, s := range l.Countries {
			if s == "" {
				errs = append(errs, fmt.Errorf("locations[%d].countries[%d] is empty", i, j))
			}
		}
		for j, s := range l.Cities {
			if s == "" {
				errs = append(errs, fmt.Errorf("locations[%d].cities[%d] is empty", i, j))
			}
		}
	}
	if r := c.Swap.MismatchRetries; r != nil && (*r < 0 || *r > MaxMismatchRetries) {
		errs = append(errs, fmt.Errorf("swap.mismatchRetries %d must be between 0 and %d", *r, MaxMismatchRetries))
	}
	if c.Default == "" {
		errs = append(errs, errors.New("default is required"))
	} else if !seen[c.Default] {
		errs = append(errs, fmt.Errorf("default %q is not a configured location id", c.Default))
	}
	return errors.Join(errs...)
}

func validateGluetunURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("gluetun.url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("gluetun.url %q must use http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("gluetun.url %q has no host", raw)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return fmt.Errorf("gluetun.url %q must not contain credentials, a query or a fragment", raw)
	}
	return nil
}

// IsLoopback reports whether a host:port listen address binds only to
// loopback. An empty host (":8080") or an unspecified address is not loopback.
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Location returns the location with the given id.
func (c *Config) Location(id string) (Location, bool) {
	for _, l := range c.Locations {
		if l.ID == id {
			return l, true
		}
	}
	return Location{}, false
}

// IDs returns every configured location id in order.
func (c *Config) IDs() []string {
	ids := make([]string, len(c.Locations))
	for i, l := range c.Locations {
		ids[i] = l.ID
	}
	return ids
}

// Allowed reports whether login may use the UI and API. Matching is
// ASCII-only case-insensitive: Unicode case folding would let lookalike
// characters (such as the Kelvin sign for "k") match an allowed login.
func (c *Config) Allowed(login string) bool {
	if len(c.Auth.Allow) == 0 {
		return true
	}
	for _, a := range c.Auth.Allow {
		if asciiEqualFold(a, login) {
			return true
		}
	}
	return false
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if asciiLower(a[i]) != asciiLower(b[i]) {
			return false
		}
	}
	return true
}

func asciiLower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// HostIsLoopback reports whether an HTTP Host value ("host" or "host:port")
// names a loopback IP literal or localhost.
func HostIsLoopback(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	return IsLoopback(net.JoinHostPort(host, "0"))
}

// Matches reports whether gluetun's current server selection equals this
// location (set equality, case-insensitive, for countries and cities).
func (l Location) Matches(countries, cities []string) bool {
	return EqualFoldSets(l.Countries, countries) && EqualFoldSets(l.Cities, cities)
}

// EqualFoldSets reports whether a and b hold the same strings as sets,
// compared case-insensitively after trimming; empty entries are ignored, so
// nil and an empty list are equal.
func EqualFoldSets(a, b []string) bool {
	norm := func(in []string) map[string]bool {
		m := make(map[string]bool, len(in))
		for _, s := range in {
			if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
				m[s] = true
			}
		}
		return m
	}
	ma, mb := norm(a), norm(b)
	if len(ma) != len(mb) {
		return false
	}
	for k := range ma {
		if !mb[k] {
			return false
		}
	}
	return true
}

// RestartRequiredChanges lists the restart-only fields that differ between
// the running config and a newly loaded one.
func RestartRequiredChanges(running, next *Config) []string {
	var changed []string
	if running.Listen != next.Listen {
		changed = append(changed, "listen")
	}
	if running.OpsListen != next.OpsListen {
		changed = append(changed, "opsListen")
	}
	if running.Gluetun.URL != next.Gluetun.URL {
		changed = append(changed, "gluetun.url")
	}
	if running.Gluetun.ServersFile != next.Gluetun.ServersFile {
		changed = append(changed, "gluetun.serversFile")
	}
	if running.StateFile != next.StateFile {
		changed = append(changed, "stateFile")
	}
	if running.Auth.IdentityHeader != next.Auth.IdentityHeader {
		changed = append(changed, "auth.identityHeader")
	}
	return changed
}

// WithRestartFieldsFrom returns a copy of c whose restart-only fields are
// taken from running, so a hot reload applies only the reloadable fields.
func (c *Config) WithRestartFieldsFrom(running *Config) *Config {
	out := *c
	out.Listen = running.Listen
	out.OpsListen = running.OpsListen
	out.Gluetun = running.Gluetun
	out.StateFile = running.StateFile
	out.Auth.IdentityHeader = running.Auth.IdentityHeader
	return &out
}
