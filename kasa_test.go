package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

var testNow = time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

const (
	dimmerSysinfo = `{"sw_ver":"1.5.7","model":"HS220(EU)","deviceId":"8007DDDD","alias":"Flur","mic_type":"IOT.SMARTPLUGSWITCH","feature":"TIM","mac":"50:C7:BF:0A:0B:0C","relay_state":1,"brightness":70,"rssi":-40,"led_off":1,"err_code":0}`
	stripSysinfo  = `{"sw_ver":"1.0.21","model":"HS300(EU)","deviceId":"8006EEEE","alias":"Werkbank","mic_type":"IOT.SMARTPLUGSWITCH","feature":"TIM:ENE","mac":"50:C7:BF:11:22:33","rssi":-58,"led_off":0,"child_num":2,"err_code":0,"children":[{"id":"8006EEEE00","state":1,"alias":"Lötkolben"},{"id":"8006EEEE01","state":0,"alias":""}]}`
	bulbSysinfo   = `{"sw_ver":"1.8.11","model":"KL130B(EU)","deviceId":"8012BBBB","alias":"Stehlampe","mic_type":"IOT.SMARTBULB","mic_mac":"B0A7B9010203","is_dimmable":1,"is_color":1,"is_variable_color_temp":1,"light_state":{"on_off":0,"dft_on_state":{"mode":"normal","hue":120,"saturation":50,"color_temp":0,"brightness":40}},"rssi":-50,"err_code":0}`
	bulbOnSysinfo = `{"sw_ver":"1.8.11","model":"KL120B(EU)","deviceId":"8012CCCC","alias":"Leselampe","mic_type":"IOT.SMARTBULB","mic_mac":"B0A7B9040506","is_dimmable":1,"is_color":0,"is_variable_color_temp":1,"light_state":{"on_off":1,"mode":"normal","hue":0,"saturation":0,"color_temp":2800,"brightness":55},"rssi":-45,"err_code":0}`
)

// kasaFake answers get_sysinfo with sysinfo, emeter reads by context child
// (key "" for the device itself) and acknowledges every other method.
func kasaFake(sysinfo string, emeter map[string]string) *fakeRPC {
	return &fakeRPC{handle: func(req map[string]any) (string, error) {
		if sys, ok := req["system"].(map[string]any); ok {
			if _, ok := sys["get_sysinfo"]; ok {
				return `{"system":{"get_sysinfo":` + sysinfo + `}}`, nil
			}
		}
		if _, ok := req["emeter"]; ok {
			child := ""
			if c, ok := req["context"].(map[string]any); ok {
				child = c["child_ids"].([]any)[0].(string)
			}
			if e, ok := emeter[child]; ok {
				return e, nil
			}
			return `{"emeter":{"err_code":-1,"err_msg":"module not support"}}`, nil
		}
		out := map[string]any{}
		for mod, v := range req {
			if mod == "context" {
				continue
			}
			ms := map[string]any{}
			for m := range v.(map[string]any) {
				ms[m] = map[string]any{"err_code": 0}
			}
			out[mod] = ms
		}
		b, _ := json.Marshal(out)
		return string(b), nil
	}}
}

const emeterNew = `{"emeter":{"get_realtime":{"voltage_mv":230123,"current_ma":523,"power_mw":120456,"total_wh":1234,"err_code":0},"get_daystat":{"day_list":[{"year":2026,"month":12,"day":1,"energy_wh":900},{"year":2026,"month":12,"day":2,"energy_wh":321}],"err_code":0}}}`
const emeterOld = `{"emeter":{"get_realtime":{"voltage":229.5,"current":0.25,"power":57.5,"total":12.5,"err_code":0},"get_daystat":{"day_list":[{"year":2026,"month":12,"day":2,"energy":0.4}],"err_code":0}}}`

func newTestKasa(f *fakeRPC) *kasaDriver {
	d := newKasaDriver(f, "de")
	d.now = func() time.Time { return testNow }
	return d
}

