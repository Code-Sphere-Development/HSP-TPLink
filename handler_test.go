package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

// newTestHandler starts a handler in manual mode (tests drive discovery and
// polling) on the given configuration.
func newTestHandler(t *testing.T, cfg string, tune func(*handler)) (*handler, *recorder) {
	t.Helper()
	rec := newRecorder()
	h := &handler{manual: true, locale: "de", discoverWait: 300 * time.Millisecond}
	if tune != nil {
		tune(h)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := h.start(ctx, rec, json.RawMessage(cfg)); err != nil {
		t.Fatal(err)
	}
	return h, rec
}

func closedPort(t *testing.T) int {
	t.Helper()
	srv := newFakeLegacyServer(t, func(string) string { return "{}" })
	p := srv.port()
	srv.ln.Close()
	return p
}

// legacyPlugServer is a Kasa plug with energy monitoring; on is its relay.
func legacyPlugServer(t *testing.T, on *atomic.Bool) *fakeLegacyServer {
	return newFakeLegacyServer(t, func(req string) string {
		switch {
		case strings.Contains(req, "get_sysinfo"):
			info := plugSysinfo
			if !on.Load() {
				info = strings.Replace(info, `"relay_state":1`, `"relay_state":0`, 1)
			}
			return `{"system":{"get_sysinfo":` + info + `}}`
		case strings.Contains(req, "emeter"):
			now := time.Now()
			return fmt.Sprintf(`{"emeter":{"get_realtime":{"voltage_mv":230000,"current_ma":100,"power_mw":23000,"total_wh":5000,"err_code":0},`+
				`"get_daystat":{"day_list":[{"year":%d,"month":%d,"day":%d,"energy_wh":250}],"err_code":0}}}`, now.Year(), int(now.Month()), now.Day())
		case strings.Contains(req, `"state":1`):
			on.Store(true)
			return `{"system":{"set_relay_state":{"err_code":0}}}`
		case strings.Contains(req, `"state":0`):
			on.Store(false)
			return `{"system":{"set_relay_state":{"err_code":0}}}`
		}
		return `{}`
	})
}

func TestHandlerLegacyEndToEnd(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	srv := legacyPlugServer(t, &on)
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) { h.legacyPort = srv.port() })
	h.gen.pollRound()

	id := "50c7bf010203"
	dev, ok := rec.devices[id]
	if !ok || dev.Name != "Kaffeemaschine" {
		t.Fatalf("devices %v", rec.devices)
	}
	if st := rec.state(id + "/switch"); st.avail != pluginsdk.Available || st.reported["on"] != true {
		t.Fatalf("switch %+v", st)
	}
	if st := rec.state(id + "/power"); st.avail != pluginsdk.Available || st.reported["value"] != 23.0 {
		t.Fatalf("power %+v", st)
	}
	if st := rec.state(id + "/energy_today"); st.reported["value"] != 0.25 {
		t.Fatalf("today %+v", st)
	}
	// German names by default.
	if rec.devices[id].Capabilities[0].Name != "Steckdose" {
		t.Fatalf("names %+v", rec.devices[id].Capabilities[0])
	}

	// A second poll reports the unchanged device only once.
	h.gen.pollRound()
	if rec.upserts[id] != 1 {
		t.Fatalf("%d upserts for an unchanged device", rec.upserts[id])
	}

	// A command reaches the device, and the new state is reported at once.
	if err := h.Command(context.Background(), id+"/switch", "turn_off", nil); err != nil {
		t.Fatal(err)
	}
	if on.Load() {
		t.Fatal("the relay is still on")
	}
	if st := rec.state(id + "/switch"); st.reported["on"] != false {
		t.Fatalf("state after command %+v", st)
	}
	if err := h.Command(context.Background(), "nope/switch", "turn_on", nil); err == nil {
		t.Fatal("unknown capability accepted")
	}
	if rec.countLogs("warn") != 0 || rec.countLogs("error") != 0 {
		t.Fatalf("logs %v", rec.logLines())
	}
}

