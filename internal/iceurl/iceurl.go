// Package iceurl provides shared STUN/TURN URI and host:port normalization.
package iceurl

import (
	"net"
	"strconv"
	"strings"
)

func stripScheme(raw string) (scheme string, rest string, matched bool) {
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(lower, "stun://"):
		return "stun", raw[7:], true
	case strings.HasPrefix(lower, "stuns://"):
		return "stuns", raw[8:], true
	case strings.HasPrefix(lower, "turn://"):
		return "turn", raw[7:], true
	case strings.HasPrefix(lower, "turns://"):
		return "turns", raw[8:], true
	case strings.HasPrefix(lower, "stun:"):
		return "stun", raw[5:], true
	case strings.HasPrefix(lower, "stuns:"):
		return "stuns", raw[6:], true
	case strings.HasPrefix(lower, "turn:"):
		return "turn", raw[5:], true
	case strings.HasPrefix(lower, "turns:"):
		return "turns", raw[6:], true
	default:
		return "", raw, false
	}
}

// CleanHostPort strips STUN/TURN URL schemes and query parameters, brackets IPv6
// literals, and appends defaultPort if no port is present.
func CleanHostPort(addr string, defaultPort string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}

	_, addr, _ = stripScheme(addr)
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}

	if idx := strings.Index(addr, "?"); idx != -1 {
		addr = strings.TrimSpace(addr[:idx])
		if addr == "" {
			return ""
		}
	}

	if defaultPort == "" {
		defaultPort = "3478"
	}

	// 1. Already valid host:port (including [ipv6]:port).
	if host, port, err := net.SplitHostPort(addr); err == nil {
		return net.JoinHostPort(host, port)
	}

	// 2. Bracketed IPv6 without port: [2001:db8::1] or [::1].
	if strings.HasPrefix(addr, "[") && strings.HasSuffix(addr, "]") {
		inner := addr[1 : len(addr)-1]
		return net.JoinHostPort(inner, defaultPort)
	}

	// 3. Unbracketed IP without port: 2001:db8::1, ::1, or 127.0.0.1.
	if ip := net.ParseIP(addr); ip != nil {
		return net.JoinHostPort(addr, defaultPort)
	}

	// 4. Unbracketed IPv6 with port: 2001:db8::1:19302.
	if lastColon := strings.LastIndex(addr, ":"); lastColon != -1 {
		possibleIP := addr[:lastColon]
		possiblePort := addr[lastColon+1:]
		if ip := net.ParseIP(possibleIP); ip != nil && strings.Contains(possibleIP, ":") {
			if _, err := strconv.Atoi(possiblePort); err == nil {
				return net.JoinHostPort(possibleIP, possiblePort)
			}
		}
	}

	// 5. Hostname without port: stun.l.google.com.
	return net.JoinHostPort(addr, defaultPort)
}

// FormatICEURL normalizes STUN/TURN URLs to RFC 7064/7065 URI syntax
// (e.g., stun:host:port, turn:host:port?transport=tcp), preserving query
// parameters and bracketing IPv6 literals.
func FormatICEURL(rawURL string, defaultScheme string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}

	scheme := strings.TrimSuffix(strings.ToLower(defaultScheme), ":")
	detectedScheme, rest, matched := stripScheme(rawURL)
	if matched {
		scheme = detectedScheme
	} else if strings.HasPrefix(rawURL, "//") {
		rest = rawURL[2:]
	}

	rest = strings.TrimSpace(rest)
	if rest == "" {
		return ""
	}

	var query string
	if qIdx := strings.Index(rest, "?"); qIdx != -1 {
		query = rest[qIdx:]
		rest = strings.TrimSpace(rest[:qIdx])
		if rest == "" {
			return ""
		}
	}

	if !strings.HasPrefix(rest, "[") {
		if ip := net.ParseIP(rest); ip != nil && strings.Contains(rest, ":") {
			rest = "[" + rest + "]"
		} else if lastColon := strings.LastIndex(rest, ":"); lastColon != -1 {
			possibleIP := rest[:lastColon]
			possiblePort := rest[lastColon+1:]
			if ip := net.ParseIP(possibleIP); ip != nil && strings.Contains(possibleIP, ":") {
				if _, err := strconv.Atoi(possiblePort); err == nil {
					rest = "[" + possibleIP + "]:" + possiblePort
				}
			}
		}
	}

	return scheme + ":" + rest + query
}
