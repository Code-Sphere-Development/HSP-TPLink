package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Code-Sphere-Development/HomeSphere/sdk/go/pluginsdk"
)

// recorder is a sink that remembers what the handler reported.
type recorder struct {
	mu      sync.Mutex
	devices map[string]pluginsdk.Device
	upserts map[string]int
	states  map[string]recState
	logs    []string
	history []string // "avail cap" per state report
}

type recState struct {
	avail    pluginsdk.Availability
	reason   string
	reported map[string]any
}

func newRecorder() *recorder {
	return &recorder{devices: map[string]pluginsdk.Device{}, upserts: map[string]int{}, states: map[string]recState{}}
}

func (r *recorder) UpsertDevice(d pluginsdk.Device) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.devices[d.ExternalID] = d
	r.upserts[d.ExternalID]++
	return nil
}

func (r *recorder) StateWithReason(id string, a pluginsdk.Availability, reason string, rep any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := recState{avail: a, reason: reason}
	if rep != nil {
		b, _ := json.Marshal(rep)
		_ = json.Unmarshal(b, &st.reported)
	}
	r.states[id] = st
	r.history = append(r.history, string(a)+" "+id)
	return nil
}

func (r *recorder) Logf(level, format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logs = append(r.logs, level+": "+fmt.Sprintf(format, args...))
}

func (r *recorder) state(id string) recState {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.states[id]
}

func (r *recorder) logLines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.logs...)
}

func (r *recorder) countLogs(level string) int {
	n := 0
	for _, l := range r.logLines() {
		if strings.HasPrefix(l, level+":") {
			n++
		}
	}
	return n
}

// fakeRPC answers requests from a function and remembers them.
type fakeRPC struct {
	mu     sync.Mutex
	reqs   []string
	handle func(req map[string]any) (string, error)
}

func (f *fakeRPC) Do(_ context.Context, req []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(req, &m); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, string(req))
	f.mu.Unlock()
	out, err := f.handle(m)
	return []byte(out), err
}

func (f *fakeRPC) Close() {}

func (f *fakeRPC) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func (f *fakeRPC) last() string {
	r := f.requests()
	if len(r) == 0 {
		return ""
	}
	return r[len(r)-1]
}

// fakeLegacyServer is a Kasa device on loopback: a TCP server for the
// obfuscated protocol. handle gets the decoded request.
type fakeLegacyServer struct {
	ln     net.Listener
	mu     sync.Mutex
	reqs   []string
	handle func(req string) string
	down   bool // closes connections without an answer
}

func newFakeLegacyServer(t *testing.T, handle func(req string) string) *fakeLegacyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeLegacyServer{ln: ln, handle: handle}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fakeLegacyServer) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *fakeLegacyServer) setDown(v bool) { s.mu.Lock(); s.down = v; s.mu.Unlock() }

func (s *fakeLegacyServer) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.reqs...)
}

func (s *fakeLegacyServer) serve(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	var hdr [4]byte
	if _, err := io.ReadFull(c, hdr[:]); err != nil {
		return
	}
	n := binary.BigEndian.Uint32(hdr[:])
	buf := make([]byte, n)
	if _, err := io.ReadFull(c, buf); err != nil {
		return
	}
	// Decode independently of the code under test.
	plain := make([]byte, len(buf))
	key := byte(171)
	for i, b := range buf {
		plain[i] = b ^ key
		key = b
	}
	s.mu.Lock()
	s.reqs = append(s.reqs, string(plain))
	down := s.down
	s.mu.Unlock()
	if down {
		return
	}
	resp := []byte(s.handle(string(plain)))
	out := make([]byte, 4+len(resp))
	binary.BigEndian.PutUint32(out, uint32(len(resp)))
	key = 171
	for i, b := range resp {
		key ^= b
		out[4+i] = key
	}
	_, _ = c.Write(out)
}

// udpResponder answers every datagram with reply(datagram), from a loopback
// socket; it returns the port.
func udpResponder(t *testing.T, reply func(in []byte) []byte) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go func() {
		buf := make([]byte, 16<<10)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if out := reply(append([]byte(nil), buf[:n]...)); out != nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// hangHandler never answers until release is closed.
func hangHandler(release chan struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
}
