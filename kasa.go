package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

// The Kasa "IOT" protocol: JSON documents {module: {method: params}}, carried
// either by the obfuscated TCP transport (legacy) or by KLAP (newer Kasa
// firmware). Written from the public protocol descriptions.

const (
	modSystem = "system"
	modEmeter = "emeter"
	modBulb   = "smartlife.iot.smartbulb.lightingservice"
	modDimmer = "smartlife.iot.dimmer"
)

type kasaSysinfo struct {
	Alias      string      `json:"alias"`
	DevName    string      `json:"dev_name"`
	Model      string      `json:"model"`
	SWVer      string      `json:"sw_ver"`
	MAC        string      `json:"mac"`
	MicMAC     string      `json:"mic_mac"`
	DeviceID   string      `json:"deviceId"`
	Feature    string      `json:"feature"`
	Type       string      `json:"type"`
	MicType    string      `json:"mic_type"`
	ErrCode    int         `json:"err_code"`
	RSSI       *float64    `json:"rssi"`
	RelayState *int        `json:"relay_state"`
	LedOff     *int        `json:"led_off"`
	Brightness *float64    `json:"brightness"`
	Children   []kasaChild `json:"children"`
	LightState *kasaLight  `json:"light_state"`
	Dimmable   int         `json:"is_dimmable"`
	Color      int         `json:"is_color"`
	VarTemp    int         `json:"is_variable_color_temp"`
}

type kasaChild struct {
	ID    string `json:"id"`
	Alias string `json:"alias"`
	State *int   `json:"state"`
}

type kasaLight struct {
	OnOff      int        `json:"on_off"`
	Hue        float64    `json:"hue"`
	Saturation float64    `json:"saturation"`
	ColorTemp  float64    `json:"color_temp"`
	Brightness float64    `json:"brightness"`
	Dft        *kasaLight `json:"dft_on_state"`
}

func (s kasaSysinfo) isBulb() bool {
	return s.LightState != nil || strings.Contains(strings.ToUpper(s.MicType+s.Type), "SMARTBULB")
}

func (s kasaSysinfo) hasEmeter() bool {
	return strings.Contains(strings.ToUpper(s.Feature), "ENE")
}

// identity is the stable ID of the device: its MAC, else its device ID.
func (s kasaSysinfo) identity() string {
	if m := normalizeMAC(firstNonEmpty(s.MAC, s.MicMAC)); m != "" {
		return m
	}
	return strings.ToLower(s.DeviceID)
}

// kelvinRangeFor is the color temperature range of a bulb model. Assumed
// from the models' published specifications, not read from the device.
func kelvinRangeFor(model string) kelvinRange {
	m := strings.ToUpper(model)
	for _, p := range []string{"KL130", "LB130", "KL430", "KL420", "KL400"} {
		if strings.HasPrefix(m, p) {
			return kelvinRange{2500, 9000}
		}
	}
	if strings.HasPrefix(m, "KL125") {
		return kelvinRange{2500, 6500}
	}
	return kelvinRange{2700, 6500}
}

type kasaBind struct {
	kind    string // relay, dimmer, bulb, led
	childID string // context child id for a strip's socket
	// Features of a bulb.
	dimmable, color bool
	kelvin          kelvinRange
}

// kasaDriver is one Kasa IOT device.
type kasaDriver struct {
	rpc    rpc
	locale string
	now    func() time.Time

	mu     sync.Mutex
	binds  map[string]kasaBind
	last   map[string]map[string]any
	colors map[string]colorMemo
}

func newKasaDriver(r rpc, locale string) *kasaDriver {
	return &kasaDriver{rpc: r, locale: locale, now: time.Now, binds: map[string]kasaBind{},
		last: map[string]map[string]any{}, colors: map[string]colorMemo{}}
}

func (d *kasaDriver) Close() { d.rpc.Close() }

