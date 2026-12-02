package main

import (
	"context"
	"math"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

const manufacturer = "TP-Link"

// node is one device as reported to the core with the current state of its
// capabilities. A capability without an entry in States could not be read
// this time (it is reported unavailable, never dropped: capabilities left out
// of a device report are removed by the core).
type node struct {
	Dev    pluginsdk.Device
	States map[string]map[string]any
}

// driver talks to one physical device (which may be several nodes: a power
// strip's sockets).
type driver interface {
	Poll(ctx context.Context) ([]node, error)
	Command(ctx context.Context, extCapID, name string, args map[string]any) error
	Close()
}

// builder assembles a node.
type builder struct {
	locale string
	n      node
}

func newBuilder(locale, id, name, model, mac string, parentMAC bool) *builder {
	b := &builder{locale: locale}
	b.n.Dev = pluginsdk.Device{ExternalID: id, Name: name, Manufacturer: manufacturer, Model: model}
	if mac != "" && parentMAC {
		b.n.Dev.Identifiers = []pluginsdk.Identifier{{Kind: "mac", Value: colonMAC(mac)}}
	}
	b.n.States = map[string]map[string]any{}
	return b
}

// add appends a capability; its external ID is the device ID plus the key.
// state may be nil (not readable now).
func (b *builder) add(c pluginsdk.Capability, state map[string]any) string {
	c.ExternalID = b.n.Dev.ExternalID + "/" + c.Key
	if c.Name == "" {
		c.Name = text(b.locale, c.Key)
	}
	b.n.Dev.Capabilities = append(b.n.Dev.Capabilities, c)
	if state != nil {
		b.n.States[c.ExternalID] = state
	}
	return c.ExternalID
}

func (b *builder) sensor(key, unit string, v *float64, total bool, decimals int) {
	attrs := map[string]any{"unit": unit}
	if total {
		attrs["state_class"] = "total_increasing"
	}
	var st map[string]any
	if v != nil {
		st = map[string]any{"value": round(*v, decimals)}
	}
	b.add(pluginsdk.Capability{Key: key, Type: pluginsdk.TypeSensor, Attributes: attrs}, st)
}

// measurements are the energy readings a device reports (nil: not reported
// now). has says which capabilities the device has at all.
type measurements struct {
	Power, Voltage, Current, Total, Today, Month *float64
}

type measureSet struct{ Power, Voltage, Current, Total, Today, Month bool }

func (b *builder) measurements(has measureSet, m measurements) {
	if has.Power {
		b.sensor("power", "W", m.Power, false, 2)
	}
	if has.Voltage {
		b.sensor("voltage", "V", m.Voltage, false, 1)
	}
	if has.Current {
		b.sensor("current", "A", m.Current, false, 3)
	}
	if has.Total {
		b.sensor("energy", "kWh", m.Total, true, 3)
	}
	if has.Today {
		b.sensor("energy_today", "kWh", m.Today, true, 3)
	}
	if has.Month {
		b.sensor("energy_month", "kWh", m.Month, true, 3)
	}
}

// diagnostics adds Wi-Fi signal and firmware (disabled by default in the
// core).
func (b *builder) diagnostics(rssi *float64, firmware string) {
	var st map[string]any
	if rssi != nil {
		st = map[string]any{"value": round(*rssi, 0)}
	}
	b.add(pluginsdk.Capability{Key: "rssi", Type: pluginsdk.TypeSensor, Diagnostic: true,
		Attributes: map[string]any{"unit": "dBm"}}, st)
	if firmware != "" {
		b.add(pluginsdk.Capability{Key: "firmware", Type: pluginsdk.TypeSensor, Diagnostic: true},
			map[string]any{"value": firmware})
	}
}

func round(v float64, decimals int) float64 {
	p := math.Pow(10, float64(decimals))
	return math.Round(v*p) / p
}

func ptr[T any](v T) *T { return &v }

// numArg reads a numeric command argument.
func numArg(args map[string]any, name string) (float64, error) {
	v, ok := args[name].(float64)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, pluginsdk.Errorf("invalid_args", "argument %q must be a number", name)
	}
	return v, nil
}

func rangeArg(args map[string]any, name string, lo, hi float64) (float64, error) {
	v, err := numArg(args, name)
	if err != nil {
		return 0, err
	}
	if v < lo || v > hi {
		return 0, pluginsdk.Errorf("invalid_args", "argument %q must be between %v and %v", name, lo, hi)
	}
	return v, nil
}

// kelvinRange is the color temperature range of a light.
type kelvinRange struct{ Min, Max float64 }

func (r kelvinRange) valid() bool { return r.Min > 0 && r.Max > r.Min }

func (r kelvinRange) check(args map[string]any) (float64, error) {
	k, err := numArg(args, "kelvin")
	if err != nil {
		return 0, err
	}
	if r.valid() && (k < r.Min || k > r.Max) {
		// Not clamped: a clamped value could not be confirmed against the
		// kelvin the user asked for.
		return 0, pluginsdk.Errorf("invalid_args", "argument \"kelvin\" must be between %v and %v for this light", r.Min, r.Max)
	}
	return math.Round(k), nil
}

// lightCaps adds a light capability with the attributes of its features.
func (b *builder) lightCap(key string, hasTemp, hasColor bool, kr kelvinRange, state map[string]any) string {
	attrs := map[string]any{}
	var modes []string
	if hasTemp {
		modes = append(modes, "color_temp")
		if kr.valid() {
			attrs["min_kelvin"], attrs["max_kelvin"] = kr.Min, kr.Max
		}
	}
	if hasColor {
		modes = append(modes, "hs")
	}
	if len(modes) > 0 {
		attrs["color_modes"] = modes
	}
	c := pluginsdk.Capability{Key: key, Type: pluginsdk.TypeLight, DisplayHint: "light", ConfirmsState: true}
	if len(attrs) > 0 {
		c.Attributes = attrs
	}
	return b.add(c, state)
}