func TestHandlerEnglishNames(t *testing.T) {
	var on atomic.Bool
	srv := legacyPlugServer(t, &on)
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) { h.legacyPort = srv.port(); h.locale = "en-US" })
	h.gen.pollRound()
	names := map[string]string{}
	for _, c := range rec.devices["50c7bf010203"].Capabilities {
		names[c.Key] = c.Name
	}
	if names["switch"] != "Outlet" || names["power"] != "Power" || names["energy"] != "Energy (total)" {
		t.Fatalf("names %v", names)
	}
}

func TestHandlerUnreachableAndRecovery(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	srv := legacyPlugServer(t, &on)
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) {
		h.legacyPort = srv.port()
		h.pollEvery = time.Millisecond // keeps the failure back-off negligible
	})
	h.gen.pollRound()
	id := "50c7bf010203"
	if rec.state(id+"/switch").avail != pluginsdk.Available {
		t.Fatal("not available at first")
	}

	srv.setDown(true)
	for i := 0; i < 4; i++ {
		time.Sleep(5 * time.Millisecond)
		h.gen.pollRound()
	}
	st := rec.state(id + "/switch")
	if st.avail != pluginsdk.Unavailable || st.reason != pluginsdk.ReasonNoResponse || st.reported != nil {
		t.Fatalf("after outage %+v", st)
	}
	// One warning for the state change, not one per poll.
	if n := rec.countLogs("warn"); n != 1 {
		t.Fatalf("%d warnings: %v", n, rec.logLines())
	}
	// The device stays known: it is never removed.
	if _, ok := rec.devices[id]; !ok {
		t.Fatal("device vanished")
	}

	srv.setDown(false)
	deadline := time.Now().Add(3 * time.Second)
	for rec.state(id+"/switch").avail != pluginsdk.Available && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		h.gen.pollRound()
	}
	if rec.state(id+"/switch").avail != pluginsdk.Available {
		t.Fatal("did not recover")
	}
	if rec.countLogs("warn") != 1 || rec.countLogs("info") != 1 {
		t.Fatalf("logs %v", rec.logLines())
	}
	if rec.upserts[id] != 1 {
		t.Fatalf("%d upserts", rec.upserts[id])
	}
}

func TestHandlerCommandWhileUnavailable(t *testing.T) {
	var on atomic.Bool
	srv := legacyPlugServer(t, &on)
	h, _ := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) { h.legacyPort = srv.port() })
	h.gen.pollRound()
	srv.setDown(true)
	err := h.Command(context.Background(), "50c7bf010203/switch", "turn_on", nil)
	if err != pluginsdk.ErrUnavailable {
		t.Fatalf("got %v", err)
	}
}