func capsOf(n node) map[string]pluginsdk.Capability {
	m := map[string]pluginsdk.Capability{}
	for _, c := range n.Dev.Capabilities {
		m[c.Key] = c
	}
	return m
}

func keys[V any](m map[string]V) string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return strings.Join(k, ",")
}

func pollOne(t *testing.T, d driver) []node {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	n, err := d.Poll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestKasaPlugWithEnergy(t *testing.T) {
	d := newTestKasa(kasaFake(plugSysinfo, map[string]string{"": emeterNew}))
	nodes := pollOne(t, d)
	if len(nodes) != 1 {
		t.Fatalf("%d nodes", len(nodes))
	}
	n := nodes[0]
	if n.Dev.ExternalID != "50c7bf010203" || n.Dev.Name != "Kaffeemaschine" || n.Dev.Model != "HS110(EU)" || n.Dev.Manufacturer != "TP-Link" {
		t.Fatalf("device %+v", n.Dev)
	}
	if len(n.Dev.Identifiers) != 1 || n.Dev.Identifiers[0] != (pluginsdk.Identifier{Kind: "mac", Value: "50:c7:bf:01:02:03"}) {
		t.Fatalf("identifiers %+v", n.Dev.Identifiers)
	}
	caps := capsOf(n)
	if keys(caps) != "current,energy,energy_today,firmware,led,power,rssi,switch,voltage" {
		t.Fatalf("capabilities: %s", keys(caps))
	}
	if sw := caps["switch"]; sw.Type != pluginsdk.TypeSwitch || sw.DisplayHint != "outlet" || sw.Name != "Steckdose" || !sw.ConfirmsState {
		t.Fatalf("switch %+v", sw)
	}
	if !caps["rssi"].Diagnostic || !caps["firmware"].Diagnostic || !caps["led"].Diagnostic || caps["power"].Diagnostic {
		t.Fatal("diagnostic flags")
	}
	if caps["energy"].Attributes["state_class"] != "total_increasing" || caps["energy"].Attributes["unit"] != "kWh" {
		t.Fatalf("energy attributes %v", caps["energy"].Attributes)
	}
	want := map[string]map[string]any{
		"switch": {"on": true}, "led": {"on": true}, "power": {"value": 120.46}, "voltage": {"value": 230.1},
		"current": {"value": 0.523}, "energy": {"value": 1.234}, "energy_today": {"value": 0.321},
		"rssi": {"value": -61.0}, "firmware": {"value": "1.0.8 Build 151113 Rel.24658"},
	}
	for k, w := range want {
		got := n.States[n.Dev.ExternalID+"/"+k]
		if len(got) != 1 {
			t.Errorf("%s: %v", k, got)
			continue
		}
		for kk, vv := range w {
			if got[kk] != vv {
				t.Errorf("%s.%s = %v, want %v", k, kk, got[kk], vv)
			}
		}
	}
}

func TestKasaPlugOldEmeterUnits(t *testing.T) {
	d := newTestKasa(kasaFake(plugSysinfo, map[string]string{"": emeterOld}))
	n := pollOne(t, d)[0]
	id := n.Dev.ExternalID + "/"
	if n.States[id+"power"]["value"] != 57.5 || n.States[id+"voltage"]["value"] != 229.5 || n.States[id+"energy"]["value"] != 12.5 ||
		n.States[id+"energy_today"]["value"] != 0.4 || n.States[id+"current"]["value"] != 0.25 {
		t.Fatalf("states %v", n.States)
	}
}

func TestKasaPlugWithoutEnergyGetsNoEnergyCapabilities(t *testing.T) {
	info := strings.Replace(strings.Replace(plugSysinfo, `"feature":"TIM:ENE"`, `"feature":"TIM"`, 1), "HS110", "HS100", 1)
	d := newTestKasa(kasaFake(info, nil))
	caps := capsOf(pollOne(t, d)[0])
	if keys(caps) != "firmware,led,rssi,switch" {
		t.Fatalf("capabilities: %s", keys(caps))
	}
}

func TestKasaEnergyReadFailureKeepsCapabilities(t *testing.T) {
	// The device has energy monitoring but the read fails now: the
	// capabilities stay (the core would delete missing ones), without state.
	d := newTestKasa(kasaFake(plugSysinfo, nil))
	n := pollOne(t, d)[0]
	caps := capsOf(n)
	if _, ok := caps["power"]; !ok {
		t.Fatal("power capability dropped")
	}
	if _, ok := n.States[n.Dev.ExternalID+"/power"]; ok {
		t.Fatal("a failed read must have no state")
	}
	if _, ok := n.States[n.Dev.ExternalID+"/switch"]; !ok {
		t.Fatal("the switch state is still known")
	}
}

func TestKasaStripChildrenAreDevices(t *testing.T) {
	d := newTestKasa(kasaFake(stripSysinfo, map[string]string{"8006EEEE00": emeterNew, "8006EEEE01": emeterOld}))
	nodes := pollOne(t, d)
	if len(nodes) != 3 {
		t.Fatalf("%d nodes, want strip + 2 sockets", len(nodes))
	}
	parent, c0, c1 := nodes[0], nodes[1], nodes[2]
	if parent.Dev.ExternalID != "50c7bf112233" || keys(capsOf(parent)) != "firmware,led,rssi" || len(parent.Dev.Identifiers) != 1 {
		t.Fatalf("parent %s %s", parent.Dev.ExternalID, keys(capsOf(parent)))
	}
	if c0.Dev.ExternalID != "50c7bf112233-00" || c0.Dev.Name != "Lötkolben" || c1.Dev.ExternalID != "50c7bf112233-01" {
		t.Fatalf("children %s %s", c0.Dev.ExternalID, c1.Dev.ExternalID)
	}
	if c1.Dev.Name != "Werkbank 2" {
		t.Fatalf("a socket without alias is named after the strip: %q", c1.Dev.Name)
	}
	// A socket must not carry the strip's MAC: the core would merge them.
	for _, c := range []node{c0, c1} {
		if len(c.Dev.Identifiers) != 1 || c.Dev.Identifiers[0].Kind != "serial" {
			t.Fatalf("identifiers %+v", c.Dev.Identifiers)
		}
	}
	if keys(capsOf(c0)) != "current,energy,energy_today,power,switch,voltage" {
		t.Fatalf("socket caps %s", keys(capsOf(c0)))
	}
	if c0.States["50c7bf112233-00/switch"]["on"] != true || c1.States["50c7bf112233-01/switch"]["on"] != false {
		t.Fatalf("socket states %v %v", c0.States, c1.States)
	}
	if c0.States["50c7bf112233-00/power"]["value"] != 120.46 || c1.States["50c7bf112233-01/power"]["value"] != 57.5 {
		t.Fatal("per-socket emeter values")
	}

	// A socket command carries the child context.
	f := d.rpc.(*fakeRPC)
	if err := d.Command(context.Background(), "50c7bf112233-01/switch", "turn_on", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.last(); got != `{"context":{"child_ids":["8006EEEE01"]},"system":{"set_relay_state":{"state":1}}}` {
		t.Fatalf("request %s", got)
	}
	if err := d.Command(context.Background(), "50c7bf112233-00/switch", "toggle", nil); err != nil {
		t.Fatal(err)
	}
	if got := f.last(); got != `{"context":{"child_ids":["8006EEEE00"]},"system":{"set_relay_state":{"state":0}}}` {
		t.Fatalf("toggle request %s", got)
	}
}

func TestKasaPlugCommands(t *testing.T) {
	f := kasaFake(plugSysinfo, map[string]string{"": emeterNew})
	d := newTestKasa(f)
	n := pollOne(t, d)[0]
	id := n.Dev.ExternalID
	ctx := context.Background()
	for _, c := range []struct{ cap, cmd, want string }{
		{"switch", "turn_off", `{"system":{"set_relay_state":{"state":0}}}`},
		{"switch", "turn_on", `{"system":{"set_relay_state":{"state":1}}}`},
		{"switch", "toggle", `{"system":{"set_relay_state":{"state":0}}}`},
		{"led", "turn_off", `{"system":{"set_led_off":{"off":1}}}`},
		{"led", "turn_on", `{"system":{"set_led_off":{"off":0}}}`},
	} {
		if err := d.Command(ctx, id+"/"+c.cap, c.cmd, nil); err != nil {
			t.Fatalf("%s %s: %v", c.cap, c.cmd, err)
		}
		if got := f.last(); got != c.want {
			t.Errorf("%s %s: request %s, want %s", c.cap, c.cmd, got, c.want)
		}
	}
	if err := d.Command(ctx, id+"/switch", "explode", nil); err == nil {
		t.Fatal("unknown command accepted")
	}
	if err := d.Command(ctx, id+"/power", "turn_on", nil); err != pluginsdk.ErrUnavailable {
		t.Fatalf("unknown capability: %v", err)
	}
}

func TestKasaDeviceErrorCode(t *testing.T) {
	f := &fakeRPC{handle: func(req map[string]any) (string, error) {
		if sys, ok := req["system"].(map[string]any); ok {
			if _, ok := sys["get_sysinfo"]; ok {
				return `{"system":{"get_sysinfo":` + plugSysinfo + `}}`, nil
			}
		}
		if _, ok := req["emeter"]; ok {
			return `{"emeter":{"err_code":-1}}`, nil
		}
		return `{"system":{"set_relay_state":{"err_code":-2}}}`, nil
	}}
	d := newTestKasa(f)
	n := pollOne(t, d)[0]
	err := d.Command(context.Background(), n.Dev.ExternalID+"/switch", "turn_on", nil)
	if !isDeviceError(err) || !strings.Contains(err.Error(), "-2") {
		t.Fatalf("got %v", err)
	}
}

func TestKasaDimmer(t *testing.T) {
	f := kasaFake(dimmerSysinfo, nil)
	d := newTestKasa(f)
	n := pollOne(t, d)[0]
	caps := capsOf(n)
	if keys(caps) != "firmware,led,light,rssi" {
		t.Fatalf("capabilities %s", keys(caps))
	}
	l := caps["light"]
	if l.Type != pluginsdk.TypeLight || l.Attributes != nil {
		t.Fatalf("light %+v", l)
	}
	st := n.States[n.Dev.ExternalID+"/light"]
	if st["on"] != true || st["brightness"] != 70.0 || len(st) != 2 {
		t.Fatalf("state %v", st)
	}
	if n.States[n.Dev.ExternalID+"/led"]["on"] != false {
		t.Fatal("led_off=1 means the LED is off")
	}
	ctx := context.Background()
	id := n.Dev.ExternalID + "/light"
	if err := d.Command(ctx, id, "set_brightness", map[string]any{"value": 35.0}); err != nil {
		t.Fatal(err)
	}
	reqs := f.requests()
	if reqs[len(reqs)-1] != `{"smartlife.iot.dimmer":{"set_brightness":{"brightness":35}}}` ||
		reqs[len(reqs)-2] != `{"system":{"set_relay_state":{"state":1}}}` {
		t.Fatalf("requests %v", reqs)
	}
	if err := d.Command(ctx, id, "set_brightness", map[string]any{"value": 0.0}); err != nil {
		t.Fatal(err)
	}
	if f.last() != `{"system":{"set_relay_state":{"state":0}}}` {
		t.Fatalf("brightness 0 must switch off: %s", f.last())
	}
	for _, bad := range []map[string]any{{"value": 101.0}, {"value": -1.0}, {"value": "x"}, {}} {
		if err := d.Command(ctx, id, "set_brightness", bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	if err := d.Command(ctx, id, "set_color_temp", map[string]any{"kelvin": 3000.0}); err == nil {
		t.Fatal("a dimmer has no color temperature")
	}
}

func TestKasaColorBulb(t *testing.T) {
	f := kasaFake(bulbSysinfo, nil)
	d := newTestKasa(f)
	n := pollOne(t, d)[0]
	caps := capsOf(n)
	if keys(caps) != "firmware,light,rssi" {
		t.Fatalf("capabilities %s", keys(caps))
	}
	a := caps["light"].Attributes
	if a["min_kelvin"] != 2500.0 || a["max_kelvin"] != 9000.0 {
		t.Fatalf("kelvin range %v", a)
	}
	if modes, _ := a["color_modes"].([]string); strings.Join(modes, ",") != "color_temp,hs" {
		t.Fatalf("color modes %v", a["color_modes"])
	}
	if n.Dev.ExternalID != "b0a7b9010203" {
		t.Fatalf("id %s", n.Dev.ExternalID)
	}
	// Off: the stored default state shows brightness and color.
	st := n.States[n.Dev.ExternalID+"/light"]
	if st["on"] != false || st["brightness"] != 40.0 || st["color"] != hsToHex(120, 50) {
		t.Fatalf("state %v", st)
	}
	if _, ok := st["color_temp"]; ok {
		t.Fatal("no color temperature in color mode")
	}
	ctx := context.Background()
	id := n.Dev.ExternalID + "/light"
	cases := []struct {
		cmd  string
		args map[string]any
		want string
	}{
		{"turn_on", nil, `{"smartlife.iot.smartbulb.lightingservice":{"transition_light_state":{"on_off":1}}}`},
		{"turn_off", nil, `{"smartlife.iot.smartbulb.lightingservice":{"transition_light_state":{"on_off":0}}}`},
		{"set_brightness", map[string]any{"value": 25.0}, `{"smartlife.iot.smartbulb.lightingservice":{"transition_light_state":{"brightness":25,"ignore_default":1,"on_off":1}}}`},
		{"set_color_temp", map[string]any{"kelvin": 4000.0}, `{"smartlife.iot.smartbulb.lightingservice":{"transition_light_state":{"color_temp":4000,"ignore_default":1,"on_off":1}}}`},
		{"set_color", map[string]any{"rgb": "#ff0000"}, `{"smartlife.iot.smartbulb.lightingservice":{"transition_light_state":{"color_temp":0,"hue":0,"ignore_default":1,"on_off":1,"saturation":100}}}`},
	}
	for _, c := range cases {
		if err := d.Command(ctx, id, c.cmd, c.args); err != nil {
			t.Fatalf("%s: %v", c.cmd, err)
		}
		if got := f.last(); got != c.want {
			t.Errorf("%s: %s\nwant %s", c.cmd, got, c.want)
		}
	}
	for _, bad := range []map[string]any{{"kelvin": 2000.0}, {"kelvin": 9500.0}, {"kelvin": "warm"}} {
		if err := d.Command(ctx, id, "set_color_temp", bad); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	for _, bad := range []string{"red", "#fff", "#gggggg", ""} {
		if err := d.Command(ctx, id, "set_color", map[string]any{"rgb": bad}); err == nil {
			t.Errorf("accepted color %q", bad)
		}
	}
}

func TestKasaBulbColorConfirmation(t *testing.T) {
	// After set_color the bulb reports integer hue/saturation; the requested
	// hex is reported back while they match, so the core confirms the command.
	f := kasaFake(bulbSysinfo, nil)
	d := newTestKasa(f)
	id := pollOne(t, d)[0].Dev.ExternalID + "/light"
	if err := d.Command(context.Background(), id, "set_color", map[string]any{"rgb": "#336699"}); err != nil {
		t.Fatal(err)
	}
	h, s, _ := hexToHS("#336699")
	f.handle = func(map[string]any) (string, error) {
		return `{"system":{"get_sysinfo":{"model":"KL130B(EU)","deviceId":"8012BBBB","mic_type":"IOT.SMARTBULB","mic_mac":"B0A7B9010203",` +
			`"is_dimmable":1,"is_color":1,"is_variable_color_temp":1,"light_state":{"on_off":1,"hue":` + itoa(h) + `,"saturation":` + itoa(s) +
			`,"color_temp":0,"brightness":40},"err_code":0}}}`, nil
	}
	st := pollOne(t, d)[0].States[id]
	if st["color"] != "#336699" {
		t.Fatalf("color %v", st["color"])
	}
	// Changed elsewhere: back to the computed value.
	f.handle = func(map[string]any) (string, error) { return `{"system":{"get_sysinfo":` + bulbSysinfo + `}}`, nil }
	if st := pollOne(t, d)[0].States[id]; st["color"] != hsToHex(120, 50) {
		t.Fatalf("color %v", st["color"])
	}
}

func TestKasaWhiteBulb(t *testing.T) {
	d := newTestKasa(kasaFake(bulbOnSysinfo, nil))
	n := pollOne(t, d)[0]
	a := capsOf(n)["light"].Attributes
	if a["min_kelvin"] != 2700.0 || a["max_kelvin"] != 6500.0 {
		t.Fatalf("range %v", a)
	}
	if modes, _ := a["color_modes"].([]string); strings.Join(modes, ",") != "color_temp" {
		t.Fatalf("modes %v", a["color_modes"])
	}
	st := n.States[n.Dev.ExternalID+"/light"]
	if st["on"] != true || st["brightness"] != 55.0 || st["color_temp"] != 2800.0 {
		t.Fatalf("state %v", st)
	}
	if _, ok := st["color"]; ok {
		t.Fatal("a white bulb has no color")
	}
	if err := d.Command(context.Background(), n.Dev.ExternalID+"/light", "set_color", map[string]any{"rgb": "#ff0000"}); err == nil {
		t.Fatal("set_color on a white bulb")
	}
}

func TestKasaToggleBulb(t *testing.T) {
	f := kasaFake(bulbOnSysinfo, nil)
	d := newTestKasa(f)
	id := pollOne(t, d)[0].Dev.ExternalID + "/light"
	if err := d.Command(context.Background(), id, "toggle", nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.last(), `"on_off":0`) {
		t.Fatalf("toggle of an on bulb: %s", f.last())
	}
}

func TestKasaPollErrors(t *testing.T) {
	bad := map[string]string{
		"not json":    `<html>`,
		"module err":  `{"system":{"err_code":-1}}`,
		"no identity": `{"system":{"get_sysinfo":{"alias":"x","err_code":0}}}`,
		"err code":    `{"system":{"get_sysinfo":{"err_code":-3}}}`,
	}
	for name, out := range bad {
		t.Run(name, func(t *testing.T) {
			d := newTestKasa(&fakeRPC{handle: func(map[string]any) (string, error) { return out, nil }})
			if _, err := d.Poll(context.Background()); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestKelvinRangeFor(t *testing.T) {
	for model, want := range map[string]kelvinRange{
		"KL130B(EU)": {2500, 9000}, "LB130": {2500, 9000}, "KL430(UN)": {2500, 9000},
		"KL125(EU)": {2500, 6500}, "KL120B(EU)": {2700, 6500}, "unknown": {2700, 6500},
	} {
		if got := kelvinRangeFor(model); got != want {
			t.Errorf("%s: %v, want %v", model, got, want)
		}
	}
}

func TestColorConversions(t *testing.T) {
	for _, c := range []struct {
		h, s float64
		hex  string
	}{{0, 100, "#ff0000"}, {120, 100, "#00ff00"}, {240, 100, "#0000ff"}, {0, 0, "#ffffff"}, {60, 100, "#ffff00"}, {360, 100, "#ff0000"}} {
		if got := hsToHex(c.h, c.s); got != c.hex {
			t.Errorf("hsToHex(%v,%v) = %s, want %s", c.h, c.s, got, c.hex)
		}
	}
	for hex, want := range map[string][2]int{"#ff0000": {0, 100}, "#00ff00": {120, 100}, "#0000ff": {240, 100}, "#ffffff": {0, 0}, "#808080": {0, 0}} {
		h, s, ok := hexToHS(hex)
		if !ok || h != want[0] || s != want[1] {
			t.Errorf("hexToHS(%s) = %d,%d,%v, want %v", hex, h, s, ok, want)
		}
	}
	if _, _, ok := hexToHS("ff0000"); ok {
		t.Error("hex without # accepted")
	}
}
