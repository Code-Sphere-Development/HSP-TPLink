package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func h256(parts ...[]byte) []byte {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func h1(b []byte) []byte   { s := sha1.Sum(b); return s[:] }
func hmd5(b []byte) []byte { s := md5.Sum(b); return s[:] }

// fakeKlap is the device side of KLAP, written independently of the client.
type fakeKlap struct {
	t       *testing.T
	srv     *httptest.Server
	user    string
	pass    string
	version int
	handle  func(req []byte) []byte

	mu         sync.Mutex
	sessions   map[string]*fakeKlapSession
	handshakes int
	requests   int
	timeout    string // TIMEOUT cookie value ("" for none)
}

type fakeKlapSession struct {
	key, iv, sig []byte
	seq          int32
	hs2done      bool
	lseed, rseed []byte
	auth         []byte
}

func newFakeKlap(t *testing.T, version int, user, pass string, handle func([]byte) []byte) *fakeKlap {
	f := &fakeKlap{t: t, user: user, pass: pass, version: version, handle: handle, sessions: map[string]*fakeKlapSession{}, timeout: "1440"}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeKlap) addr() string { return strings.TrimPrefix(f.srv.URL, "http://") }

func (f *fakeKlap) expireSessions() {
	f.mu.Lock()
	f.sessions = map[string]*fakeKlapSession{}
	f.mu.Unlock()
}

func (f *fakeKlap) authHash() []byte {
	if f.version == 2 {
		return h256(h1([]byte(f.user)), h1([]byte(f.pass)))
	}
	return hmd5(append(hmd5([]byte(f.user)), hmd5([]byte(f.pass))...))
}

func (f *fakeKlap) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/app/handshake1":
		f.handshakes++
		rseed := make([]byte, 16)
		_, _ = rand.Read(rseed)
		auth := f.authHash()
		var proof []byte
		if f.version == 2 {
			proof = h256(body, rseed, auth)
		} else {
			proof = h256(body, auth)
		}
		id := hex.EncodeToString(rseed[:6])
		f.sessions[id] = &fakeKlapSession{lseed: body, rseed: rseed, auth: auth}
		c := "TP_SESSIONID=" + id
		if f.timeout != "" {
			c += ";TIMEOUT=" + f.timeout
		}
		w.Header().Set("Set-Cookie", c)
		_, _ = w.Write(append(append([]byte{}, rseed...), proof...))
	case "/app/handshake2":
		s := f.session(r)
		if s == nil {
			http.Error(w, "no session", http.StatusForbidden)
			return
		}
		var want []byte
		if f.version == 2 {
			want = h256(s.rseed, s.lseed, s.auth)
		} else {
			want = h256(s.rseed, s.auth)
		}
		if !bytes.Equal(body, want) {
			http.Error(w, "bad proof", http.StatusForbidden)
			return
		}
		ivFull := h256([]byte("iv"), s.lseed, s.rseed, s.auth)
		s.key = h256([]byte("lsk"), s.lseed, s.rseed, s.auth)[:16]
		s.iv = ivFull[:12]
		s.sig = h256([]byte("ldk"), s.lseed, s.rseed, s.auth)[:28]
		s.seq = int32(binary.BigEndian.Uint32(ivFull[28:]))
		s.hs2done = true
	case "/app/request":
		s := f.session(r)
		if s == nil || !s.hs2done {
			http.Error(w, "no session", http.StatusForbidden)
			return
		}
		seq, err := strconv.Atoi(r.URL.Query().Get("seq"))
		if err != nil || int32(seq) != s.seq+1 {
			f.t.Errorf("sequence %q, want %d", r.URL.Query().Get("seq"), s.seq+1)
			http.Error(w, "bad seq", http.StatusBadRequest)
			return
		}
		s.seq++
		var sb [4]byte
		binary.BigEndian.PutUint32(sb[:], uint32(s.seq))
		if len(body) < 32+16 {
			http.Error(w, "short", http.StatusBadRequest)
			return
		}
		if !bytes.Equal(body[:32], h256(s.sig, sb[:], body[32:])) {
			f.t.Error("request signature does not match")
			http.Error(w, "bad signature", http.StatusBadRequest)
			return
		}
		blk, _ := aes.NewCipher(s.key)
		iv := append(append([]byte{}, s.iv...), sb[:]...)
		pt := make([]byte, len(body)-32)
		cipher.NewCBCDecrypter(blk, iv).CryptBlocks(pt, body[32:])
		pt = pt[:len(pt)-int(pt[len(pt)-1])]
		f.requests++
		resp := f.handle(pt)
		pad := 16 - len(resp)%16
		padded := append(append([]byte{}, resp...), bytes.Repeat([]byte{byte(pad)}, pad)...)
		ct := make([]byte, len(padded))
		cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, padded)
		_, _ = w.Write(append(h256(s.sig, sb[:], ct), ct...))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeKlap) session(r *http.Request) *fakeKlapSession {
	c, err := r.Cookie("TP_SESSIONID")
	if err != nil {
		return nil
	}
	return f.sessions[c.Value]
}