func tapoPlugHandler(on *atomic.Bool) func([]byte) []byte {
	return func(req []byte) []byte {
		var r struct {
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.Unmarshal(req, &r)
		switch r.Method {
		case "get_device_info":
			return []byte(`{"error_code":0,"result":{"device_id":"8022AAAA","type":"SMART.TAPOPLUG","model":"P110","mac":"AA-BB-CC-DD-EE-01",` +
				`"fw_ver":"1.2.3","nickname":"` + b64s("Trockner") + `","device_on":` + strconv.FormatBool(on.Load()) + `,"rssi":-50}}`)
		case "get_energy_usage":
			return []byte(`{"error_code":0,"result":{"current_power":5000,"today_energy":100,"month_energy":2000}}`)
		case "set_device_info":
			on.Store(r.Params["device_on"] == true)
			return []byte(`{"error_code":0,"result":{}}`)
		}
		return []byte(`{"error_code":-1008}`)
	}
}

func TestHandlerKlapEndToEndV1AndV2(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run("v"+strconv.Itoa(version), func(t *testing.T) {
			var on atomic.Bool
			dev := newFakeKlap(t, version, "me@example.org", "pw-for-test-1234", tapoPlugHandler(&on))
			port := portOf(dev.addr())
			lp := closedPort(t)
			h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false,"username":"me@example.org","password":"pw-for-test-1234"}`,
				func(h *handler) { h.legacyPort, h.klapPort = lp, port })
			h.gen.pollRound()
			id := "aabbccddee01"
			if rec.devices[id].Name != "Trockner" {
				t.Fatalf("devices %v logs %v", rec.devices, rec.logLines())
			}
			if st := rec.state(id + "/power"); st.reported["value"] != 5.0 {
				t.Fatalf("power %+v", st)
			}
			if err := h.Command(context.Background(), id+"/switch", "turn_on", nil); err != nil {
				t.Fatal(err)
			}
			if !on.Load() || rec.state(id + "/switch").reported["on"] != true {
				t.Fatal("command did not arrive or was not reported")
			}
			// The session survives the device forgetting it.
			dev.expireSessions()
			h.gen.pollRound()
			if rec.state(id+"/switch").avail != pluginsdk.Available {
				t.Fatalf("after session expiry: %+v logs %v", rec.state(id+"/switch"), rec.logLines())
			}
			if dev.handshakes < 2 {
				t.Fatal("no new handshake after expiry")
			}
			if rec.countLogs("warn") != 0 {
				t.Fatalf("logs %v", rec.logLines())
			}
		})
	}
}

func portOf(addr string) int {
	i := strings.LastIndex(addr, ":")
	p, _ := strconv.Atoi(addr[i+1:])
	return p
}

func TestHandlerKasaProtocolOverKlap(t *testing.T) {
	// A Kasa IOT device on newer firmware: the legacy JSON inside KLAP. It
	// answers the Tapo-style probe with an error and the Kasa query with
	// system info.
	dev := newFakeKlap(t, 2, "me@example.org", "pw-for-test-1234", func(req []byte) []byte {
		if strings.Contains(string(req), "get_sysinfo") {
			return []byte(`{"system":{"get_sysinfo":` + plugSysinfo + `}}`)
		}
		if strings.Contains(string(req), "emeter") {
			return []byte(emeterNew)
		}
		return []byte(`{"error_code":-1}`)
	})
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false,"username":"me@example.org","password":"pw-for-test-1234"}`,
		func(h *handler) { h.legacyPort, h.klapPort = closedPort(t), portOf(dev.addr()) })
	h.gen.pollRound()
	if rec.devices["50c7bf010203"].Name != "Kaffeemaschine" {
		t.Fatalf("logs %v", rec.logLines())
	}
	if st := rec.state("50c7bf010203/power"); st.reported["value"] != 120.46 {
		t.Fatalf("power %+v", st)
	}
}

func TestHandlerKlapWithoutCredentialsWarnsOnce(t *testing.T) {
	var on atomic.Bool
	dev := newFakeKlap(t, 2, "me@example.org", "pw-for-test-1234", tapoPlugHandler(&on))
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) {
		h.legacyPort, h.klapPort = closedPort(t), portOf(dev.addr())
		h.pollEvery = time.Millisecond
	})
	for i := 0; i < 3; i++ {
		time.Sleep(5 * time.Millisecond)
		h.gen.pollRound()
	}
	if rec.countLogs("warn") != 1 || !strings.Contains(strings.Join(rec.logLines(), "\n"), "TP-Link account") {
		t.Fatalf("logs %v", rec.logLines())
	}
	if dev.handshakes != 0 {
		t.Fatal("a KLAP handshake without credentials")
	}
}

