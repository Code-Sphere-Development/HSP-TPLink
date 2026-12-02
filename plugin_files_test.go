package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// The configuration schema must match what parseConfig reads, with texts in
// both languages and the password marked so the core seals it.
func TestSchemaAndTranslations(t *testing.T) {
	var schema struct {
		Properties map[string]struct {
			Type    string `json:"type"`
			Format  string `json:"format"`
			Title   string `json:"title"`
			Default any    `json:"default"`
			Min     *int   `json:"minimum"`
			Max     *int   `json:"maximum"`
		} `json:"properties"`
	}
	readJSON(t, "plugin/schema.json", &schema)
	want := []string{"username", "password", "discovery", "hosts", "broadcast", "poll_seconds"}
	for _, k := range want {
		if _, ok := schema.Properties[k]; !ok {
			t.Errorf("schema lacks %q", k)
		}
	}
	if len(schema.Properties) != len(want) {
		t.Errorf("schema has %d properties, want %d", len(schema.Properties), len(want))
	}
	if schema.Properties["password"].Format != "password" {
		t.Fatal("the password must have format password")
	}
	if schema.Properties["username"].Format == "password" {
		t.Fatal("only the password is a secret")
	}
	ps := schema.Properties["poll_seconds"]
	if ps.Min == nil || *ps.Min != minPollSeconds || ps.Max == nil || *ps.Max != maxPollSeconds || ps.Default != float64(defaultPollSeconds) {
		t.Fatalf("poll_seconds %+v", ps)
	}
	if schema.Properties["discovery"].Default != true || schema.Properties["broadcast"].Default != defaultBroadcast {
		t.Fatal("defaults")
	}
	var de, en map[string]string
	readJSON(t, "plugin/i18n/de.json", &de)
	readJSON(t, "plugin/i18n/en.json", &en)
	for k, p := range schema.Properties {
		if !strings.HasPrefix(p.Title, "tplink.config.") || de[p.Title] == "" || en[p.Title] == "" {
			t.Errorf("%s: title %q is not translated in both languages", k, p.Title)
		}
	}
	if len(de) != len(en) {
		t.Error("de.json and en.json differ in size")
	}
}

func TestManifest(t *testing.T) {
	b, err := os.ReadFile("plugin/plugin.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"id: tplink\n", "name: {de: TP-Link Kasa/Tapo, en: TP-Link Kasa/Tapo}", "version: 0.1.0\n",
		"protocol: 1\n", "executable: plugin-tplink"} {
		if !strings.Contains(s, want) {
			t.Errorf("plugin.yaml lacks %q", want)
		}
	}
}
