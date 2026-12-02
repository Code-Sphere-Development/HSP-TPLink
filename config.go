package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strings"
	"time"
)

// config is the plugin configuration (plugin/schema.json), with defaults
// applied. It holds the TP-Link account password: it is never printed
// (see credentials).
type config struct {
	Username, Password string
	Discovery          bool
	Hosts              []string
	Broadcast          string
	PollSeconds        int
}

const (
	defaultBroadcast   = "255.255.255.255"
	defaultPollSeconds = 15
	minPollSeconds     = 5
	maxPollSeconds     = 3600
	maxHosts           = 64
)

var hostnameRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// parseConfig validates the configuration. The errors never contain the
// password.
func parseConfig(raw json.RawMessage) (config, error) {
	var in struct {
		Username    string          `json:"username"`
		Password    string          `json:"password"`
		Discovery   *bool           `json:"discovery"`
		Hosts       json.RawMessage `json:"hosts"`
		Broadcast   string          `json:"broadcast"`
		PollSeconds *int            `json:"poll_seconds"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &in); err != nil {
			return config{}, errors.New("configuration is not a JSON object of the expected shape")
		}
	}
	c := config{Username: strings.TrimSpace(in.Username), Password: in.Password, Discovery: true,
		Broadcast: defaultBroadcast, PollSeconds: defaultPollSeconds}
	if in.Discovery != nil {
		c.Discovery = *in.Discovery
	}
	if (c.Username == "") != (c.Password == "") {
		return config{}, errors.New("configuration: username and password must be set together")
	}
	if b := strings.TrimSpace(in.Broadcast); b != "" {
		a, err := netip.ParseAddr(b)
		if err != nil || !a.Is4() {
			return config{}, errors.New("configuration: broadcast must be an IPv4 address")
		}
		c.Broadcast = a.String()
	}
	if p := in.PollSeconds; p != nil {
		if *p < minPollSeconds || *p > maxPollSeconds {
			return config{}, errors.New("configuration: poll_seconds must be between 5 and 3600")
		}
		c.PollSeconds = *p
	}
	hosts, err := parseHosts(in.Hosts)
	if err != nil {
		return config{}, err
	}
	c.Hosts = hosts
	return c, nil
}

// parseHosts reads the manual host list: a JSON array of strings, or (for a
// plain text field) one string separated by commas, semicolons or blanks.
// Duplicates are dropped, the order is kept.
func parseHosts(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var items []string
	if err := json.Unmarshal(raw, &items); err != nil {
		var one string
		if json.Unmarshal(raw, &one) != nil {
			return nil, errors.New("configuration: hosts must be a list of addresses")
		}
		items = strings.FieldsFunc(one, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t' })
	}
	seen := map[string]bool{}
	var out []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" {
			continue
		}
		h, err := normalizeHost(it)
		if err != nil {
			return nil, err
		}
		if !seen[h] {
			seen[h] = true
			out = append(out, h)
		}
	}
	if len(out) > maxHosts {
		return nil, errors.New("configuration: at most 64 hosts")
	}
	return out, nil
}

// normalizeHost accepts an IP address or a host name, without scheme, port or
// path.
func normalizeHost(s string) (string, error) {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap().String(), nil
	}
	if len(s) <= 253 && hostnameRE.MatchString(s) {
		return strings.ToLower(s), nil
	}
	return "", errors.New("configuration: hosts must be IP addresses or host names (without scheme or port)")
}

func (c config) pollEvery() time.Duration { return time.Duration(c.PollSeconds) * time.Second }

func (c config) hasCredentials() bool { return c.Username != "" && c.Password != "" }

// credentials are the TP-Link account name and password. They never appear
// in logs, errors or %v output.
type credentials struct{ user, pass string }

func (credentials) String() string   { return "credentials(redacted)" }
func (credentials) GoString() string { return "credentials(redacted)" }

// hostPort joins host and port, bracketing IPv6 literals.
func hostPort(host string, port int) string {
	return net.JoinHostPort(host, itoa(port))
}
