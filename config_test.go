package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func cfgOf(t *testing.T, s string) (config, error) {
	t.Helper()
	return parseConfig(json.RawMessage(s))
}

func TestConfigDefaults(t *testing.T) {
	for _, in := range []string{``, `{}`, `null`} {
		c, err := parseConfig(json.RawMessage(in))
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if !c.Discovery || c.Broadcast != "255.255.255.255" || c.PollSeconds != 15 || len(c.Hosts) != 0 || c.hasCredentials() {
			t.Fatalf("%q: defaults wrong: %+v", in, c)
		}
	}
}

func TestConfigFull(t *testing.T) {
	c, err := cfgOf(t, `{"username":" me@example.org ","password":"s3cr3t","discovery":false,
		"hosts":["192.168.1.20","Plug.local","192.168.1.20"],"broadcast":"192.168.1.255","poll_seconds":30}`)
	if err != nil {
		t.Fatal(err)
	}
	if c.Username != "me@example.org" || c.Discovery || c.Broadcast != "192.168.1.255" || c.PollSeconds != 30 {
		t.Fatalf("%+v", c)
	}
	if len(c.Hosts) != 2 || c.Hosts[0] != "192.168.1.20" || c.Hosts[1] != "plug.local" {
		t.Fatalf("hosts %v", c.Hosts)
	}
	if !c.hasCredentials() {
		t.Fatal("credentials expected")
	}
}

func TestConfigHostsAsText(t *testing.T) {
	c, err := cfgOf(t, `{"hosts":"10.0.0.1, 10.0.0.2;10.0.0.3\n10.0.0.1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Hosts, " ") != "10.0.0.1 10.0.0.2 10.0.0.3" {
		t.Fatalf("hosts %v", c.Hosts)
	}
}

func TestConfigErrors(t *testing.T) {
	cases := map[string]string{
		"password alone":   `{"password":"hunter2hunter2"}`,
		"username alone":   `{"username":"a@b.c"}`,
		"broadcast v6":     `{"broadcast":"ff02::1"}`,
		"broadcast name":   `{"broadcast":"lan"}`,
		"poll too small":   `{"poll_seconds":4}`,
		"poll too large":   `{"poll_seconds":3601}`,
		"host with scheme": `{"hosts":["http://10.0.0.1"]}`,
		"host with port":   `{"hosts":["10.0.0.1:9999"]}`,
		"host junk":        `{"hosts":["a b/c"]}`,
		"not an object":    `[1]`,
		"hosts of numbers": `{"hosts":[1,2]}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := cfgOf(t, in)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(err.Error(), "hunter2hunter2") {
				t.Fatalf("error leaks the password: %v", err)
			}
		})
	}
	var many []string
	for i := 0; i < 65; i++ {
		many = append(many, `"10.0.`+itoa(i/200)+`.`+itoa(i+1)+`"`)
	}
	if _, err := cfgOf(t, `{"hosts":[`+strings.Join(many, ",")+`]}`); err == nil {
		t.Fatal("more than 64 hosts must be rejected")
	}
}

func TestCredentialsNeverPrint(t *testing.T) {
	c := credentials{user: "me@example.org", pass: "hunter2hunter2"}
	for _, s := range []string{fmtV(c), fmtS(c), fmtV(&c), fmtPlus(c), fmtGo(c)} {
		if strings.Contains(s, "hunter2") || strings.Contains(s, "me@example") {
			t.Fatalf("credentials printed: %s", s)
		}
	}
}
