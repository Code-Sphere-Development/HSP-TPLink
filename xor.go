package main

import (
	"encoding/binary"
	"errors"
	"io"
	"strconv"
)

func itoa(n int) string { return strconv.Itoa(n) }

// The legacy Kasa protocol ("IOT" devices on TCP/UDP 9999) obfuscates JSON
// with an autokey XOR: the key starts at 171 and becomes the previous
// cipher byte. This is no encryption, only obfuscation.
const xorInitialKey = 171

// maxLegacyFrame bounds an answer; a strip's system info is a few KiB.
const maxLegacyFrame = 1 << 20

// xorEncrypt obfuscates plain (no length prefix: the UDP form).
func xorEncrypt(plain []byte) []byte {
	out := make([]byte, len(plain))
	key := byte(xorInitialKey)
	for i, b := range plain {
		key ^= b
		out[i] = key
	}
	return out
}

// xorDecrypt reverses xorEncrypt.
func xorDecrypt(cipher []byte) []byte {
	out := make([]byte, len(cipher))
	key := byte(xorInitialKey)
	for i, c := range cipher {
		out[i] = key ^ c
		key = c
	}
	return out
}

// xorFrame is the TCP form: a 4-byte big-endian length, then the obfuscated
// text.
func xorFrame(plain []byte) []byte {
	out := make([]byte, 4, 4+len(plain))
	binary.BigEndian.PutUint32(out, uint32(len(plain)))
	return append(out, xorEncrypt(plain)...)
}

// readXORFrame reads one TCP frame and returns its decoded text.
func readXORFrame(r io.Reader) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > maxLegacyFrame {
		return nil, errors.New("legacy answer has an invalid length")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, err
	}
	return xorDecrypt(buf), nil
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}
