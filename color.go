package main

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var hexColorRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// hsToHex converts hue (0–360) and saturation (0–100) at full value to
// "#rrggbb"; the brightness of a light is a separate value.
func hsToHex(h, s float64) string {
	h = math.Mod(math.Mod(h, 360)+360, 360)
	s = math.Max(0, math.Min(100, s)) / 100
	c := s
	x := c * (1 - math.Abs(math.Mod(h/60, 2)-1))
	m := 1 - c
	var r, g, b float64
	switch {
	case h < 60:
		r, g, b = c, x, 0
	case h < 120:
		r, g, b = x, c, 0
	case h < 180:
		r, g, b = 0, c, x
	case h < 240:
		r, g, b = 0, x, c
	case h < 300:
		r, g, b = x, 0, c
	default:
		r, g, b = c, 0, x
	}
	q := func(v float64) int { return int(math.Round((v + m) * 255)) }
	return fmt.Sprintf("#%02x%02x%02x", q(r), q(g), q(b))
}

// hexToHS converts "#rrggbb" to hue (0–360) and saturation (0–100); the
// value (brightness) of the color is ignored.
func hexToHS(hex string) (h, s int, ok bool) {
	if !hexColorRE.MatchString(hex) {
		return 0, 0, false
	}
	v, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil {
		return 0, 0, false
	}
	r, g, b := float64(v>>16&0xff)/255, float64(v>>8&0xff)/255, float64(v&0xff)/255
	mx, mn := math.Max(r, math.Max(g, b)), math.Min(r, math.Min(g, b))
	d := mx - mn
	var hue float64
	switch {
	case d == 0:
		hue = 0
	case mx == r:
		hue = 60 * math.Mod((g-b)/d, 6)
	case mx == g:
		hue = 60 * ((b-r)/d + 2)
	default:
		hue = 60 * ((r-g)/d + 4)
	}
	if hue < 0 {
		hue += 360
	}
	sat := 0.0
	if mx > 0 {
		sat = d / mx * 100
	}
	return int(math.Round(hue)) % 360, int(math.Round(sat)), true
}

// colorMemo remembers the color a command asked for. A light stores hue and
// saturation as integers, so converting them back rarely gives the same hex
// the user picked; the core confirms a command by comparing the reported
// color with the requested one, so the requested hex is reported as long as
// the light still shows the hue and saturation it was converted to.
type colorMemo struct {
	hex  string
	h, s int
}

func (m colorMemo) report(h, s float64) string {
	if m.hex != "" && int(math.Round(h)) == m.h && int(math.Round(s)) == m.s {
		return m.hex
	}
	return hsToHex(h, s)
}
