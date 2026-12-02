package main

import "strings"

// defaultLocale is used when the core sends no or an unknown language.
const defaultLocale = "de"

// normalizeLocale reduces the system language sent by the core ("de", "en",
// perhaps "de-DE") to a supported one; anything else becomes "de".
func normalizeLocale(locale string) string {
	l := strings.ToLower(strings.TrimSpace(locale))
	if i := strings.IndexAny(l, "-_"); i > 0 {
		l = l[:i]
	}
	if l == "de" || l == "en" {
		return l
	}
	return defaultLocale
}

// Capability names by key. Device names are the aliases the user gave in the
// Kasa/Tapo app and are never translated.
var textDE = map[string]string{
	"outlet": "Steckdose", "wallswitch": "Schalter", "light": "Licht",
	"power": "Leistung", "voltage": "Spannung", "current": "Strom",
	"energy": "Energie (gesamt)", "energy_today": "Energie heute", "energy_month": "Energie (Monat)",
	"rssi": "WLAN-Signal", "firmware": "Firmware", "led": "Status-LED",
}

var textEN = map[string]string{
	"outlet": "Outlet", "wallswitch": "Switch", "light": "Light",
	"power": "Power", "voltage": "Voltage", "current": "Current",
	"energy": "Energy (total)", "energy_today": "Energy today", "energy_month": "Energy (month)",
	"rssi": "Wi-Fi signal", "firmware": "Firmware", "led": "Status LED",
}

// text returns the name with the given key in the locale (normalized here);
// an unknown key is returned as is.
func text(locale, key string) string {
	table := textDE
	if normalizeLocale(locale) == "en" {
		table = textEN
	}
	if s, ok := table[key]; ok {
		return s
	}
	return key
}
