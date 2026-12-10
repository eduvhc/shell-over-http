package main

import (
	"encoding/base64"
	"strings"
	"testing"
)

// TestDecodeP verifies the GET-form `p` decoder accepts base64 in whatever shape
// a client produces: URL-safe or standard alphabet, padded or not, and with a
// literal '+' arriving as a space (how form decoding delivers it in a query).
func TestDecodeP(t *testing.T) {
	// Bytes {0xFB,0xF0,0x00} encode to "+/AA" in standard base64 and "-_AA" in
	// URL-safe — so every case below exercises the alphabet-specific chars (+ / - _)
	// and the "plus as space" path.
	want := string([]byte{0xFB, 0xF0, 0x00})
	std := base64.StdEncoding.EncodeToString([]byte(want))
	if !strings.Contains(std, "+") || !strings.Contains(std, "/") {
		t.Fatalf("test payload must exercise + and / in standard base64; got %q", std)
	}

	cases := map[string]string{
		"standard padded":  std,
		"standard raw":     base64.RawStdEncoding.EncodeToString([]byte(want)),
		"url-safe padded":  base64.URLEncoding.EncodeToString([]byte(want)),
		"url-safe raw":     base64.RawURLEncoding.EncodeToString([]byte(want)),
		"plus as space":    strings.ReplaceAll(std, "+", " "), // '+' delivered as space
		"padding stripped": strings.TrimRight(std, "="),
	}

	for name, in := range cases {
		got, err := decodeP(in)
		if err != nil {
			t.Errorf("%s: unexpected error: %v (input %q)", name, err, in)
			continue
		}
		if string(got) != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// TestDecodePRejectsGarbage keeps genuinely invalid input an error, not silent
// corruption.
func TestDecodePRejectsGarbage(t *testing.T) {
	if _, err := decodeP("!!!not base64!!!"); err == nil {
		t.Error("expected an error for non-base64 input, got nil")
	}
}
