package main

import (
	"encoding/base64"
	"strings"
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// wrap64 breaks s into lines of 64 characters (PEM).
func wrap64(s string) string {
	var sb strings.Builder
	for len(s) > 64 {
		sb.WriteString(s[:64])
		sb.WriteByte('\n')
		s = s[64:]
	}
	sb.WriteString(s)
	return sb.String()
}

// normalizeMAC returns the 12 lower-case hex digits of a MAC address in any
// notation ("AA:BB:..", "aa-bb-..", "aabb.."), or "" if s is not one.
func normalizeMAC(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
			sb.WriteRune(r)
		case r == ':' || r == '-' || r == '.':
		default:
			return ""
		}
	}
	if sb.Len() != 12 {
		return ""
	}
	return sb.String()
}

// colonMAC formats 12 hex digits as aa:bb:cc:dd:ee:ff.
func colonMAC(m string) string {
	if len(m) != 12 {
		return m
	}
	var parts []string
	for i := 0; i < 12; i += 2 {
		parts = append(parts, m[i:i+2])
	}
	return strings.Join(parts, ":")
}
