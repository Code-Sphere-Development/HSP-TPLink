// Command plugin-tplink brings TP-Link Kasa and Tapo devices into HomeSphere
// over the local network: plugs (with energy monitoring), power strips,
// switches and dimmers, bulbs and light strips. See README.md.
package main

import (
	"context"
	"encoding/json"
	"reflect"
	"sync"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

// sink is what the handler reports to (the SDK client).
type sink interface {
	UpsertDevice(pluginsdk.Device) error
	StateWithReason(extCapID string, avail pluginsdk.Availability, reason string, reported any) error
	Logf(level, format string, args ...any)
}

type handler struct {
	mu         sync.Mutex
	out        sink
	ctx        context.Context
	cfg        config
	configured bool
	locale     string // system language from Welcome ("" means German)
	gen        *generation
	nodes      map[string]*nodeRec // by device ID
	byCap      map[string]*nodeRec // by capability ID

	// Seams (zero values select the real ones).
	legacyPort     int           // TCP port of legacy devices
	klapPort       int           // HTTP port of KLAP devices without a discovered one
	legacyDiscPort int           // UDP port of the legacy discovery
	smartDiscPort  int           // UDP port of the newer discovery
	discoverWait   time.Duration // how long a discovery waits for answers
	discoverEvery  time.Duration // between discoveries
	pollEvery      time.Duration // instead of poll_seconds
	manual         bool          // no loops: tests drive discovery and polling
}

func main() { pluginsdk.Run("tplink", &handler{}) }

func (h *handler) Start(ctx context.Context, c *pluginsdk.Client, raw json.RawMessage) error {
	h.mu.Lock()
	h.locale = c.Locale()
	h.mu.Unlock()
	return h.start(ctx, c, raw)
}

// start returns at once: devices are found and polled in the background, so
// the plugin is Ready even while no device answers.
func (h *handler) start(ctx context.Context, out sink, raw json.RawMessage) error {
	h.mu.Lock()
	h.out, h.ctx = out, ctx
	if h.nodes == nil {
		h.nodes, h.byCap = map[string]*nodeRec{}, map[string]*nodeRec{}
	}
	h.mu.Unlock()
	cfg, err := parseConfig(raw)
	if err != nil {
		out.Logf("warn", "TP-Link plugin not configured: %v", err)
		return nil
	}
	h.begin(cfg)
	return nil
}

func (h *handler) intOr(v, def int) int {
	if v != 0 {
		return v
	}
	return def
}

// begin (re)starts discovery and polling with a new configuration.
func (h *handler) begin(cfg config) {
	h.mu.Lock()
	if h.gen != nil {
		h.gen.stop()
	}
	h.cfg, h.configured = cfg, true
	g := newGeneration(h, cfg)
	h.gen = g
	h.mu.Unlock()
	for _, addr := range cfg.Hosts {
		g.addHost(&host{addr: addr, manual: true})
	}
	if h.manual {
		return
	}
	g.run()
}

// stopAll ends the current run and marks every device unavailable.
func (h *handler) stopAll(reason string) {
	h.mu.Lock()
	if h.gen != nil {
		h.gen.stop()
		h.gen = nil
	}
	h.configured = false
	var ids []string
	for _, rec := range h.nodes {
		ids = append(ids, rec.caps...)
	}
	out := h.out
	h.mu.Unlock()
	for _, id := range ids {
		_ = out.StateWithReason(id, pluginsdk.Unavailable, reason, nil)
	}
}

// ConfigChanged applies a new configuration: discovery and polling restart.
func (h *handler) ConfigChanged(_ context.Context, raw json.RawMessage) error {
	cfg, err := parseConfig(raw)
	if err != nil {
		h.stopAll("not_configured")
		return err
	}
	h.mu.Lock()
	same := h.configured && reflect.DeepEqual(h.cfg, cfg)
	h.mu.Unlock()
	if !same {
		h.begin(cfg)
	}
	return nil
}

func (h *handler) Action(_ context.Context, action string, _ json.RawMessage) (json.RawMessage, error) {
	return nil, pluginsdk.Errorf("unsupported", "the TP-Link plugin has no action %q", action)
}

func (h *handler) Snapshot(context.Context, string) ([]byte, string, error) {
	return nil, "", pluginsdk.Errorf("unsupported", "the TP-Link plugin has no snapshots")
}
