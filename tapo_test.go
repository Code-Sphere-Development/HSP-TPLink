package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

func b64s(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// smartFake answers by method name: results maps a method to its result JSON;
// a method missing from the map answers with error_code -1008.
func smartFake(results map[string]string) *fakeRPC {
	return &fakeRPC{handle: func(req map[string]any) (string, error) {
		m, _ := req["method"].(string)
		if r, ok := results[m]; ok {
			return `{"error_code":0,"result":` + r + `}`, nil
		}
		return `{"error_code":-1008}`, nil
	}}
}

func newTestTapo(f *fakeRPC) *tapoDriver {
	d := newTapoDriver(f, "en")
	d.now = func() time.Time { return testNow }
	return d
}

var p110Info = `{"device_id":"8022AAAA","fw_ver":"1.2.3 Build 230000","hw_ver":"1.0","type":"SMART.TAPOPLUG","model":"P110","mac":"AA-BB-CC-DD-EE-01","nickname":"` +
	b64s("Waschmaschine") + `","device_on":true,"rssi":-55,"signal_level":2}`

const p110Energy = `{"current_power":12345,"today_energy":321,"month_energy":4567,"today_runtime":10}`

func TestTapoPlugWithEnergy(t *testing.T) {
	f := smartFake(map[string]string{"get_device_info": p110Info, "get_energy_usage": p110Energy, "set_device_info": "{}"})
	d := newTestTapo(f)
	n := pollOne(t, d)[0]
	if n.Dev.ExternalID != "aabbccddee01" || n.Dev.Name != "Waschmaschine" || n.Dev.Model != "P110" {
		t.Fatalf("device %+v", n.Dev)
	}
	if n.Dev.Identifiers[0] != (pluginsdk.Identifier{Kind: "mac", Value: "aa:bb:cc:dd:ee:01"}) {
		t.Fatalf("identifiers %+v", n.Dev.Identifiers)
	}
	caps := capsOf(n)
	if keys(caps) != "energy_month,energy_today,firmware,power,rssi,switch" {
		t.Fatalf("capabilities %s", keys(caps))
	}
	if caps["switch"].Name != "Outlet" || caps["power"].Name != "Power" {
		t.Fatal("english names expected")
	}
	id := n.Dev.ExternalID + "/"
	if n.States[id+"switch"]["on"] != true || n.States[id+"power"]["value"] != 12.35 ||
		n.States[id+"energy_today"]["value"] != 0.321 || n.States[id+"energy_month"]["value"] != 4.567 ||
		n.States[id+"rssi"]["value"] != -55.0 || n.States[id+"firmware"]["value"] != "1.2.3 Build 230000" {
		t.Fatalf("states %v", n.States)
	}
	// Commands.
	for _, c := range []struct{ cmd, want string }{
		{"turn_off", `"params":{"device_on":false}`},
		{"turn_on", `"params":{"device_on":true}`},
		{"toggle", `"params":{"device_on":false}`},
	} {
		if err := d.Command(context.Background(), id+"switch", c.cmd, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.last(); !strings.Contains(got, `"method":"set_device_info"`) || !strings.Contains(got, c.want) {
			t.Errorf("%s: %s", c.cmd, got)
		}
	}
	// No credentials or hashes are part of the traffic.
	if strings.Contains(strings.Join(f.requests(), ""), "password") {
		t.Fatal("password in request")
	}
}

func TestTapoPlugWithoutEnergyIsRememberedAsSuch(t *testing.T) {
	info := strings.Replace(p110Info, `"P110"`, `"P100"`, 1)
	f := smartFake(map[string]string{"get_device_info": info})
	d := newTestTapo(f)
	n := pollOne(t, d)[0]
	if keys(capsOf(n)) != "firmware,rssi,switch" {
		t.Fatalf("capabilities %s", keys(capsOf(n)))
	}
	before := len(f.requests())
	pollOne(t, d)
	asked := 0
	for _, r := range f.requests()[before:] {
		if strings.Contains(r, "get_energy_usage") {
			asked++
		}
	}
	if asked != 0 {
		t.Fatalf("the unsupported energy method was asked again %d times", asked)
	}
}

func TestTapoEnergyOutageKeepsCapabilities(t *testing.T) {
	good := true
	f := &fakeRPC{handle: func(req map[string]any) (string, error) {
		switch req["method"] {
		case "get_device_info":
			return `{"error_code":0,"result":` + p110Info + `}`, nil
		case "get_energy_usage":
			if good {
				return `{"error_code":0,"result":` + p110Energy + `}`, nil
			}
			return "", &unreachableError{err: context.DeadlineExceeded}
		}
		return `{"error_code":-1008}`, nil
	}}
	d := newTestTapo(f)
	pollOne(t, d)
	good = false
	n := pollOne(t, d)[0]
	if _, ok := capsOf(n)["power"]; !ok {
		t.Fatal("power dropped after a failed read")
	}
	if _, ok := n.States[n.Dev.ExternalID+"/power"]; ok {
		t.Fatal("no state for a failed read")
	}
}

func p300Fake() *fakeRPC {
	info := `{"device_id":"8022BBBB","fw_ver":"1.0.0","type":"SMART.TAPOPLUG","model":"P300","mac":"AA-BB-CC-DD-EE-02","nickname":"` + b64s("Regal") + `","rssi":-60}`
	kids := `{"child_device_list":[` +
		`{"device_id":"8022BBBB01","nickname":"` + b64s("Lampe") + `","position":0,"device_on":true,"model":"P300","type":"SMART.TAPOPLUG"},` +
		`{"device_id":"8022BBBB02","nickname":"","position":1,"device_on":false,"model":"P300"}],"start_index":0,"sum":2}`
	f := smartFake(map[string]string{"get_device_info": info, "get_child_device_list": kids})
	base := f.handle
	f.handle = func(req map[string]any) (string, error) {
		if req["method"] == "control_child" {
			return `{"error_code":0,"result":{"response_data":{"error_code":0}}}`, nil
		}
		return base(req)
	}
	return f
}

func TestTapoStripChildren(t *testing.T) {
	f := p300Fake()
	d := newTestTapo(f)
	nodes := pollOne(t, d)
	if len(nodes) != 3 {
		t.Fatalf("%d nodes", len(nodes))
	}
	if keys(capsOf(nodes[0])) != "firmware,rssi" || nodes[0].Dev.Name != "Regal" {
		t.Fatalf("parent %s", keys(capsOf(nodes[0])))
	}
	c0, c1 := nodes[1], nodes[2]
	if c0.Dev.ExternalID != "aabbccddee02-01" || c0.Dev.Name != "Lampe" || c1.Dev.ExternalID != "aabbccddee02-02" || c1.Dev.Name != "Regal 2" {
		t.Fatalf("children %s %q / %s %q", c0.Dev.ExternalID, c0.Dev.Name, c1.Dev.ExternalID, c1.Dev.Name)
	}
	if c0.Dev.Identifiers[0].Kind != "serial" || c0.Dev.Identifiers[0].Value != "8022bbbb01" {
		t.Fatalf("identifiers %+v", c0.Dev.Identifiers)
	}
	if c0.States["aabbccddee02-01/switch"]["on"] != true || c1.States["aabbccddee02-02/switch"]["on"] != false {
		t.Fatal("states")
	}
	if err := d.Command(context.Background(), "aabbccddee02-02/switch", "turn_on", nil); err != nil {
		t.Fatal(err)
	}
	var req struct {
		Method string `json:"method"`
		Params struct {
			DeviceID    string `json:"device_id"`
			RequestData struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			} `json:"requestData"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(f.last()), &req); err != nil {
		t.Fatal(err)
	}
	if req.Method != "control_child" || req.Params.DeviceID != "8022BBBB02" || req.Params.RequestData.Method != "set_device_info" ||
		req.Params.RequestData.Params["device_on"] != true {
		t.Fatalf("request %s", f.last())
	}
}

func TestTapoStripChildListFailureIsAnError(t *testing.T) {
	// Once sockets were seen, a missing child list must not turn the strip
	// into a device without sockets.
	f := p300Fake()
	d := newTestTapo(f)
	pollOne(t, d)
	base := f.handle
	f.handle = func(req map[string]any) (string, error) {
		if req["method"] == "get_child_device_list" {
			return `{"error_code":-1}`, nil
		}
		return base(req)
	}
	if _, err := d.Poll(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
}

const l530Info = `{"device_id":"8022CCCC","fw_ver":"1.1.0","type":"SMART.TAPOBULB","model":"L530","mac":"AA-BB-CC-DD-EE-03","nickname":"TGFtcGUgMQ==","device_on":true,"brightness":80,"color_temp":3000,"hue":10,"saturation":20,"color_temp_range":[2500,6500],"rssi":-48}`

func TestTapoColorBulb(t *testing.T) {
	f := smartFake(map[string]string{"get_device_info": l530Info, "set_device_info": "{}"})
	d := newTestTapo(f)
	n := pollOne(t, d)[0]
	if n.Dev.Name != "Lampe 1" {
		t.Fatalf("name %q", n.Dev.Name)
	}
	caps := capsOf(n)
	if keys(caps) != "firmware,light,rssi" {
		t.Fatalf("caps %s", keys(caps))
	}
	a := caps["light"].Attributes
	if a["min_kelvin"] != 2500.0 || a["max_kelvin"] != 6500.0 {
		t.Fatalf("range %v", a)
	}
	if modes, _ := a["color_modes"].([]string); strings.Join(modes, ",") != "color_temp,hs" {
		t.Fatalf("modes %v", a["color_modes"])
	}
	id := n.Dev.ExternalID + "/light"
	st := n.States[id]
	if st["on"] != true || st["brightness"] != 80.0 || st["color_temp"] != 3000.0 || st["color"] != hsToHex(10, 20) {
		t.Fatalf("state %v", st)
	}
	ctx := context.Background()
	for _, c := range []struct {
		cmd  string
		args map[string]any
		want string
	}{
		{"turn_on", nil, `"params":{"device_on":true}`},
		{"set_brightness", map[string]any{"value": 30.0}, `"params":{"brightness":30,"device_on":true}`},
		{"set_brightness", map[string]any{"value": 0.0}, `"params":{"device_on":false}`},
		{"set_color_temp", map[string]any{"kelvin": 2700.0}, `"params":{"color_temp":2700,"device_on":true}`},
		{"set_color", map[string]any{"rgb": "#00ff00"}, `"params":{"color_temp":0,"device_on":true,"hue":120,"saturation":100}`},
	} {
		if err := d.Command(ctx, id, c.cmd, c.args); err != nil {
			t.Fatalf("%s: %v", c.cmd, err)
		}
		if got := f.last(); !strings.Contains(got, `"method":"set_device_info"`) || !strings.Contains(got, c.want) {
			t.Errorf("%s: %s, want %s", c.cmd, got, c.want)
		}
	}
	for _, bad := range []float64{2400, 6600} {
		if err := d.Command(ctx, id, "set_color_temp", map[string]any{"kelvin": bad}); err == nil {
			t.Errorf("accepted %v K", bad)
		}
	}
	if err := d.Command(ctx, id, "set_color", map[string]any{"rgb": "nope"}); err == nil {
		t.Error("accepted a bad color")
	}
}

func TestTapoColorStripAndWhiteBulb(t *testing.T) {
	l900 := `{"device_id":"8022DDDD","type":"SMART.TAPOBULB","model":"L900","mac":"AA-BB-CC-DD-EE-04","nickname":"","device_on":false,"brightness":100,"hue":200,"saturation":50,"color_temp":0,"rssi":-30}`
	n := pollOne(t, newTestTapo(smartFake(map[string]string{"get_device_info": l900})))[0]
	st := n.States[n.Dev.ExternalID+"/light"]
	if st["on"] != false || st["color"] != hsToHex(200, 50) {
		t.Fatalf("state %v", st)
	}
	if _, ok := st["color_temp"]; ok {
		t.Fatal("color mode has no color temperature")
	}
	if n.Dev.Name != "L900" {
		t.Fatalf("a device without nickname is named by its model, got %q", n.Dev.Name)
	}
	l510 := `{"device_id":"8022EEEE","type":"SMART.TAPOBULB","model":"L510","mac":"AA-BB-CC-DD-EE-05","nickname":"","device_on":true,"brightness":10,"rssi":-30}`
	d := newTestTapo(smartFake(map[string]string{"get_device_info": l510}))
	n = pollOne(t, d)[0]
	l := capsOf(n)["light"]
	if l.Attributes != nil {
		t.Fatalf("a dimmable white bulb has no color attributes: %v", l.Attributes)
	}
	if err := d.Command(context.Background(), n.Dev.ExternalID+"/light", "set_color_temp", map[string]any{"kelvin": 3000.0}); err == nil {
		t.Fatal("no color temperature on this bulb")
	}
}

func TestTapoWallSwitchAndDimmer(t *testing.T) {
	sw := `{"device_id":"8022FFFF","type":"SMART.TAPOSWITCH","model":"S500","mac":"AA-BB-CC-DD-EE-06","nickname":"","device_on":true,"rssi":-30}`
	n := pollOne(t, newTestTapo(smartFake(map[string]string{"get_device_info": sw})))[0]
	c := capsOf(n)["switch"]
	if c.Name != "Switch" || c.DisplayHint != "" {
		t.Fatalf("wall switch %+v", c)
	}
	dim := `{"device_id":"8022FFF0","type":"SMART.TAPOSWITCH","model":"S505D","mac":"AA-BB-CC-DD-EE-07","nickname":"","device_on":true,"brightness":60,"rssi":-30}`
	n = pollOne(t, newTestTapo(smartFake(map[string]string{"get_device_info": dim})))[0]
	if capsOf(n)["light"].Type != pluginsdk.TypeLight {
		t.Fatal("a dimmer switch is a light")
	}
}

func TestTapoErrors(t *testing.T) {
	d := newTestTapo(smartFake(nil))
	_, err := d.Poll(context.Background())
	if !isDeviceError(err) {
		t.Fatalf("got %v", err)
	}
	d = newTestTapo(&fakeRPC{handle: func(map[string]any) (string, error) { return "garbage", nil }})
	if _, err := d.Poll(context.Background()); err == nil || isDeviceError(err) {
		t.Fatalf("got %v", err)
	}
	d = newTestTapo(smartFake(map[string]string{"get_device_info": `{"type":"SMART.TAPOPLUG","device_on":true}`}))
	if _, err := d.Poll(context.Background()); err == nil {
		t.Fatal("a device without identity must be an error")
	}
}

func TestDecodeNickname(t *testing.T) {
	for in, want := range map[string]string{
		"":            "",
		b64s("Küche"): "Küche",
		"Plain Name":  "Plain Name",
		base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe}): "//4=",
	} {
		if got := decodeNickname(in); got != want {
			t.Errorf("decodeNickname(%q) = %q, want %q", in, got, want)
		}
	}
}