func echoHandler(req []byte) []byte {
	return []byte(`{"error_code":0,"result":{"echo":` + string(req) + `}}`)
}

func TestKlapHandshakeAndEncryption(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, prefer := range []int{0, 1, 2} {
			t.Run("v"+strconv.Itoa(version)+"/prefer"+strconv.Itoa(prefer), func(t *testing.T) {
				dev := newFakeKlap(t, version, "me@example.org", "s3cr3t-pass", echoHandler)
				k := newKlapRPC(dev.addr(), credentials{"me@example.org", "s3cr3t-pass"}, prefer)
				defer k.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				// Several requests on one session: the sequence advances and
				// the device's checks (signature, sequence, padding) hold.
				for i := 0; i < 3; i++ {
					out, err := k.Do(ctx, []byte(`{"method":"get_device_info","n":`+strconv.Itoa(i)+`}`))
					if err != nil {
						t.Fatal(err)
					}
					if !strings.Contains(string(out), `"n":`+strconv.Itoa(i)) || !strings.Contains(string(out), `"echo"`) {
						t.Fatalf("answer %s", out)
					}
				}
				if dev.handshakes != 1 {
					t.Fatalf("%d handshakes for one session", dev.handshakes)
				}
				if k.prefer != version {
					t.Fatalf("the transport version is %d, remembered %d", version, k.prefer)
				}
			})
		}
	}
}

func TestKlapWrongCredentials(t *testing.T) {
	for _, version := range []int{1, 2} {
		dev := newFakeKlap(t, version, "me@example.org", "right-password", echoHandler)
		k := newKlapRPC(dev.addr(), credentials{"me@example.org", "wrong-password-xyz"}, 0)
		_, err := k.Do(context.Background(), []byte(`{}`))
		if err == nil {
			t.Fatal("wrong credentials must fail")
		}
		for _, secret := range []string{"wrong-password-xyz", "right-password", "me@example.org"} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaks %q: %v", secret, err)
			}
		}
		if isUnreachable(err) {
			t.Fatalf("a rejected account is not unreachable: %v", err)
		}
		k.Close()
	}
}

func TestKlapSessionExpiryRehandshakes(t *testing.T) {
	dev := newFakeKlap(t, 2, "u@example.org", "pw-pw-pw", echoHandler)
	k := newKlapRPC(dev.addr(), credentials{"u@example.org", "pw-pw-pw"}, 0)
	defer k.Close()
	ctx := context.Background()
	if _, err := k.Do(ctx, []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	// The device forgets the session (reboot, timeout): the next request is
	// rejected with 403 and repeated on a new session.
	dev.expireSessions()
	out, err := k.Do(ctx, []byte(`{"a":2}`))
	if err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	if !strings.Contains(string(out), `"a":2`) {
		t.Fatalf("answer %s", out)
	}
	if dev.handshakes != 2 {
		t.Fatalf("%d handshakes, want 2", dev.handshakes)
	}
	// A session whose lifetime ran out locally is replaced before use.
	k.mu.Lock()
	k.expires = time.Now().Add(-time.Second)
	k.mu.Unlock()
	if _, err := k.Do(ctx, []byte(`{"a":3}`)); err != nil {
		t.Fatal(err)
	}
	if dev.handshakes != 3 {
		t.Fatalf("%d handshakes, want 3", dev.handshakes)
	}
}

func TestKlapLifetimeFromCookie(t *testing.T) {
	dev := newFakeKlap(t, 1, "u@example.org", "pw-pw-pw", echoHandler)
	dev.timeout = "100"
	k := newKlapRPC(dev.addr(), credentials{"u@example.org", "pw-pw-pw"}, 0)
	defer k.Close()
	if _, err := k.Do(context.Background(), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	k.mu.Lock()
	left := time.Until(k.expires)
	k.mu.Unlock()
	if left < 50*time.Second || left > 61*time.Second {
		t.Fatalf("session lifetime %v, want about 60s (100s minus slack)", left)
	}
}

func TestKlapUnsupportedDevice(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler()) // an older Tapo: no /app/handshake1
	defer srv.Close()
	k := newKlapRPC(strings.TrimPrefix(srv.URL, "http://"), credentials{"u", "p"}, 0)
	_, err := k.Do(context.Background(), []byte(`{}`))
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("got %v", err)
	}
}

func TestKlapUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	k := newKlapRPC(addr, credentials{"u", "p"}, 0)
	if _, err := k.Do(context.Background(), []byte(`{}`)); !isUnreachable(err) {
		t.Fatalf("want unreachable, got %v", err)
	}
}

func TestKlapCryptoRejectsBadAnswers(t *testing.T) {
	c := newKlapCrypto(bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16), bytes.Repeat([]byte{3}, 32))
	for name, in := range map[string][]byte{"empty": nil, "short": make([]byte, 40), "misaligned": make([]byte, 32+17)} {
		if _, err := c.decrypt(in, 1); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	// Wrong sequence number: the padding check catches it.
	body, seq := c.encrypt([]byte(`{"ok":true}`))
	got, err := c.decrypt(body, seq)
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("%q %v", got, err)
	}
	if out, err := c.decrypt(body, seq+1); err == nil && string(out) == `{"ok":true}` {
		t.Fatal("decrypt with a wrong IV must not give the plain text")
	}
}

