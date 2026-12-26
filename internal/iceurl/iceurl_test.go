package iceurl

import "testing"

func TestCleanHostPort(t *testing.T) {
	cases := []struct {
		addr        string
		defaultPort string
		want        string
	}{
		{"stun.l.google.com:19302", "3478", "stun.l.google.com:19302"},
		{"stun:stun.l.google.com:19302", "3478", "stun.l.google.com:19302"},
		{"stun://stun.l.google.com:19302", "3478", "stun.l.google.com:19302"},
		{"stuns://stun.l.google.com:5349", "3478", "stun.l.google.com:5349"},
		{"turn:relay.example.com:3478?transport=udp", "3478", "relay.example.com:3478"},
		{"turns://relay.example.com?transport=tcp", "5349", "relay.example.com:5349"},
		{"stun.l.google.com", "3478", "stun.l.google.com:3478"},
		{"stun.l.google.com", "", "stun.l.google.com:3478"},
		{"[::1]", "3478", "[::1]:3478"},
		{"2001:db8::1", "3478", "[2001:db8::1]:3478"},
		{"2001:db8::1:19302", "3478", "[2001:db8::1]:19302"},
		{"", "3478", ""},
		{"   ", "3478", ""},
		{"stun:", "3478", ""},
		{"turn://?transport=udp", "3478", ""},
	}
	for _, tc := range cases {
		if got := CleanHostPort(tc.addr, tc.defaultPort); got != tc.want {
			t.Errorf("CleanHostPort(%q, %q) = %q, want %q", tc.addr, tc.defaultPort, got, tc.want)
		}
	}
}

func TestFormatICEURL(t *testing.T) {
	cases := []struct {
		raw           string
		defaultScheme string
		want          string
	}{
		{"stun.l.google.com:19302", "stun", "stun:stun.l.google.com:19302"},
		{"stun://stun.l.google.com:19302", "stun", "stun:stun.l.google.com:19302"},
		{"//relay.example.com:3478?transport=tcp", "turn", "turn:relay.example.com:3478?transport=tcp"},
		{"TURNS://relay.example.com:5349?transport=tcp", "stun", "turns:relay.example.com:5349?transport=tcp"},
		{"2001:db8::1", "stun", "stun:[2001:db8::1]"},
		{"2001:db8::1:19302", "stun", "stun:[2001:db8::1]:19302"},
		{"[2001:db8::1]:19302", "stun", "stun:[2001:db8::1]:19302"},
		{"", "stun", ""},
		{"stun:", "stun", ""},
		{"stun://?transport=udp", "stun", ""},
	}
	for _, tc := range cases {
		if got := FormatICEURL(tc.raw, tc.defaultScheme); got != tc.want {
			t.Errorf("FormatICEURL(%q, %q) = %q, want %q", tc.raw, tc.defaultScheme, got, tc.want)
		}
	}
}
