package main

import (
	"testing"
)

func TestValidateConfig(t *testing.T) {
	cases := []struct {
		name           string
		minPort        int
		maxPort        int
		authToken      string
		insecureNoAuth bool
		wantErr        bool
	}{
		{"valid with auth token", 49152, 49252, "secret", false, false},
		{"valid insecure no auth", 0, 65535, "", true, false},
		{"missing auth without insecure", 49152, 49252, "", false, true},
		{"negative min port", -1, 49252, "secret", false, true},
		{"min port above 65535", 70000, 70001, "secret", false, true},
		{"negative max port", 0, -1, "secret", false, true},
		{"max port above 65535", 49152, 65536, "secret", false, true},
		{"inverted port range", 50000, 49000, "secret", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfig(tc.minPort, tc.maxPort, tc.authToken, tc.insecureNoAuth)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateConfig(%d,%d,%q,%v) err=%v, wantErr=%v",
					tc.minPort, tc.maxPort, tc.authToken, tc.insecureNoAuth, err, tc.wantErr)
			}
		})
	}
}

func TestParseEnvBool(t *testing.T) {
	t.Run("unset uses fallback", func(t *testing.T) {
		t.Setenv("UNICOMPUTE_TURN", "")
		got, err := parseEnvBool("UNICOMPUTE_TURN", true)
		if err != nil || !got {
			t.Fatalf("expected fallback true, got %v err=%v", got, err)
		}
	})

	cases := []struct {
		raw     string
		want    bool
		wantErr bool
	}{
		{"TRUE", true, false},
		{"False", false, false},
		{"1", true, false},
		{"0", false, false},
		{" tRuE ", true, false},
		{"notabool", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("UNICOMPUTE_TURN", tc.raw)
			got, err := parseEnvBool("UNICOMPUTE_TURN", false)
			if (err != nil) != tc.wantErr {
				t.Fatalf("parseEnvBool(%q) err=%v, wantErr=%v", tc.raw, err, tc.wantErr)
			}
			if !tc.wantErr && got != tc.want {
				t.Fatalf("parseEnvBool(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseEnvInt(t *testing.T) {
	t.Setenv("UNICOMPUTE_TURN_MIN_PORT", "")
	got, err := parseEnvInt("UNICOMPUTE_TURN_MIN_PORT", 49152)
	if err != nil || got != 49152 {
		t.Fatalf("expected fallback 49152, got %d err=%v", got, err)
	}

	t.Setenv("UNICOMPUTE_TURN_MIN_PORT", " 50000 ")
	got, err = parseEnvInt("UNICOMPUTE_TURN_MIN_PORT", 49152)
	if err != nil || got != 50000 {
		t.Fatalf("expected 50000, got %d err=%v", got, err)
	}

	t.Setenv("UNICOMPUTE_TURN_MIN_PORT", "abc")
	if _, err := parseEnvInt("UNICOMPUTE_TURN_MIN_PORT", 49152); err == nil {
		t.Fatal("expected error for non-integer env var")
	}
}

func TestFormatTURNURL(t *testing.T) {
	cases := []struct {
		ip   string
		port string
		want string
	}{
		{"203.0.113.10", "3478", "turn:203.0.113.10:3478"},
		{"2001:db8::1", "3478", "turn:[2001:db8::1]:3478"},
		{"relay.example.edu", "5349", "turn:relay.example.edu:5349"},
	}
	for _, tc := range cases {
		if got := formatTURNURL(tc.ip, tc.port); got != tc.want {
			t.Errorf("formatTURNURL(%q, %q) = %q, want %q", tc.ip, tc.port, got, tc.want)
		}
	}
}
