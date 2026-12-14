package config

import (
	"strings"
	"testing"
)

func TestPublicOriginMatchesBrowserSerialization(t *testing.T) {
	for input, want := range map[string]string{
		"https://Console.Example:443/": "https://console.example",
		"http://LOCALHOST:080":         "http://localhost",
		"https://console.example:0080": "https://console.example:80",
		"http://[2001:0db8:0:0::1]:80": "http://[2001:db8::1]",
		"https://bücher.example":       "https://xn--bcher-kva.example",
	} {
		got, err := (ServerConfig{PublicURL: input}).PublicOrigin()
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"https://127.1", "https://0x7f000001", "https://console.example:70000", "https://console.example?", "https://user@console.example", "https://[fe80::1%25eth0]", "https://console.example/%2F"} {
		if got, err := (ServerConfig{PublicURL: input}).PublicOrigin(); err == nil {
			t.Errorf("accepted %s as %s", input, got)
		}
	}
}

func TestPublicOriginBoundsInputBeforeIDNA(t *testing.T) {
	base := "https://x/"
	validLengthInput := base + strings.Repeat("a", maxPublicURLBytes-len(base))
	if len(validLengthInput) != maxPublicURLBytes {
		t.Fatalf("test input length = %d, want %d", len(validLengthInput), maxPublicURLBytes)
	}
	if _, err := (ServerConfig{PublicURL: validLengthInput}).PublicOrigin(); err == nil {
		// The bound allows parsing to proceed; the oversized DNS label must be
		// rejected by host validation rather than by an input-length shortcut.
		t.Fatal("accepted a hostname with an invalid oversized DNS label")
	}
	tooLongInput := validLengthInput + "a"
	if _, err := (ServerConfig{PublicURL: tooLongInput}).PublicOrigin(); err == nil {
		t.Fatalf("accepted public URL with %d bytes, limit is %d", len(tooLongInput), maxPublicURLBytes)
	}
}