func TestKlapSeqWraps(t *testing.T) {
	c := newKlapCrypto(make([]byte, 16), make([]byte, 16), make([]byte, 32))
	c.seq = 1<<31 - 1
	_, seq := c.encrypt([]byte(`{}`))
	if seq != -1<<31 {
		t.Fatalf("seq %d, want wrap to int32 minimum", seq)
	}
}

// --- newer discovery (UDP 20002) ---

func TestSmartDiscoveryQueryFormat(t *testing.T) {
	pem, err := discoveryPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	q, err := smartDiscoveryQuery(0x01020304, pem)
	if err != nil {
		t.Fatal(err)
	}
	if q[0] != 2 || q[1] != 0 || binary.BigEndian.Uint16(q[2:]) != 1 || q[6] != 17 || q[7] != 0 ||
		binary.BigEndian.Uint32(q[8:]) != 0x01020304 {
		t.Fatalf("header %x", q[:16])
	}
	if int(binary.BigEndian.Uint16(q[4:])) != len(q)-16 {
		t.Fatal("size field")
	}
	// The CRC is computed with the CRC field set to the magic seed.
	crc := binary.BigEndian.Uint32(q[12:])
	probe := append([]byte{}, q...)
	binary.BigEndian.PutUint32(probe[12:], 0x5A6B7C8D)
	if crc != crc32.ChecksumIEEE(probe) {
		t.Fatal("crc")
	}
	var body struct {
		Params struct {
			Key string `json:"rsa_key"`
		} `json:"params"`
	}
	if json.Unmarshal(q[16:], &body) != nil || !strings.HasPrefix(body.Params.Key, "-----BEGIN PUBLIC KEY-----\n") ||
		!strings.HasSuffix(body.Params.Key, "-----END PUBLIC KEY-----\n") {
		t.Fatalf("body %s", q[16:])
	}
}

func smartAnswer(deviceType, model, mac, encrypt string, https bool, lv int) []byte {
	body := `{"error_code":0,"result":{"device_id":"X","device_type":"` + deviceType + `","device_model":"` + model +
		`","ip":"10.9.9.9","mac":"` + mac + `","mgt_encrypt_schm":{"is_support_https":` + strconv.FormatBool(https) +
		`,"encrypt_type":"` + encrypt + `","http_port":80,"lv":` + strconv.Itoa(lv) + `}}}`
	return append(make([]byte, 16), body...)
}

func TestSmartDiscoveryAgainstLoopbackResponder(t *testing.T) {
	queries := make(chan []byte, 4)
	port := udpResponder(t, func(in []byte) []byte {
		queries <- in
		return smartAnswer("SMART.TAPOPLUG", "P110(EU)", "AA-BB-CC-DD-EE-01", "KLAP", false, 2)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	list, err := smartDiscover(ctx, hostPort("127.0.0.1", port), 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got := <-queries; len(got) <= 16 || got[0] != 2 {
		t.Fatalf("the responder got %d bytes", len(got))
	}
	if len(list) != 1 || list[0].Addr != "127.0.0.1" || list[0].Kind != kindKlapSmart || list[0].MAC != "aabbccddee01" ||
		list[0].Model != "P110(EU)" || list[0].Port != 80 || list[0].KlapVer != 2 {
		t.Fatalf("found %+v", list)
	}
}

func TestParseSmartDiscovery(t *testing.T) {
	from := netip.MustParseAddr("10.0.0.5")
	cases := []struct {
		name string
		body []byte
		kind hostKind
		ok   bool
	}{
		{"tapo klap", smartAnswer("SMART.TAPOBULB", "L530", "aa-bb-cc-dd-ee-02", "KLAP", false, 1), kindKlapSmart, true},
		{"kasa iot over klap", smartAnswer("IOT.SMARTPLUGSWITCH", "HS100(UK)", "AA:BB:CC:DD:EE:03", "KLAP", false, 2), kindKlapIOT, true},
		{"aes", smartAnswer("SMART.TAPOPLUG", "P100", "aa-bb-cc-dd-ee-04", "AES", false, 1), kindUnsupported, true},
		{"https", smartAnswer("SMART.TAPOPLUG", "P110", "aa-bb-cc-dd-ee-05", "KLAP", true, 2), kindUnsupported, true},
		{"error", []byte(`{"error_code":-1}`), 0, false},
		{"garbage", []byte(`<html>`), 0, false},
	}
	for _, c := range cases {
		body := c.body
		if len(body) > 16 && body[0] == 0 {
			body = body[16:]
		}
		f, ok := parseSmartDiscovery(body, from)
		if ok != c.ok || (ok && f.Kind != c.kind) {
			t.Errorf("%s: %+v ok=%v", c.name, f, ok)
		}
		if ok && f.Addr != "10.0.0.5" {
			t.Errorf("%s: the datagram source must win, got %s", c.name, f.Addr)
		}
	}
}
