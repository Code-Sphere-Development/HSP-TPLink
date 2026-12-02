package main

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

const (
	maxConcurrent  = 8                // devices polled at the same time
	pollTimeout    = 15 * time.Second // one poll of a known device
	probeTimeout   = 25 * time.Second // finding out what an unknown device speaks
	commandTimeout = 8 * time.Second  // the core waits 10 s
	discoverEvery  = 10 * time.Minute
	discoverWait   = 3 * time.Second
	maxBackoff     = 5 * time.Minute
)

// host is one network address with a device (or a strip) behind it.
type host struct {
	addr    string
	manual  bool // from the configuration: never dropped
	kind    hostKind
	port    int // KLAP HTTP port (0: default)
	klapVer int

	mu       sync.Mutex // serializes talking to the device
	drv      driver
	everOK   bool
	failed   bool
	lastErr  string
	failures int
	nextTry  time.Time
}

// nodeRec is what the handler knows about a reported device.
type nodeRec struct {
	id    string
	owner *host
	caps  []string
	fp    string
}

// generation is one run of discovery and polling for one configuration.
type generation struct {
	h      *handler
	cfg    config
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	sem    chan struct{}

	mu          sync.Mutex
	hosts       map[string]*host
	unsupported map[string]bool // warned about
}

func newGeneration(h *handler, cfg config) *generation {
	ctx, cancel := context.WithCancel(h.ctx)
	return &generation{h: h, cfg: cfg, ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1),
		sem: make(chan struct{}, maxConcurrent), hosts: map[string]*host{}, unsupported: map[string]bool{}}
}

func (g *generation) stop() { g.cancel() }

func (g *generation) logf(level, format string, args ...any) {
	if g.ctx.Err() == nil {
		g.h.out.Logf(level, format, args...)
	}
}

func (g *generation) kick() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// addHost registers a host unless the address is known.
func (g *generation) addHost(ho *host) *host {
	g.mu.Lock()
	defer g.mu.Unlock()
	if old, ok := g.hosts[ho.addr]; ok {
		return old
	}
	g.hosts[ho.addr] = ho
	return ho
}

func (g *generation) snapshot() []*host {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]*host, 0, len(g.hosts))
	for _, ho := range g.hosts {
		out = append(out, ho)
	}
	return out
}

func (g *generation) run() {
	go g.pollLoop()
	if g.cfg.Discovery {
		go g.discoverLoop()
	}
}

func (g *generation) pollLoop() {
	every := g.h.pollEvery
	if every == 0 {
		every = g.cfg.pollEvery()
	}
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-t.C:
		case <-g.wake:
			if !t.Stop() {
				select {
				case <-t.C:
				default:
				}
			}
		}
		g.pollRound()
		t.Reset(every)
	}
}

// pollRound polls every host, at most maxConcurrent at a time.
func (g *generation) pollRound() {
	var wg sync.WaitGroup
	for _, ho := range g.snapshot() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case g.sem <- struct{}{}:
				defer func() { <-g.sem }()
			case <-g.ctx.Done():
				return
			}
			g.pollHost(ho)
		}()
	}
	wg.Wait()
}

