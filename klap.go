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
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// KLAP is the local transport of Tapo devices and newer Kasa firmware: two
// handshakes prove that both sides know the hash of the TP-Link account
// (email and password), then every request is AES-128-CBC encrypted with a
// sequence number. The account data is used only to compute that hash,
// locally; nothing is sent to the TP-Link cloud.
//
// Implemented from the public protocol descriptions; see README for what is
// verified against real devices (nothing so far) and what is assumed.

const (
	klapV1 = 1 // auth hash md5, seed hashes without the other side's seed
	klapV2 = 2 // auth hash sha256(sha1, sha1), seed hashes over both seeds

	defaultKlapTimeout = 1440 * time.Second
	klapSlack          = 40 * time.Second // re-handshake this long before the session ends
	maxKlapBody        = 1 << 20
)

var errSessionRejected = errors.New("session rejected by the device")

func md5sum(b ...[]byte) []byte {
	h := md5.New()
	for _, x := range b {
		h.Write(x)
	}
	return h.Sum(nil)
}

func sha1sum(b ...[]byte) []byte {
	h := sha1.New()
	for _, x := range b {
		h.Write(x)
	}
	return h.Sum(nil)
}

func sha256sum(b ...[]byte) []byte {
	h := sha256.New()
	for _, x := range b {
		h.Write(x)
	}
	return h.Sum(nil)
}

// klapAuthHash is the hash of the account under the given KLAP version.
func klapAuthHash(version int, c credentials) []byte {
	u, p := []byte(c.user), []byte(c.pass)
	if version == klapV2 {
		return sha256sum(sha1sum(u), sha1sum(p))
	}
	return md5sum(md5sum(u), md5sum(p))
}

// handshake1Hash is what the device proves in handshake 1.
func handshake1Hash(version int, local, remote, auth []byte) []byte {
	if version == klapV2 {
		return sha256sum(local, remote, auth)
	}
	return sha256sum(local, auth)
}

// handshake2Hash is what the client proves in handshake 2.
func handshake2Hash(version int, local, remote, auth []byte) []byte {
	if version == klapV2 {
		return sha256sum(remote, local, auth)
	}
	return sha256sum(remote, auth)
}

// klapCrypto is the encryption of an established session.
type klapCrypto struct {
	key, iv, sig []byte
	seq          int32
}

func newKlapCrypto(local, remote, auth []byte) *klapCrypto {
	ivFull := sha256sum([]byte("iv"), local, remote, auth)
	return &klapCrypto{
		key: sha256sum([]byte("lsk"), local, remote, auth)[:16],
		iv:  ivFull[:12],
		sig: sha256sum([]byte("ldk"), local, remote, auth)[:28],
		seq: int32(binary.BigEndian.Uint32(ivFull[len(ivFull)-4:])),
	}
}

func seqBytes(seq int32) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(seq))
	return b[:]
}

func (k *klapCrypto) fullIV(seq int32) []byte {
	return append(append([]byte{}, k.iv...), seqBytes(seq)...)
}

// encrypt returns the request body and its sequence number.
func (k *klapCrypto) encrypt(msg []byte) ([]byte, int32) {
	k.seq++
	pad := aes.BlockSize - len(msg)%aes.BlockSize
	padded := append(append([]byte{}, msg...), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, _ := aes.NewCipher(k.key) // key length is fixed
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, k.fullIV(k.seq)).CryptBlocks(ct, padded)
	sig := sha256sum(k.sig, seqBytes(k.seq), ct)
	return append(sig, ct...), k.seq
}