// call sends a request and returns the answer per module.
func (d *kasaDriver) call(ctx context.Context, req map[string]any) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out, err := d.rpc.Do(ctx, b)
	if err != nil {
		return nil, err
	}
	var res map[string]json.RawMessage
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, errors.New("device answer is not JSON")
	}
	return res, nil
}

// result extracts module.method from an answer and checks its err_code.
func result(res map[string]json.RawMessage, module, method string) (json.RawMessage, error) {
	var mod map[string]json.RawMessage
	if json.Unmarshal(res[module], &mod) != nil {
		return nil, fmt.Errorf("answer has no %s module", module)
	}
	raw, ok := mod[method]
	if !ok {
		// A module error looks like {"err_code": -1, "err_msg": "..."}.
		if c := errCodeOf(res[module]); c != 0 {
			return nil, &deviceError{code: c}
		}
		return nil, fmt.Errorf("answer has no %s.%s", module, method)
	}
	if c := errCodeOf(raw); c != 0 {
		return nil, &deviceError{code: c}
	}
	return raw, nil
}

func errCodeOf(raw json.RawMessage) int {
	var e struct {
		ErrCode int `json:"err_code"`
	}
	_ = json.Unmarshal(raw, &e)
	return e.ErrCode
}

// deviceError is an error code the device answered with.
type deviceError struct{ code int }

func (e *deviceError) Error() string { return fmt.Sprintf("device returned error code %d", e.code) }

type kasaRealtime struct {
	Power, Voltage, Current, Total         *float64
	PowerMW, VoltageMV, CurrentMA, TotalWh *float64
}

func (r *kasaRealtime) UnmarshalJSON(b []byte) error {
	var a struct {
		Power     *float64 `json:"power"`
		Voltage   *float64 `json:"voltage"`
		Current   *float64 `json:"current"`
		Total     *float64 `json:"total"`
		PowerMW   *float64 `json:"power_mw"`
		VoltageMV *float64 `json:"voltage_mv"`
		CurrentMA *float64 `json:"current_ma"`
		TotalWh   *float64 `json:"total_wh"`
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*r = kasaRealtime{a.Power, a.Voltage, a.Current, a.Total, a.PowerMW, a.VoltageMV, a.CurrentMA, a.TotalWh}
	return nil
}

// measurements converts to W, V, A, kWh (newer firmware reports milli units
// and Wh, older whole units and kWh).
func (r kasaRealtime) measurements() measurements {
	conv := func(milli, whole *float64, div float64) *float64 {
		switch {
		case milli != nil:
			return ptr(*milli / div)
		case whole != nil:
			return whole
		}
		return nil
	}
	m := measurements{
		Power:   conv(r.PowerMW, r.Power, 1000),
		Voltage: conv(r.VoltageMV, r.Voltage, 1000),
		Current: conv(r.CurrentMA, r.Current, 1000),
	}
	switch {
	case r.TotalWh != nil:
		m.Total = ptr(*r.TotalWh / 1000)
	case r.Total != nil:
		m.Total = r.Total
	}
	return m
}

// emeter reads the realtime values and today's energy; ctxChild is the
// strip socket's child ID (empty for the whole device). A failed part stays
// nil.
func (d *kasaDriver) emeter(ctx context.Context, ctxChild string) measurements {
	now := d.now()
	req := map[string]any{modEmeter: map[string]any{
		"get_realtime": map[string]any{},
		"get_daystat":  map[string]any{"month": int(now.Month()), "year": now.Year()},
	}}
	if ctxChild != "" {
		req["context"] = map[string]any{"child_ids": []string{ctxChild}}
	}
	res, err := d.call(ctx, req)
	if err != nil {
		return measurements{}
	}
	var m measurements
	if raw, err := result(res, modEmeter, "get_realtime"); err == nil {
		var rt kasaRealtime
		if json.Unmarshal(raw, &rt) == nil {
			m = rt.measurements()
		}
	}
	if raw, err := result(res, modEmeter, "get_daystat"); err == nil {
		var ds struct {
			Days []struct {
				Year     int      `json:"year"`
				Month    int      `json:"month"`
				Day      int      `json:"day"`
				EnergyWh *float64 `json:"energy_wh"`
				Energy   *float64 `json:"energy"`
			} `json:"day_list"`
		}
		if json.Unmarshal(raw, &ds) == nil {
			today := 0.0
			for _, e := range ds.Days {
				if e.Year == now.Year() && e.Month == int(now.Month()) && e.Day == now.Day() {
					switch {
					case e.EnergyWh != nil:
						today += *e.EnergyWh / 1000
					case e.Energy != nil:
						today += *e.Energy
					}
				}
			}
			// A day without an entry has used nothing yet.
			m.Today = ptr(today)
		}
	}
	return m
}

func (d *kasaDriver) Poll(ctx context.Context) ([]node, error) {
	res, err := d.call(ctx, map[string]any{modSystem: map[string]any{"get_sysinfo": map[string]any{}}})
	if err != nil {
		return nil, err
	}
	raw, err := result(res, modSystem, "get_sysinfo")
	if err != nil {
		return nil, err
	}
	var info kasaSysinfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, errors.New("system info is not readable")
	}
	id := info.identity()
	if id == "" {
		return nil, errors.New("device reports no MAC address or device ID")
	}
	name := firstNonEmpty(strings.TrimSpace(info.Alias), info.Model, info.DevName, id)

	binds := map[string]kasaBind{}
	last := map[string]map[string]any{}

	var nodes []node
	switch {
	case info.isBulb():
		nodes = d.bulbNodes(id, name, info, binds, last)
	case len(info.Children) > 0:
		nodes = d.stripNodes(ctx, id, name, info, binds, last)
	default:
		nodes = d.plugNodes(ctx, id, name, info, binds, last)
	}

	d.mu.Lock()
	d.binds, d.last = binds, last
	d.mu.Unlock()
	return nodes, nil
}

