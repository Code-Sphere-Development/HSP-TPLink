package main

import (
	"fmt"
	"testing"
)

func fmtV(v any) string    { return fmt.Sprintf("%v", v) }
func fmtS(v any) string    { return fmt.Sprintf("%s", v) }
func fmtPlus(v any) string { return fmt.Sprintf("%+v", v) }
func fmtGo(v any) string   { return fmt.Sprintf("%#v", v) }

func TestNormalizeLocale(t *testing.T) {
	for in, want := range map[string]string{"de": "de", "DE": "de", "de-DE": "de", "en": "en", "en_US": "en", "en-GB": "en", "": "de", "fr": "de"} {
		if got := normalizeLocale(in); got != want {
			t.Errorf("normalizeLocale(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNamesDeEn(t *testing.T) {
	if text("de", "power") != "Leistung" || text("en", "power") != "Power" {
		t.Fatal("power")
	}
	if text("", "outlet") != "Steckdose" || text("en-US", "outlet") != "Outlet" {
		t.Fatal("outlet")
	}
	// Every German name has an English one and vice versa.
	for k := range textDE {
		if textEN[k] == "" {
			t.Errorf("english name for %q missing", k)
		}
	}
	for k := range textEN {
		if textDE[k] == "" {
			t.Errorf("german name for %q missing", k)
		}
	}
	if text("de", "unknown_key") != "unknown_key" {
		t.Fatal("unknown key")
	}
}
