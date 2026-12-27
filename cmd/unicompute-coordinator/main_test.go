package main

import (
	"testing"
)

func TestValidateConfig(t *testing.T) {
	cases := []struct {
		name           string
		turnPort       int
		minPort        int
		maxPort        int
		authToken      string
		insecureNoAuth bool
		wantErr        bool
	}{
		{"valid with auth token", 3478, 49152, 49252, "secret", false, false},
		{"valid auto default relay ports", 0, 0, 0, "secret", false, false},
		{"valid insecure no auth", 3478, 0, 65535, "", true, false},
		{"missing auth without insecure", 3478, 49152, 49252, "", false, true},
		{"negative turn port", -1, 49152, 49252, "secret", false, true},
		{"turn port above 65535", 65536, 49152, 49252, "secret", false, true},
		{"negative min port", 3478, -1, 49252, "secret", false, true},
		{"min port above 65535", 3478, 70000, 70001, "secret", false, true},
		{"negative max port", 3478, 0, -1, "secret", false, true},
		{"max port above 65535", 3478, 49152, 65536, "secret", false, true},
		{"privileged min port 1", 3478, 1, 49252, "secret", false, true},
		{"privileged min port 1023", 3478, 1023, 49252, "secret", false, true},
		{"privileged max port 80", 3478, 0, 80, "secret", false, true},
		{"privileged max port 1023", 3478, 0, 1023, "secret", false, true},
		{"non-privileged boundary 1024", 3478, 1024, 2048, "secret", false, false},
		{"inverted port range", 3478, 50000, 49000, "secret", false, true},
		{"min port exceeds default max 49252", 3478, 49253, 0, "secret", false, true},
		{"min port within default max 49252", 3478, 49252, 0, "secret", false, false},
		{"max port below default min 49152", 3478, 0, 20000, "secret", false, true},
		{"max port 49151 below default min 49152", 3478, 0, 49151, "secret", false, true},
		{"max port equals default min 49152", 3478, 0, 49152, "secret", false, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateConfig(tc.turnPort, tc.minPort, tc.maxPort, tc.authToken, tc.insecureNoAuth)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateConfig(%d,%d,%d,%q,%v) err=%v, wantErr=%v",
					tc.turnPort, tc.minPort, tc.maxPort, tc.authToken, tc.insecureNoAuth, err, tc.wantErr)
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