func relay(info kasaSysinfo) *bool {
	if info.RelayState == nil {
		return nil
	}
	return ptr(*info.RelayState != 0)
}

func (d *kasaDriver) ledCap(b *builder, info kasaSysinfo, binds map[string]kasaBind, last map[string]map[string]any) {
	if info.LedOff == nil {
		return
	}
	st := map[string]any{"on": *info.LedOff == 0}
	ext := b.add(pluginsdk.Capability{Key: "led", Type: pluginsdk.TypeSwitch, Diagnostic: true, ConfirmsState: true}, st)
	binds[ext] = kasaBind{kind: "led"}
	last[ext] = st
}

func (d *kasaDriver) plugNodes(ctx context.Context, id, name string, info kasaSysinfo, binds map[string]kasaBind, last map[string]map[string]any) []node {
	b := newBuilder(d.locale, id, name, info.Model, id, true)
	on := relay(info)
	if info.Brightness != nil {
		// A dimmer: a light for the core.
		var st map[string]any
		if on != nil {
			st = map[string]any{"on": *on, "brightness": round(*info.Brightness, 0)}
		}
		ext := b.lightCap("light", false, false, kelvinRange{}, st)
		binds[ext] = kasaBind{kind: "dimmer"}
		last[ext] = st
	} else {
		var st map[string]any
		if on != nil {
			st = map[string]any{"on": *on}
		}
		ext := b.add(pluginsdk.Capability{Key: "switch", Name: text(d.locale, "outlet"), Type: pluginsdk.TypeSwitch,
			DisplayHint: "outlet", ConfirmsState: true}, st)
		binds[ext] = kasaBind{kind: "relay"}
		last[ext] = st
	}
	if info.hasEmeter() {
		b.measurements(measureSet{true, true, true, true, true, false}, d.emeter(ctx, ""))
	}
	d.ledCap(b, info, binds, last)
	b.diagnostics(info.RSSI, info.SWVer)
	return []node{b.n}
}

