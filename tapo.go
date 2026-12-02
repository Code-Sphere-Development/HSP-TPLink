package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

// The "smart" protocol of Tapo devices and newer Kasa firmware: JSON
// {"method", "params"} requests and {"error_code", "result"} answers, carried
// by KLAP. Written from the public protocol descriptions.

// defaultTapoKelvin is used for a light that supports color temperature but
// does not report its range (assumed).
var defaultTapoKelvin = kelvinRange{2500, 6500}

type tapoInfo struct {
	DeviceID       string   `json:"device_id"`
	Type           string   `json:"type"`
	Model          string   `json:"model"`
	FwVer          string   `json:"fw_ver"`
	MAC            string   `json:"mac"`
	Nickname       string   `json:"nickname"`
	DeviceOn       *bool    `json:"device_on"`
	Brightness     *float64 `json:"brightness"`
	ColorTemp      *float64 `json:"color_temp"`
	Hue            *float64 `json:"hue"`
	Saturation     *float64 `json:"saturation"`
	ColorTempRange []int    `json:"color_temp_range"`
	RSSI           *float64 `json:"rssi"`
	Position       *int     `json:"position"`
}

func (i tapoInfo) isLight() bool {
	return i.DeviceOn != nil && (i.Brightness != nil || i.ColorTemp != nil || (i.Hue != nil && i.Saturation != nil))
}

func (i tapoInfo) isPlug() bool { return strings.Contains(strings.ToUpper(i.Type), "PLUG") }

func (i tapoInfo) name() string {
	return firstNonEmpty(decodeNickname(i.Nickname), i.Model)
}

// decodeNickname returns the alias: Tapo sends it base64 encoded.
func decodeNickname(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && utf8.Valid(b) {
		return strings.TrimSpace(string(b))
	}
	return s
}

type tapoBind struct {
	kind    string // switch, light
	childID string // device_id of a strip's socket
	hs      bool
	temp    bool
	dim     bool
	kelvin  kelvinRange
}

type tapoDriver struct {
	rpc    rpc
	locale string
	uuid   string
	now    func() time.Time

	mu       sync.Mutex
	binds    map[string]tapoBind
	last     map[string]map[string]any
	colors   map[string]colorMemo
	energy   int // 0 not known yet, 1 yes, -1 no
	children int // 0 not known yet, 1 yes, -1 no
}

func newTapoDriver(r rpc, locale string) *tapoDriver {
	var u [16]byte
	_, _ = rand.Read(u[:])
	return &tapoDriver{rpc: r, locale: locale, uuid: base64.StdEncoding.EncodeToString(u[:]), now: time.Now,
		binds: map[string]tapoBind{}, last: map[string]map[string]any{}, colors: map[string]colorMemo{}}
}

func (d *tapoDriver) Close() { d.rpc.Close() }

// call runs one method. Device errors come back as *deviceError.
func (d *tapoDriver) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	req := map[string]any{"method": method, "request_time_milis": d.now().UnixMilli(), "terminal_uuid": d.uuid}
	if params != nil {
		req["params"] = params
	}
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	out, err := d.rpc.Do(ctx, b)
	if err != nil {
		return nil, err
	}
	var r struct {
		ErrorCode int             `json:"error_code"`
		Result    json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return nil, errors.New("device answer is not JSON")
	}
	if r.ErrorCode != 0 {
		return nil, &deviceError{code: r.ErrorCode}
	}
	return r.Result, nil
}

func isDeviceError(err error) bool {
	var de *deviceError
	return errors.As(err, &de)
}

func (d *tapoDriver) Poll(ctx context.Context) ([]node, error) {
	raw, err := d.call(ctx, "get_device_info", nil)
	if err != nil {
		return nil, err
	}
	var info tapoInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, errors.New("device info is not readable")
	}
	id := normalizeMAC(info.MAC)
	if id == "" {
		id = strings.ToLower(info.DeviceID)
	}
	if id == "" {
		return nil, errors.New("device reports no MAC address or device ID")
	}

	binds := map[string]tapoBind{}
	last := map[string]map[string]any{}

	// A power strip lists its sockets as children.
	var children []tapoInfo
	d.mu.Lock()
	kids := d.children
	d.mu.Unlock()
	if info.isPlug() && info.DeviceOn == nil && kids != -1 {
		list, err := d.childList(ctx)
		switch {
		case err == nil && len(list) > 0:
			children = list
			d.setChildren(1)
		case kids == 1:
			// The sockets were seen before: no list must not turn the strip
			// into a device without sockets.
			if err == nil {
				err = errors.New("device reports no sockets")
			}
			return nil, err
		case err == nil || isDeviceError(err):
			d.setChildren(-1)
		default:
			return nil, err
		}
	}

	if len(children) > 0 {
		nodes := d.stripNodes(id, info, children, binds, last)
		d.commit(binds, last)
		return nodes, nil
	}
	b := newBuilder(d.locale, id, info.name(), info.Model, id, true)
	if info.DeviceOn != nil {
		d.addControl(b, info, "", binds, last)
		if info.isPlug() {
			has, m := d.readEnergy(ctx)
			b.measurements(has, m)
		}
	}
	b.diagnostics(info.RSSI, info.FwVer)
	d.commit(binds, last)
	return []node{b.n}, nil
}

