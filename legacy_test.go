package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

const plugSysinfo = `{"sw_ver":"1.0.8 Build 151113 Rel.24658","hw_ver":"1.0","model":"HS110(EU)","deviceId":"8006AAAA","alias":"Kaffeemaschine","mic_type":"IOT.SMARTPLUGSWITCH","feature":"TIM:ENE","mac":"50:C7:BF:01:02:03","relay_state":1,"rssi":-61,"led_off":0,"err_code":0}`

func TestTCPRPCAgainstFakeServer(t *testing.T) {
	srv := newFakeLegacyServer(t, func(req string) string {
		if !strings.Contains(req, "get_sysinfo") {
			return `{}`
		}
		return `{"system":{"get_sysinfo":` + plugSysinfo + `}}`
	})
	r := &tcpRPC{addr: hostPort("127.0.0.1", srv.port())}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := r.Do(ctx, []byte(`{"system":{"get_sysinfo":{}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"alias":"Kaffeemaschine"`) {
		t.Fatalf("answer: %s", out)
	}
	if got := srv.requests(); len(got) != 1 || got[0] != `{"system":{"get_sysinfo":{}}}` {
		t.Fatalf("the server saw %q", got)
	}
}

func TestTCPRPCFailures(t *testing.T) {
	// Nothing listens: connection refused is "unreachable".
	srv := newFakeLegacyServer(t, func(string) string { return `{}` })
	port := srv.port()
	srv.ln.Close()
	r := &tcpRPC{addr: hostPort("127.0.0.1", port)}
	_, err := r.Do(context.Background(), []byte(`{}`))
	if !isUnreachable(err) {
		t.Fatalf("want unreachable, got %v", err)
	}
	// The server hangs up without an answer.
	srv2 := newFakeLegacyServer(t, func(string) string { return `{}` })
	srv2.setDown(true)
	r2 := &tcpRPC{addr: hostPort("127.0.0.1", srv2.port())}
	if _, err := r2.Do(context.Background(), []byte(`{}`)); !isUnreachable(err) {
		t.Fatalf("want unreachable, got %v", err)
	}
	// A cancelled context ends the call at once.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r2.Do(ctx, []byte(`{}`)); err == nil {
		t.Fatal("expected an error for a cancelled context")
	}
}

func TestLegacyDiscoveryAgainstLoopbackResponder(t *testing.T) {
	queries := make(chan string, 4)
	port := udpResponder(t, func(in []byte) []byte {
		queries <- string(xorDecrypt(in))
		return xorEncrypt([]byte(`{"system":{"get_sysinfo":` + plugSysinfo + `}}`))
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := legacyDiscover(ctx, hostPort("127.0.0.1", port), 400*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if q := <-queries; q != `{"system":{"get_sysinfo":{}}}` {
		t.Fatalf("query was %q", q)
	}
	if len(got) != 1 || got[0].Addr != "127.0.0.1" || got[0].Kind != kindLegacy ||
		got[0].MAC != "50c7bf010203" || got[0].Model != "HS110(EU)" {
		t.Fatalf("found %+v", got)
	}
}

func TestLegacyDiscoveryIgnoresGarbage(t *testing.T) {
	port := udpResponder(t, func([]byte) []byte { return []byte("not a kasa device") })
	got, err := legacyDiscover(context.Background(), hostPort("127.0.0.1", port), 300*time.Millisecond)
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
	// Nobody answers: no error, no devices.
	got, err = legacyDiscover(context.Background(), "127.0.0.1:9", 200*time.Millisecond)
	if err != nil || len(got) != 0 {
		t.Fatalf("%v %v", got, err)
	}
}