func (d *kasaDriver) stripNodes(ctx context.Context, id, name string, info kasaSysinfo, binds map[string]kasaBind, last map[string]map[string]any) []node {
	parent := newBuilder(d.locale, id, name, info.Model, id, true)
	d.ledCap(parent, info, binds, last)
	parent.diagnostics(info.RSSI, info.SWVer)
	nodes := []node{parent.n}
	for i, ch := range info.Children {
		suffix := strings.TrimPrefix(ch.ID, info.DeviceID)
		if suffix == "" || suffix == ch.ID {
			suffix = fmt.Sprintf("%02d", i)
		}
		cname := firstNonEmpty(strings.TrimSpace(ch.Alias), fmt.Sprintf("%s %d", name, i+1))
		cb := newBuilder(d.locale, id+"-"+strings.ToLower(suffix), cname, info.Model, id, false)
		cb.n.Dev.Identifiers = []pluginsdk.Identifier{{Kind: "serial", Value: strings.ToLower(ch.ID)}}
		var st map[string]any
		if ch.State != nil {
			st = map[string]any{"on": *ch.State != 0}
		}
		ext := cb.add(pluginsdk.Capability{Key: "switch", Name: text(d.locale, "outlet"), Type: pluginsdk.TypeSwitch,
			DisplayHint: "outlet", ConfirmsState: true}, st)
		binds[ext] = kasaBind{kind: "relay", childID: ch.ID}
		last[ext] = st
		if info.hasEmeter() {
			cb.measurements(measureSet{true, true, true, true, true, false}, d.emeter(ctx, ch.ID))
		}
		nodes = append(nodes, cb.n)
	}
	return nodes
}

func (d *kasaDriver) bulbNodes(id, name string, info kasaSysinfo, binds map[string]kasaBind, last map[string]map[string]any) []node {
	b := newBuilder(d.locale, id, name, info.Model, id, true)
	kr := kelvinRange{}
	if info.VarTemp != 0 {
		kr = kelvinRangeFor(info.Model)
	}
	var st map[string]any
	if ls := info.LightState; ls != nil {
		show := ls
		if ls.OnOff == 0 && ls.Dft != nil {
			show = ls.Dft // an off bulb reports its settings under dft_on_state
		}
		st = map[string]any{"on": ls.OnOff != 0}
		if info.Dimmable != 0 {
			st["brightness"] = round(show.Brightness, 0)
		}
		if info.VarTemp != 0 && show.ColorTemp > 0 {
			st["color_temp"] = round(show.ColorTemp, 0)
		}
		if info.Color != 0 {
			d.mu.Lock()
			memo := d.colors[id+"/light"]
			d.mu.Unlock()
			st["color"] = memo.report(show.Hue, show.Saturation)
		}
	}
	ext := b.lightCap("light", info.VarTemp != 0, info.Color != 0, kr, st)
	binds[ext] = kasaBind{kind: "bulb", dimmable: info.Dimmable != 0, color: info.Color != 0, kelvin: kr}
	last[ext] = st
	b.diagnostics(info.RSSI, info.SWVer)
	return []node{b.n}
}

// send runs one write and checks the device's err_code.
func (d *kasaDriver) send(ctx context.Context, bind kasaBind, module, method string, params map[string]any) error {
	req := map[string]any{module: map[string]any{method: params}}
	if bind.childID != "" {
		req["context"] = map[string]any{"child_ids": []string{bind.childID}}
	}
	res, err := d.call(ctx, req)
	if err != nil {
		return err
	}
	_, err = result(res, module, method)
	return err
}