// decrypt reads an answer to the request with sequence number seq. The
// signature is not checked, as the reference implementation does not.
func (k *klapCrypto) decrypt(data []byte, seq int32) ([]byte, error) {
	if len(data) < 32+aes.BlockSize || (len(data)-32)%aes.BlockSize != 0 {
		return nil, errors.New("klap answer has an invalid length")
	}
	block, _ := aes.NewCipher(k.key)
	ct := data[32:]
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(block, k.fullIV(seq)).CryptBlocks(pt, ct)
	pad := int(pt[len(pt)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(pt) {
		return nil, errors.New("klap answer has invalid padding (wrong session?)")
	}
	return pt[:len(pt)-pad], nil
}

// klapRPC is an rpc over KLAP with one reused session. It re-handshakes when
// the session ends or the device rejects it.
type klapRPC struct {
	base   string // host:port
	creds  credentials
	prefer int // klapV1 or klapV2 to try first (0: v2)
	client *http.Client

	mu      sync.Mutex
	crypto  *klapCrypto
	cookie  string
	expires time.Time
}

func newKlapRPC(base string, creds credentials, prefer int) *klapRPC {
	return &klapRPC{base: base, creds: creds, prefer: prefer, client: &http.Client{
		Transport: &http.Transport{MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second,
			DisableCompression: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (k *klapRPC) Close() {
	k.mu.Lock()
	k.crypto = nil
	k.mu.Unlock()
	k.client.CloseIdleConnections()
}

// post sends body and returns status, cookies and the (bounded) answer.
func (k *klapRPC) post(ctx context.Context, path string, body []byte, cookie string) (*http.Response, []byte, error) {
	ctx, cancel := context.WithDeadline(ctx, deadlineFor(ctx, ioTimeout))
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+k.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, nil, unreachable(errors.New(strings.TrimSpace(urlErrorText(err))))
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxKlapBody+1))
	if err != nil {
		return nil, nil, unreachable(err)
	}
	if len(data) > maxKlapBody {
		return nil, nil, errors.New("klap answer too large")
	}
	return resp, data, nil
}

// urlErrorText is the text of a transport error without the URL (which
// would only repeat the address).
func urlErrorText(err error) string {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if in := ue.Unwrap(); in != nil {
			return in.Error()
		}
	}
	return err.Error()
}

// handshake establishes a session. The caller holds k.mu.
func (k *klapRPC) handshake(ctx context.Context) error {
	local := make([]byte, 16)
	if _, err := rand.Read(local); err != nil {
		return err
	}
	resp, data, err := k.post(ctx, "/app/handshake1", local, "")
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errors.New("klap handshake not supported by the device (older Tapo protocol or HTTPS-only firmware)")
	case resp.StatusCode != http.StatusOK:
		return fmt.Errorf("klap handshake1: HTTP status %d", resp.StatusCode)
	case len(data) != 48:
		return errors.New("klap handshake1: unexpected answer length")
	}
	remote, serverHash := data[:16], data[16:]
	cookie, timeout := sessionCookie(resp)
	if cookie == "" {
		return errors.New("klap handshake1: no session cookie")
	}
	// The answer of handshake 1 is fixed: both hash versions are tried
	// against it, the preferred one first. The one that matches also tells
	// which transport version the device speaks.
	order := []int{klapV2, klapV1}
	if k.prefer == klapV1 {
		order = []int{klapV1, klapV2}
	}
	version, auth := 0, []byte(nil)
	for _, v := range order {
		a := klapAuthHash(v, k.creds)
		if subtle.ConstantTimeCompare(handshake1Hash(v, local, remote, a), serverHash) == 1 {
			version, auth = v, a
			break
		}
	}
	if version == 0 {
		return errors.New("klap handshake1: the device does not accept the TP-Link account (wrong email or password?)")
	}
	resp, _, err = k.post(ctx, "/app/handshake2", handshake2Hash(version, local, remote, auth), cookie)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("klap handshake2: HTTP status %d", resp.StatusCode)
	}
	k.prefer = version
	k.crypto = newKlapCrypto(local, remote, auth)
	k.cookie = cookie
	k.expires = time.Now().Add(timeout - klapSlack)
	return nil
}

// sessionCookie extracts TP_SESSIONID and the session lifetime (TIMEOUT).
func sessionCookie(resp *http.Response) (string, time.Duration) {
	var id string
	timeout := defaultKlapTimeout
	for _, c := range resp.Cookies() {
		if c.Name == "TP_SESSIONID" {
			id = c.Value
			for _, u := range c.Unparsed {
				if v, ok := strings.CutPrefix(u, "TIMEOUT="); ok {
					if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
						timeout = time.Duration(n) * time.Second
					}
				}
			}
		}
		if c.Name == "TIMEOUT" {
			if n, err := strconv.Atoi(c.Value); err == nil && n > 0 {
				timeout = time.Duration(n) * time.Second
			}
		}
	}
	if id == "" {
		return "", 0
	}
	return "TP_SESSIONID=" + id, timeout
}

// Do sends one request. A session that ended or was rejected is replaced by
// a new handshake; the request is repeated once if the session had been
// used before (a fresh session that fails is a real error).
func (k *klapRPC) Do(ctx context.Context, req []byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for attempt := 0; ; attempt++ {
		reused := k.crypto != nil && time.Now().Before(k.expires)
		if !reused {
			k.crypto = nil
			if err := k.handshake(ctx); err != nil {
				return nil, err
			}
		}
		out, err := k.request(ctx, req)
		if err == nil {
			return out, nil
		}
		k.crypto = nil // whatever went wrong, the next call starts a new session
		if !reused || attempt > 0 || ctx.Err() != nil {
			return nil, err
		}
	}
}

func (k *klapRPC) request(ctx context.Context, req []byte) ([]byte, error) {
	body, seq := k.crypto.encrypt(req)
	resp, data, err := k.post(ctx, "/app/request?seq="+strconv.Itoa(int(seq)), body, k.cookie)
	if err != nil {
		return nil, err
	}
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return nil, errSessionRejected
	case resp.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("klap request: HTTP status %d", resp.StatusCode)
	}
	return k.crypto.decrypt(data, seq)
}
