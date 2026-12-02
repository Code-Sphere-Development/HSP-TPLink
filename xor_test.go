package main

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// The well-known obfuscation of the system info query, as published in
// public descriptions of the protocol; the first bytes are checked by hand
// ('{' 0x7b ^ 0xab = 0xd0, '"' 0x22 ^ 0xd0 = 0xf2, 's' 0x73 ^ 0xf2 = 0x81).
const sysinfoQueryHex = "d0f281f88bff9af7d5ef94b6d1b4c09fec95e68fe187e8caf08bf68bf6"

func TestXORKnownVector(t *testing.T) {
	plain := []byte(`{"system":{"get_sysinfo":{}}}`)
	got := hex.EncodeToString(xorEncrypt(plain))
	if got != sysinfoQueryHex {
		t.Fatalf("encrypt = %s, want %s", got, sysinfoQueryHex)
	}
	raw, _ := hex.DecodeString(sysinfoQueryHex)
	if !bytes.Equal(xorDecrypt(raw), plain) {
		t.Fatal("decrypt of the known vector")
	}
	frame := xorFrame(plain)
	if hex.EncodeToString(frame[:4]) != "0000001d" || hex.EncodeToString(frame[4:]) != sysinfoQueryHex {
		t.Fatalf("frame = %x", frame)
	}
}

func TestXORRoundTripAndEdges(t *testing.T) {
	for _, in := range [][]byte{{}, {0}, []byte("x"), bytes.Repeat([]byte{0xff, 0x00, 0x7b}, 1000)} {
		if !bytes.Equal(xorDecrypt(xorEncrypt(in)), in) {
			t.Fatalf("round trip of %d bytes", len(in))
		}
	}
	got, err := readXORFrame(bytes.NewReader(xorFrame([]byte(`{"a":1}`))))
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("%q %v", got, err)
	}
	for name, in := range map[string][]byte{
		"empty":     {},
		"short hdr": {0, 0},
		"zero len":  {0, 0, 0, 0},
		"huge len":  {0xff, 0xff, 0xff, 0xff, 1},
		"truncated": {0, 0, 0, 5, 1, 2},
	} {
		if _, err := readXORFrame(bytes.NewReader(in)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