func (d *kasaDriver) Command(ctx context.Context, extCapID, name string, args map[string]any) error {
	d.mu.Lock()
	bind, ok := d.binds[extCapID]
	cur := d.last[extCapID]
	d.mu.Unlock()
	if !ok {
		return pluginsdk.ErrUnavailable
	}
	onoff := func() (bool, error) {
		switch name {
		case "turn_on":
			return true, nil
		case "turn_off":
			return false, nil
		case "toggle":
			if v, ok := cur["on"].(bool); ok {
				return !v, nil
			}
			return false, pluginsdk.ErrUnavailable
		}
		return false, pluginsdk.Errorf("invalid_args", "unsupported command %q", name)
	}
	flag := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	switch bind.kind {
	case "relay":
		v, err := onoff()
		if err != nil {
			return err
		}
		return d.send(ctx, bind, modSystem, "set_relay_state", map[string]any{"state": flag(v)})
	case "led":
		v, err := onoff()
		if err != nil {
			return err
		}
		return d.send(ctx, bind, modSystem, "set_led_off", map[string]any{"off": flag(!v)})
	case "dimmer":
		if name == "set_brightness" {
			v, err := rangeArg(args, "value", 0, 100)
			if err != nil {
				return err
			}
			if v == 0 {
				return d.send(ctx, bind, modSystem, "set_relay_state", map[string]any{"state": 0})
			}
			if err := d.send(ctx, bind, modSystem, "set_relay_state", map[string]any{"state": 1}); err != nil {
				return err
			}
			return d.send(ctx, bind, modDimmer, "set_brightness", map[string]any{"brightness": int(math.Round(v))})
		}
		v, err := onoff()
		if err != nil {
			return err
		}
		return d.send(ctx, bind, modSystem, "set_relay_state", map[string]any{"state": flag(v)})
	case "bulb":
		return d.bulbCommand(ctx, bind, extCapID, name, args, cur)
	}
	return pluginsdk.Errorf("invalid_args", "unsupported command %q", name)
}

func (d *kasaDriver) bulbCommand(ctx context.Context, bind kasaBind, extCapID, name string, args map[string]any, cur map[string]any) error {
	rng := bind.kelvin
	set := func(p map[string]any) error {
		return d.send(ctx, bind, modBulb, "transition_light_state", p)
	}
	switch name {
	case "turn_on":
		return set(map[string]any{"on_off": 1})
	case "turn_off":
		return set(map[string]any{"on_off": 0})
	case "toggle":
		v, ok := cur["on"].(bool)
		if !ok {
			return pluginsdk.ErrUnavailable
		}
		if v {
			return set(map[string]any{"on_off": 0})
		}
		return set(map[string]any{"on_off": 1})
	case "set_brightness":
		if !bind.dimmable {
			return pluginsdk.Errorf("unsupported", "this light cannot be dimmed")
		}
		v, err := rangeArg(args, "value", 0, 100)
		if err != nil {
			return err
		}
		if v == 0 {
			return set(map[string]any{"on_off": 0})
		}
		return set(map[string]any{"on_off": 1, "brightness": int(math.Round(v)), "ignore_default": 1})
	case "set_color_temp":
		if !rng.valid() {
			return pluginsdk.Errorf("unsupported", "this light has no adjustable color temperature")
		}
		k, err := rng.check(args)
		if err != nil {
			return err
		}
		return set(map[string]any{"on_off": 1, "color_temp": int(k), "ignore_default": 1})
	case "set_color":
		if !bind.color {
			return pluginsdk.Errorf("unsupported", "this light has no color")
		}
		hex, _ := args["rgb"].(string)
		h, s, ok := hexToHS(hex)
		if !ok {
			return pluginsdk.Errorf("invalid_args", `argument "rgb" must be "#rrggbb"`)
		}
		if err := set(map[string]any{"on_off": 1, "hue": h, "saturation": s, "color_temp": 0, "ignore_default": 1}); err != nil {
			return err
		}
		d.mu.Lock()
		d.colors[extCapID] = colorMemo{hex: strings.ToLower(hex), h: h, s: s}
		d.mu.Unlock()
		return nil
	}
	return pluginsdk.Errorf("invalid_args", "unsupported command %q", name)
}