func (d *tapoDriver) setChildren(v int) {
	d.mu.Lock()
	d.children = v
	d.mu.Unlock()
}

func (d *tapoDriver) commit(binds map[string]tapoBind, last map[string]map[string]any) {
	d.mu.Lock()
	d.binds, d.last = binds, last
	d.mu.Unlock()
}

func (d *tapoDriver) childList(ctx context.Context) ([]tapoInfo, error) {
	raw, err := d.call(ctx, "get_child_device_list", map[string]any{"start_index": 0})
	if err != nil {
		return nil, err
	}
	var r struct {
		List []tapoInfo `json:"child_device_list"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, errors.New("child list is not readable")
	}
	return r.List, nil
}

// readEnergy asks a plug for its power and energy once it is known to be
// able to answer; a device that does not know the method is remembered.
func (d *tapoDriver) readEnergy(ctx context.Context) (measureSet, measurements) {
	d.mu.Lock()
	state := d.energy
	d.mu.Unlock()
	if state == -1 {
		return measureSet{}, measurements{}
	}
	raw, err := d.call(ctx, "get_energy_usage", nil)
	if err != nil {
		if isDeviceError(err) && state == 0 {
			d.mu.Lock()
			d.energy = -1
			d.mu.Unlock()
		}
		return measureSet{Power: state == 1, Today: state == 1, Month: state == 1}, measurements{}
	}
	var u struct {
		CurrentPower *float64 `json:"current_power"` // mW
		TodayEnergy  *float64 `json:"today_energy"`  // Wh
		MonthEnergy  *float64 `json:"month_energy"`  // Wh
	}
	if json.Unmarshal(raw, &u) != nil || (u.CurrentPower == nil && u.TodayEnergy == nil && u.MonthEnergy == nil) {
		return measureSet{Power: state == 1, Today: state == 1, Month: state == 1}, measurements{}
	}
	d.mu.Lock()
	d.energy = 1
	d.mu.Unlock()
	var m measurements
	div := func(v *float64, by float64) *float64 {
		if v == nil {
			return nil
		}
		return ptr(*v / by)
	}
	m.Power, m.Today, m.Month = div(u.CurrentPower, 1000), div(u.TodayEnergy, 1000), div(u.MonthEnergy, 1000)
	return measureSet{Power: true, Today: true, Month: true}, m
}

// addControl adds the switch or light of a device (or of a strip socket).
func (d *tapoDriver) addControl(b *builder, info tapoInfo, childID string, binds map[string]tapoBind, last map[string]map[string]any) {
	on := info.DeviceOn != nil && *info.DeviceOn
	if info.isLight() {
		st := map[string]any{"on": on}
		bind := tapoBind{kind: "light", childID: childID, dim: info.Brightness != nil}
		if info.Brightness != nil {
			st["brightness"] = round(*info.Brightness, 0)
		}
		if info.ColorTemp != nil {
			bind.temp = true
			bind.kelvin = defaultTapoKelvin
			if r := info.ColorTempRange; len(r) == 2 && r[0] > 0 && r[1] > r[0] {
				bind.kelvin = kelvinRange{float64(r[0]), float64(r[1])}
			}
			if *info.ColorTemp > 0 {
				st["color_temp"] = round(*info.ColorTemp, 0)
			}
		}
		key := "light"
		if info.Hue != nil && info.Saturation != nil {
			bind.hs = true
			d.mu.Lock()
			memo := d.colors[b.n.Dev.ExternalID+"/"+key]
			d.mu.Unlock()
			st["color"] = memo.report(*info.Hue, *info.Saturation)
		}
		ext := b.lightCap(key, bind.temp, bind.hs, bind.kelvin, st)
		binds[ext], last[ext] = bind, st
		return
	}
	name, hint := "outlet", "outlet"
	if !info.isPlug() {
		name, hint = "wallswitch", ""
	}
	st := map[string]any{"on": on}
	ext := b.add(pluginsdk.Capability{Key: "switch", Name: text(d.locale, name), Type: pluginsdk.TypeSwitch,
		DisplayHint: hint, ConfirmsState: true}, st)
	binds[ext], last[ext] = tapoBind{kind: "switch", childID: childID}, st
}

func (d *tapoDriver) stripNodes(id string, info tapoInfo, children []tapoInfo, binds map[string]tapoBind, last map[string]map[string]any) []node {
	parent := newBuilder(d.locale, id, info.name(), info.Model, id, true)
	parent.diagnostics(info.RSSI, info.FwVer)
	nodes := []node{parent.n}
	for i, ch := range children {
		pos := i
		if ch.Position != nil {
			pos = *ch.Position
		}
		name := firstNonEmpty(decodeNickname(ch.Nickname), fmt.Sprintf("%s %d", info.name(), pos+1))
		cb := newBuilder(d.locale, fmt.Sprintf("%s-%02d", id, pos+1), name, firstNonEmpty(ch.Model, info.Model), id, false)
		cb.n.Dev.Identifiers = []pluginsdk.Identifier{{Kind: "serial", Value: strings.ToLower(ch.DeviceID)}}
		ch.Type = firstNonEmpty(ch.Type, info.Type)
		d.addControl(cb, ch, ch.DeviceID, binds, last)
		nodes = append(nodes, cb.n)
	}
	return nodes
}

// setInfo writes device properties of the device or of a strip socket.
func (d *tapoDriver) setInfo(ctx context.Context, bind tapoBind, params map[string]any) error {
	if bind.childID == "" {
		_, err := d.call(ctx, "set_device_info", params)
		return err
	}
	raw, err := d.call(ctx, "control_child", map[string]any{"device_id": bind.childID,
		"requestData": map[string]any{"method": "set_device_info", "params": params}})
	if err != nil {
		return err
	}
	var r struct {
		Data struct {
			ErrorCode int `json:"error_code"`
		} `json:"response_data"`
	}
	if json.Unmarshal(raw, &r) == nil && r.Data.ErrorCode != 0 {
		return &deviceError{code: r.Data.ErrorCode}
	}
	return nil
}

func (d *tapoDriver) Command(ctx context.Context, extCapID, name string, args map[string]any) error {
	d.mu.Lock()
	bind, ok := d.binds[extCapID]
	cur := d.last[extCapID]
	d.mu.Unlock()
	if !ok {
		return pluginsdk.ErrUnavailable
	}
	switch name {
	case "turn_on":
		return d.setInfo(ctx, bind, map[string]any{"device_on": true})
	case "turn_off":
		return d.setInfo(ctx, bind, map[string]any{"device_on": false})
	case "toggle":
		v, ok := cur["on"].(bool)
		if !ok {
			return pluginsdk.ErrUnavailable
		}
		return d.setInfo(ctx, bind, map[string]any{"device_on": !v})
	}
	if bind.kind != "light" {
		return pluginsdk.Errorf("invalid_args", "unsupported command %q", name)
	}
	switch name {
	case "set_brightness":
		if !bind.dim {
			return pluginsdk.Errorf("unsupported", "this light cannot be dimmed")
		}
		v, err := rangeArg(args, "value", 0, 100)
		if err != nil {
			return err
		}
		if v == 0 {
			return d.setInfo(ctx, bind, map[string]any{"device_on": false})
		}
		return d.setInfo(ctx, bind, map[string]any{"device_on": true, "brightness": int(math.Round(v))})
	case "set_color_temp":
		if !bind.temp {
			return pluginsdk.Errorf("unsupported", "this light has no adjustable color temperature")
		}
		k, err := bind.kelvin.check(args)
		if err != nil {
			return err
		}
		return d.setInfo(ctx, bind, map[string]any{"device_on": true, "color_temp": int(k)})
	case "set_color":
		if !bind.hs {
			return pluginsdk.Errorf("unsupported", "this light has no color")
		}
		hex, _ := args["rgb"].(string)
		h, s, ok := hexToHS(hex)
		if !ok {
			return pluginsdk.Errorf("invalid_args", `argument "rgb" must be "#rrggbb"`)
		}
		if err := d.setInfo(ctx, bind, map[string]any{"device_on": true, "hue": h, "saturation": s, "color_temp": 0}); err != nil {
			return err
		}
		d.mu.Lock()
		d.colors[extCapID] = colorMemo{hex: strings.ToLower(hex), h: h, s: s}
		d.mu.Unlock()
		return nil
	}
	return pluginsdk.Errorf("invalid_args", "unsupported command %q", name)
}