func (g *generation) discoverLoop() {
	every := g.h.discoverEvery
	if every == 0 {
		every = discoverEvery
	}
	for {
		g.discover()
		select {
		case <-g.ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// discover runs both broadcast discoveries and registers what answered.
func (g *generation) discover() {
	h := g.h
	wait := h.discoverWait
	if wait == 0 {
		wait = discoverWait
	}
	var smart, legacy []found
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		f, err := smartDiscover(g.ctx, hostPort(g.cfg.Broadcast, h.intOr(h.smartDiscPort, smartDiscoverPort)), wait)
		if err != nil && g.ctx.Err() == nil {
			g.logf("warn", "discovery on UDP %d failed: %v", h.intOr(h.smartDiscPort, smartDiscoverPort), err)
		}
		smart = f
	}()
	go func() {
		defer wg.Done()
		f, err := legacyDiscover(g.ctx, hostPort(g.cfg.Broadcast, h.intOr(h.legacyDiscPort, legacyPort)), wait)
		if err != nil && g.ctx.Err() == nil {
			g.logf("warn", "discovery on UDP %d failed: %v", h.intOr(h.legacyDiscPort, legacyPort), err)
		}
		legacy = f
	}()
	wg.Wait()
	g.register(smart)
	g.register(legacy)
}

// register adds discovered devices; the first answer for an address wins
// (the newer discovery is registered first).
func (g *generation) register(list []found) {
	added := false
	for _, f := range list {
		if f.Kind == kindUnsupported {
			g.mu.Lock()
			warned := g.unsupported[f.Addr]
			g.unsupported[f.Addr] = true
			g.mu.Unlock()
			if !warned {
				g.logf("warn", "TP-Link device %s (%s) skipped: %s", f.Addr, f.Model, f.Reason)
			}
			continue
		}
		g.mu.Lock()
		old, ok := g.hosts[f.Addr]
		g.mu.Unlock()
		if ok {
			if old.mu.TryLock() {
				if old.kind == kindUnknown && old.drv == nil {
					old.kind, old.port, old.klapVer = f.Kind, f.Port, f.KlapVer
				}
				old.mu.Unlock()
			}
			continue
		}
		g.addHost(&host{addr: f.Addr, kind: f.Kind, port: f.Port, klapVer: f.KlapVer})
		added = true
	}
	if added {
		g.kick()
	}
}

// build returns the driver for the host's kind.
func (g *generation) build(ho *host) driver {
	h := g.h
	locale := normalizeLocale(h.locale)
	creds := credentials{user: g.cfg.Username, pass: g.cfg.Password}
	klapAddr := hostPort(ho.addr, h.intOr(ho.port, h.intOr(h.klapPort, klapDefaultPort)))
	switch ho.kind {
	case kindLegacy:
		return newKasaDriver(&tcpRPC{addr: hostPort(ho.addr, h.intOr(h.legacyPort, legacyPort))}, locale)
	case kindKlapIOT:
		return newKasaDriver(newKlapRPC(klapAddr, creds, ho.klapVer), locale)
	case kindKlapSmart:
		return newTapoDriver(newKlapRPC(klapAddr, creds, ho.klapVer), locale)
	}
	return nil
}

var errNoCredentials = errors.New("this device needs the TP-Link account (username and password) in the configuration")

// probe finds out what an unknown device speaks: legacy Kasa first, then the
// smart protocol over KLAP, then the Kasa protocol over KLAP. The first
// driver that can poll the device wins; its poll is returned.
func (g *generation) probe(ctx context.Context, ho *host) (driver, []node, error) {
	errs := map[hostKind]error{}
	for _, kind := range []hostKind{kindLegacy, kindKlapSmart, kindKlapIOT} {
		if ctx.Err() != nil {
			break
		}
		if kind != kindLegacy && !g.cfg.hasCredentials() {
			continue
		}
		ho.kind = kind
		d := g.build(ho)
		nodes, err := d.Poll(ctx)
		if err == nil {
			return d, nodes, nil
		}
		d.Close()
		errs[kind] = err
	}
	ho.kind = kindUnknown
	if !g.cfg.hasCredentials() {
		return nil, nil, errNoCredentials
	}
	// The most telling error: the smart protocol's, unless the device
	// answered it with an error (it speaks the Kasa protocol).
	err := errs[kindKlapSmart]
	if err == nil || (isDeviceError(err) && errs[kindKlapIOT] != nil) {
		err = errs[kindKlapIOT]
	}
	if err == nil {
		err = errors.New("device did not answer")
	}
	return nil, nil, err
}

// pollHost polls one host unless a poll or command is running or the host is
// backing off after failures.
func (g *generation) pollHost(ho *host) {
	if !ho.mu.TryLock() {
		return
	}
	defer ho.mu.Unlock()
	if time.Now().Before(ho.nextTry) {
		return
	}
	g.pollLocked(ho)
}

// pollLocked polls the host (ho.mu held) and reports the result.
func (g *generation) pollLocked(ho *host) {
	if g.ctx.Err() != nil {
		return
	}
	var (
		nodes []node
		err   error
	)
	if ho.drv == nil {
		ctx, cancel := context.WithTimeout(g.ctx, probeTimeout)
		if ho.kind == kindUnknown {
			ho.drv, nodes, err = g.probe(ctx, ho)
		} else {
			if ho.kind != kindLegacy && !g.cfg.hasCredentials() {
				err = errNoCredentials
			} else {
				d := g.build(ho)
				nodes, err = d.Poll(ctx)
				if err == nil {
					ho.drv = d
				} else {
					d.Close()
				}
			}
		}
		cancel()
	} else {
		ctx, cancel := context.WithTimeout(g.ctx, pollTimeout)
		nodes, err = ho.drv.Poll(ctx)
		cancel()
	}
	if g.ctx.Err() != nil {
		return
	}
	if err != nil {
		g.failed(ho, err)
		return
	}
	g.recovered(ho)
	g.report(ho, nodes)
}

func (g *generation) failed(ho *host, err error) {
	every := g.h.pollEvery
	if every == 0 {
		every = g.cfg.pollEvery()
	}
	ho.failures++
	back := every << min(ho.failures, 6)
	if back > maxBackoff {
		back = maxBackoff
	}
	ho.nextTry = time.Now().Add(back)
	msg := err.Error()
	first := !ho.failed
	ho.failed = true
	if first || msg != ho.lastErr {
		ho.lastErr = msg
		g.logf("warn", "TP-Link device %s: %s", ho.addr, msg)
	}
	if first {
		g.markUnavailable(ho, pluginsdk.ReasonNoResponse)
	}
	g.dropIfOrphan(ho)
}

func (g *generation) recovered(ho *host) {
	ho.everOK = true
	ho.failures = 0
	ho.nextTry = time.Time{}
	if ho.failed {
		ho.failed, ho.lastErr = false, ""
		g.logf("info", "TP-Link device %s is reachable again", ho.addr)
	}
}

// markUnavailable reports every capability the host owns as unavailable.
func (g *generation) markUnavailable(ho *host, reason string) {
	h := g.h
	h.mu.Lock()
	var ids []string
	for _, rec := range h.nodes {
		if rec.owner == ho {
			ids = append(ids, rec.caps...)
		}
	}
	h.mu.Unlock()
	for _, id := range ids {
		if g.ctx.Err() != nil {
			return
		}
		_ = h.out.StateWithReason(id, pluginsdk.Unavailable, reason, nil)
	}
}

// dropIfOrphan forgets a discovered host that once answered and whose devices
// all answer at another address now (the device got a new IP). The devices
// themselves are never removed.
func (g *generation) dropIfOrphan(ho *host) {
	if ho.manual || !ho.everOK {
		return
	}
	h := g.h
	h.mu.Lock()
	for _, rec := range h.nodes {
		if rec.owner == ho {
			h.mu.Unlock()
			return
		}
	}
	h.mu.Unlock()
	g.mu.Lock()
	delete(g.hosts, ho.addr)
	g.mu.Unlock()
	if ho.drv != nil {
		ho.drv.Close()
		ho.drv = nil
	}
}

// report sends the devices (when new or changed) and the state of every
// capability; a capability that could not be read is reported unavailable.
func (g *generation) report(ho *host, nodes []node) {
	h := g.h
	type pending struct {
		n      node
		upsert bool
		fp     string
	}
	var todo []pending
	h.mu.Lock()
	seen := map[string]bool{}
	for _, n := range nodes {
		id := n.Dev.ExternalID
		seen[id] = true
		rec := h.nodes[id]
		if rec == nil {
			rec = &nodeRec{id: id}
			h.nodes[id] = rec
		}
		rec.owner = ho
		fp := fingerprint(n.Dev)
		rec.caps = rec.caps[:0:0]
		for _, c := range n.Dev.Capabilities {
			rec.caps = append(rec.caps, c.ExternalID)
			h.byCap[c.ExternalID] = rec
		}
		todo = append(todo, pending{n: n, upsert: fp != rec.fp, fp: fp})
	}
	var gone []string
	for id, rec := range h.nodes {
		if rec.owner == ho && !seen[id] {
			gone = append(gone, rec.caps...)
		}
	}
	h.mu.Unlock()

	for _, p := range todo {
		if g.ctx.Err() != nil {
			return
		}
		if p.upsert {
			if err := h.out.UpsertDevice(p.n.Dev); err != nil {
				g.logf("warn", "reporting device %s failed: %v", p.n.Dev.ExternalID, err)
				continue
			}
			h.mu.Lock()
			h.nodes[p.n.Dev.ExternalID].fp = p.fp
			h.mu.Unlock()
		}
		for _, c := range p.n.Dev.Capabilities {
			if st, ok := p.n.States[c.ExternalID]; ok {
				_ = h.out.StateWithReason(c.ExternalID, pluginsdk.Available, "", st)
			} else {
				_ = h.out.StateWithReason(c.ExternalID, pluginsdk.Unavailable, pluginsdk.ReasonNoResponse, nil)
			}
		}
	}
	for _, id := range gone {
		_ = h.out.StateWithReason(id, pluginsdk.Unavailable, pluginsdk.ReasonNoResponse, nil)
	}
}

func fingerprint(d pluginsdk.Device) string {
	b, _ := json.Marshal(d)
	return string(b)
}

func (h *handler) Command(ctx context.Context, extCapID, name string, args map[string]any) error {
	h.mu.Lock()
	g := h.gen
	rec := h.byCap[extCapID]
	var ho *host
	if rec != nil {
		ho = rec.owner
	}
	h.mu.Unlock()
	if g == nil || rec == nil {
		return pluginsdk.Errorf("unknown_capability", "unknown capability %q", extCapID)
	}
	if ho == nil {
		return pluginsdk.ErrUnavailable
	}
	// A running poll is waited for, within the core's deadline.
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if !ho.mu.TryLock() {
		locked := make(chan struct{})
		go func() { ho.mu.Lock(); close(locked) }()
		select {
		case <-locked:
		case <-ctx.Done():
			go func() { <-locked; ho.mu.Unlock() }()
			return pluginsdk.ErrUnavailable
		}
	}
	defer ho.mu.Unlock()
	if ho.drv == nil {
		return pluginsdk.ErrUnavailable
	}
	err := ho.drv.Command(ctx, extCapID, name, args)
	if err != nil {
		var de *deviceError
		switch {
		case isUnreachable(err):
			return pluginsdk.ErrUnavailable
		case errors.As(err, &de):
			return pluginsdk.Errorf("device_error", "%s", de.Error())
		}
		return err
	}
	// Report what the device does now: the core confirms the command by it.
	g.pollLocked(ho)
	return nil
}
