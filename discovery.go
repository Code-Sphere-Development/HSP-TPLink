package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Ports of the discovery protocols and of the device transports.
const (
	legacyPort        = 9999  // Kasa legacy: UDP discovery and TCP control
	smartDiscoverPort = 20002 // Tapo and newer Kasa: UDP discovery
	klapDefaultPort   = 80
	maxDiscovered     = 256
)

// hostKind is how a device is spoken to.
type hostKind int

const (
	kindUnknown   hostKind = iota
	kindLegacy             // Kasa IOT protocol over obfuscated TCP
	kindKlapIOT            // Kasa IOT protocol over KLAP
	kindKlapSmart          // Tapo "smart" protocol over KLAP
	kindUnsupported
)

// found is one device that answered a discovery broadcast.
type found struct {
	Addr       string // IP the answer came from
	Kind       hostKind
	Port       int // HTTP port for KLAP kinds (0: default)
	KlapVer    int // 0 unknown
	MAC, Model string
	Reason     string // for kindUnsupported
}

// legacyDiscover broadcasts the legacy system-info query to target
// ("ip:port") and collects the answers until wait is over.
func legacyDiscover(ctx context.Context, target string, wait time.Duration) ([]found, error) {
	query := xorEncrypt([]byte(`{"system":{"get_sysinfo":{}}}`))
	return udpCollect(ctx, target, query, wait, func(data []byte, from netip.Addr) (found, bool) {
		var r struct {
			System struct {
				Info kasaSysinfo `json:"get_sysinfo"`
			} `json:"system"`
		}
		if json.Unmarshal(xorDecrypt(data), &r) != nil {
			return found{}, false
		}
		in := r.System.Info
		if in.Model == "" && in.MAC == "" && in.MicMAC == "" && in.DeviceID == "" {
			return found{}, false
		}
		return found{Addr: from.String(), Kind: kindLegacy, MAC: normalizeMAC(firstNonEmpty(in.MAC, in.MicMAC)), Model: in.Model}, true
	})
}

// udpCollect sends payload to target from a fresh socket and returns what
// parse makes of the answers, one per sender, until wait or the context
// ends.
func udpCollect(ctx context.Context, target string, payload []byte, wait time.Duration,
	parse func([]byte, netip.Addr) (found, bool)) ([]found, error) {
	dst, err := net.ResolveUDPAddr("udp4", target)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{})
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	_ = conn.SetDeadline(deadlineFor(ctx, wait))
	if _, err := conn.WriteToUDP(payload, dst); err != nil {
		return nil, err
	}
	var out []found
	seen := map[netip.Addr]bool{}
	buf := make([]byte, 16<<10)
	for len(out) < maxDiscovered {
		n, from, err := conn.ReadFromUDPAddrPort(buf)
		if err != nil {
			break // deadline or closed: done
		}
		ip := from.Addr().Unmap()
		if seen[ip] {
			continue
		}
		if f, ok := parse(buf[:n], ip); ok {
			seen[ip] = true
			out = append(out, f)
		}
	}
	return out, nil
}

var (
	discoveryKeyOnce sync.Once
	discoveryKeyPEM  []byte
	discoveryKeyErr  error
)

// discoveryPublicKey is the RSA public key the newer discovery query
// carries. The plugin never uses the private half; a key is generated once
// per process.
func discoveryPublicKey() ([]byte, error) {
	discoveryKeyOnce.Do(func() {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			discoveryKeyErr = err
			return
		}
		der, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
		if err != nil {
			discoveryKeyErr = err
			return
		}
		discoveryKeyPEM = []byte("-----BEGIN PUBLIC KEY-----\n" + wrap64(b64(der)) + "\n-----END PUBLIC KEY-----\n")
	})
	return discoveryKeyPEM, discoveryKeyErr
}

// smartDiscoveryQuery builds the UDP 20002 query: a 16-byte header (version
// 2, type 0, opcode 1, body size, flags 17, serial, CRC32 seeded with
// 0x5A6B7C8D) and a JSON body with a public key.
func smartDiscoveryQuery(serial uint32, pem []byte) ([]byte, error) {
	body, err := json.Marshal(map[string]any{"params": map[string]any{"rsa_key": string(pem)}})
	if err != nil {
		return nil, err
	}
	if len(body) > 0xffff {
		return nil, errors.New("discovery body too large")
	}
	pkt := make([]byte, 16, 16+len(body))
	pkt[0], pkt[1] = 2, 0
	binary.BigEndian.PutUint16(pkt[2:], 1)
	binary.BigEndian.PutUint16(pkt[4:], uint16(len(body)))
	pkt[6], pkt[7] = 17, 0
	binary.BigEndian.PutUint32(pkt[8:], serial)
	binary.BigEndian.PutUint32(pkt[12:], 0x5A6B7C8D)
	pkt = append(pkt, body...)
	binary.BigEndian.PutUint32(pkt[12:], crc32.ChecksumIEEE(pkt))
	return pkt, nil
}

// smartDiscover broadcasts the newer discovery query and collects answers.
func smartDiscover(ctx context.Context, target string, wait time.Duration) ([]found, error) {
	pem, err := discoveryPublicKey()
	if err != nil {
		return nil, err
	}
	var serial [4]byte
	_, _ = rand.Read(serial[:])
	q, err := smartDiscoveryQuery(binary.BigEndian.Uint32(serial[:]), pem)
	if err != nil {
		return nil, err
	}
	return udpCollect(ctx, target, q, wait, func(data []byte, from netip.Addr) (found, bool) {
		if len(data) <= 16 {
			return found{}, false
		}
		return parseSmartDiscovery(data[16:], from)
	})
}

// parseSmartDiscovery reads the JSON of an answer. The source address of the
// datagram is trusted over the "ip" field in the body.
func parseSmartDiscovery(body []byte, from netip.Addr) (found, bool) {
	var r struct {
		ErrorCode int `json:"error_code"`
		Result    struct {
			DeviceType  string `json:"device_type"`
			DeviceModel string `json:"device_model"`
			MAC         string `json:"mac"`
			Scheme      struct {
				EncryptType string `json:"encrypt_type"`
				HTTPPort    int    `json:"http_port"`
				HTTPS       bool   `json:"is_support_https"`
				LV          int    `json:"lv"`
			} `json:"mgt_encrypt_schm"`
		} `json:"result"`
	}
	if json.Unmarshal(body, &r) != nil || r.ErrorCode != 0 || r.Result.DeviceType == "" {
		return found{}, false
	}
	res := r.Result
	f := found{Addr: from.String(), MAC: normalizeMAC(res.MAC), Model: res.DeviceModel,
		Port: res.Scheme.HTTPPort, KlapVer: res.Scheme.LV}
	switch {
	case !strings.EqualFold(res.Scheme.EncryptType, "KLAP"):
		f.Kind, f.Reason = kindUnsupported, "transport "+res.Scheme.EncryptType+" (not KLAP) is not supported"
	case res.Scheme.HTTPS:
		f.Kind, f.Reason = kindUnsupported, "HTTPS transport is not supported"
	case strings.HasPrefix(strings.ToUpper(res.DeviceType), "IOT."):
		f.Kind = kindKlapIOT
	default:
		f.Kind = kindKlapSmart
	}
	return f, true
}