func TestHandlerWrongPasswordNeverLeaks(t *testing.T) {
	const user, wrong, right = "someone@example.org", "wrong-pw-9876", "right-pw-5432"
	var on atomic.Bool
	dev := newFakeKlap(t, 2, user, right, tapoPlugHandler(&on))
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false,"username":"`+user+`","password":"`+wrong+`"}`, func(h *handler) {
		h.legacyPort, h.klapPort = closedPort(t), portOf(dev.addr())
		h.pollEvery = time.Millisecond
	})
	for i := 0; i < 3; i++ {
		time.Sleep(5 * time.Millisecond)
		h.gen.pollRound()
	}
	if rec.countLogs("warn") != 1 {
		t.Fatalf("logs %v", rec.logLines())
	}
	assertNoSecrets(t, rec, user, wrong, right)
	if len(rec.devices) != 0 {
		t.Fatal("a device reported although authentication failed")
	}
}

func assertNoSecrets(t *testing.T, rec *recorder, secrets ...string) {
	t.Helper()
	rec.mu.Lock()
	defer rec.mu.Unlock()
	all := strings.Join(rec.logs, "\n")
	b, _ := json.Marshal(rec.devices)
	all += string(b)
	b, _ = json.Marshal(rec.states)
	all += string(b)
	for _, s := range secrets {
		if strings.Contains(all, s) {
			t.Fatalf("%q appears in logs, devices or states", s)
		}
	}
	// Auth hashes: hex of every hash version of the account.
	for _, v := range []int{klapV1, klapV2} {
		for _, pass := range secrets[1:] {
			h := fmt.Sprintf("%x", klapAuthHash(v, credentials{user: secrets[0], pass: pass}))
			if strings.Contains(all, h) {
				t.Fatal("an auth hash appears in the output")
			}
		}
	}
}

func TestHandlerDiscoveryLegacyAndSmart(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	legacySrv := legacyPlugServer(t, &on)
	// A Tapo plug on KLAP, announced on the newer discovery; the same address
	// also answers the legacy discovery (a device may answer both): the newer
	// answer wins.
	tapoOn := atomic.Bool{}
	dev := newFakeKlap(t, 2, "me@example.org", "pw-for-test-1234", tapoPlugHandler(&tapoOn))
	smartPort := udpResponder(t, func([]byte) []byte {
		body := `{"error_code":0,"result":{"device_type":"SMART.TAPOPLUG","device_model":"P110(EU)","mac":"AA-BB-CC-DD-EE-01",` +
			`"mgt_encrypt_schm":{"is_support_https":false,"encrypt_type":"KLAP","http_port":` + strconv.Itoa(portOf(dev.addr())) + `,"lv":2}}}`
		return append(make([]byte, 16), body...)
	})
	legacyDiscPort := udpResponder(t, func([]byte) []byte {
		return xorEncrypt([]byte(`{"system":{"get_sysinfo":` + plugSysinfo + `}}`))
	})
	h, rec := newTestHandler(t, `{"broadcast":"127.0.0.1","username":"me@example.org","password":"pw-for-test-1234"}`, func(h *handler) {
		h.legacyPort, h.legacyDiscPort, h.smartDiscPort = legacySrv.port(), legacyDiscPort, smartPort
	})
	h.gen.discover()
	hosts := h.gen.snapshot()
	if len(hosts) != 1 || hosts[0].kind != kindKlapSmart {
		t.Fatalf("hosts %+v", hosts)
	}
	h.gen.pollRound()
	if rec.devices["aabbccddee01"].Name != "Trockner" {
		t.Fatalf("devices %v logs %v", rec.devices, rec.logLines())
	}
	// Discovering again adds nothing.
	h.gen.discover()
	if len(h.gen.snapshot()) != 1 {
		t.Fatal("discovery duplicated a host")
	}
}

func TestHandlerLegacyDiscoveryOnly(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	srv := legacyPlugServer(t, &on)
	legacyDiscPort := udpResponder(t, func([]byte) []byte {
		return xorEncrypt([]byte(`{"system":{"get_sysinfo":` + plugSysinfo + `}}`))
	})
	h, rec := newTestHandler(t, `{"broadcast":"127.0.0.1"}`, func(h *handler) {
		h.legacyPort, h.legacyDiscPort, h.smartDiscPort = srv.port(), legacyDiscPort, closedUDPPort(t)
	})
	h.gen.discover()
	h.gen.pollRound()
	if _, ok := rec.devices["50c7bf010203"]; !ok {
		t.Fatalf("devices %v logs %v", rec.devices, rec.logLines())
	}
}

func closedUDPPort(t *testing.T) int { return udpResponder(t, func([]byte) []byte { return nil }) }

func TestHandlerDiscoverySkipsUnsupported(t *testing.T) {
	smartPort := udpResponder(t, func([]byte) []byte {
		return smartAnswer("SMART.TAPOPLUG", "P100", "AA-BB-CC-DD-EE-09", "AES", false, 1)
	})
	h, rec := newTestHandler(t, `{"broadcast":"127.0.0.1"}`, func(h *handler) {
		h.legacyDiscPort, h.smartDiscPort = closedUDPPort(t), smartPort
	})
	h.gen.discover()
	h.gen.discover()
	if len(h.gen.snapshot()) != 0 {
		t.Fatal("an unsupported device became a host")
	}
	if rec.countLogs("warn") != 1 || !strings.Contains(strings.Join(rec.logLines(), ""), "not supported") {
		t.Fatalf("logs %v", rec.logLines())
	}
}

func TestHandlerDeviceMovesToNewAddress(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	a := newFakeKlap(t, 2, "me@example.org", "pw-for-test-1234", tapoPlugHandler(&on))
	b := newFakeKlap(t, 2, "me@example.org", "pw-for-test-1234", tapoPlugHandler(&on))
	h, rec := newTestHandler(t, `{"discovery":false,"username":"me@example.org","password":"pw-for-test-1234"}`, func(h *handler) {
		h.pollEvery = time.Millisecond
	})
	hostA := h.gen.addHost(&host{addr: "127.0.0.1", kind: kindKlapSmart, port: portOf(a.addr())})
	h.gen.pollRound()
	id := "aabbccddee01"
	if rec.state(id+"/switch").avail != pluginsdk.Available {
		t.Fatalf("logs %v", rec.logLines())
	}
	// The device gets a new address (here: another name and port).
	hostB := h.gen.addHost(&host{addr: "localhost", kind: kindKlapSmart, port: portOf(b.addr())})
	h.gen.pollRound()
	h.mu.Lock()
	owner := h.nodes[id].owner
	h.mu.Unlock()
	if owner != hostB {
		t.Fatal("the new address did not take over the device")
	}
	// The old address stops answering: it is forgotten, the device is not
	// reported unavailable.
	a.srv.Close()
	for i := 0; i < 3; i++ {
		time.Sleep(5 * time.Millisecond)
		h.gen.pollRound()
	}
	if rec.state(id+"/switch").avail != pluginsdk.Available {
		t.Fatal("the device went unavailable although it answers at its new address")
	}
	for _, ho := range h.gen.snapshot() {
		if ho == hostA {
			t.Fatal("the old address is still polled")
		}
	}
}

func TestHandlerPollConcurrencyIsBounded(t *testing.T) {
	var cur, peak atomic.Int32
	srv := newFakeLegacyServer(t, func(req string) string {
		n := cur.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		cur.Add(-1)
		return `{"system":{"get_sysinfo":` + dimmerSysinfo + `}}`
	})
	h, _ := newTestHandler(t, `{"discovery":false}`, func(h *handler) { h.legacyPort = srv.port() })
	g := h.gen
	for i := 0; i < 24; i++ {
		g.mu.Lock()
		g.hosts[strconv.Itoa(i)] = &host{addr: "127.0.0.1", kind: kindLegacy}
		g.mu.Unlock()
	}
	g.pollRound()
	if p := peak.Load(); p > maxConcurrent || p < 2 {
		t.Fatalf("peak concurrency %d, want 2..%d", p, maxConcurrent)
	}
}

func TestHandlerEveryOperationHasADeadline(t *testing.T) {
	// A device that accepts the connection and never answers must not block
	// a poll beyond the context's deadline.
	srv := newFakeLegacyServer(t, func(string) string { time.Sleep(3 * time.Second); return "{}" })
	r := &tcpRPC{addr: hostPort("127.0.0.1", srv.port())}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := r.Do(ctx, []byte(`{}`)); err == nil {
		t.Fatal("expected a timeout")
	}
	if time.Since(start) > time.Second {
		t.Fatalf("took %v", time.Since(start))
	}
	// Same for KLAP: a server that never answers.
	hang := make(chan struct{})
	dev := newFakeKlap(t, 2, "u", "p", echoHandler)
	dev.srv.Config.Handler = hangHandler(hang)
	t.Cleanup(func() { close(hang) })
	k := newKlapRPC(dev.addr(), credentials{"u", "p"}, 0)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel2()
	start = time.Now()
	if _, err := k.Do(ctx2, []byte(`{}`)); err == nil || time.Since(start) > time.Second {
		t.Fatalf("klap: %v after %v", err, time.Since(start))
	}
}

func TestHandlerConfigChanged(t *testing.T) {
	var on atomic.Bool
	on.Store(true)
	srv := legacyPlugServer(t, &on)
	h, rec := newTestHandler(t, `{"hosts":["127.0.0.1"],"discovery":false}`, func(h *handler) { h.legacyPort = srv.port() })
	h.gen.pollRound()
	first := h.gen
	id := "50c7bf010203/switch"

	// Same configuration: nothing restarts.
	if err := h.ConfigChanged(context.Background(), json.RawMessage(`{"hosts":["127.0.0.1"],"discovery":false}`)); err != nil {
		t.Fatal(err)
	}
	if h.gen != first {
		t.Fatal("restarted on an unchanged configuration")
	}
	// A new configuration restarts discovery and polling.
	if err := h.ConfigChanged(context.Background(), json.RawMessage(`{"hosts":["127.0.0.1"],"discovery":false,"poll_seconds":60}`)); err != nil {
		t.Fatal(err)
	}
	if h.gen == first || first.ctx.Err() == nil {
		t.Fatal("the old run was not stopped")
	}
	h.gen.pollRound()
	if rec.state(id).avail != pluginsdk.Available {
		t.Fatal("not available after restart")
	}
	// An invalid configuration stops everything and reports an error.
	err := h.ConfigChanged(context.Background(), json.RawMessage(`{"password":"only-password-12345"}`))
	if err == nil || strings.Contains(err.Error(), "only-password-12345") {
		t.Fatalf("got %v", err)
	}
	if rec.state(id).avail != pluginsdk.Unavailable {
		t.Fatal("devices must be unavailable without a valid configuration")
	}
	if err := h.Command(context.Background(), id, "turn_on", nil); err == nil {
		t.Fatal("command accepted without configuration")
	}
}

func TestHandlerInvalidStartConfigDoesNotFailStart(t *testing.T) {
	_, rec := newTestHandler(t, `{"password":"lonely-password-1"}`, nil)
	if rec.countLogs("warn") != 1 {
		t.Fatalf("logs %v", rec.logLines())
	}
	assertNoSecrets(t, rec, "x@example.org", "lonely-password-1")
}

func TestHandlerRunsItsLoops(t *testing.T) {
	// Not in manual mode: polling and discovery start on their own.
	var on atomic.Bool
	on.Store(true)
	srv := legacyPlugServer(t, &on)
	rec := newRecorder()
	h := &handler{locale: "de", legacyPort: srv.port(), pollEvery: 50 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := h.start(ctx, rec, json.RawMessage(`{"hosts":["127.0.0.1"],"discovery":false}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for rec.state("50c7bf010203/switch").avail != pluginsdk.Available && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rec.state("50c7bf010203/switch").avail != pluginsdk.Available {
		t.Fatalf("no state after 5s, logs %v", rec.logLines())
	}
	// The loop keeps polling: a change on the device shows up.
	on.Store(false)
	for rec.state("50c7bf010203/switch").reported["on"] != false && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rec.state("50c7bf010203/switch").reported["on"] != false {
		t.Fatal("the polling loop did not pick up the change")
	}
}

func TestSinkHasNoRemoval(t *testing.T) {
	// Devices that vanish stay known (unavailable): the handler's view of
	// the core has no way to remove one.
	var s sink = newRecorder()
	if _, ok := s.(interface{ RemoveDevice(string) error }); ok {
		t.Fatal("the sink must not offer RemoveDevice")
	}
}
