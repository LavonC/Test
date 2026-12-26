package main

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSplitConsoleArgs(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		want    []string
		wantErr bool
	}{
		{
			name: "empty string",
			line: "",
			want: nil,
		},
		{
			name: "whitespace only",
			line: "   \t\r\n  ",
			want: nil,
		},
		{
			name: "simple tokens",
			line: "run node-B python hello.py",
			want: []string{"run", "node-B", "python", "hello.py"},
		},
		{
			name: "double quoted path with spaces",
			line: `run node-B python "./my examples/hello world.py" ./input.txt`,
			want: []string{"run", "node-B", "python", "./my examples/hello world.py", "./input.txt"},
		},
		{
			name: "single quoted path with spaces",
			line: `run node-B cpp './my examples/fib calc.cpp'`,
			want: []string{"run", "node-B", "cpp", "./my examples/fib calc.cpp"},
		},
		{
			name: "windows path unquoted with backslashes",
			line: `run node-B python C:\Users\name\file.py`,
			want: []string{"run", "node-B", "python", `C:\Users\name\file.py`},
		},
		{
			name: "windows path double quoted with spaces and backslashes",
			line: `run node-B python "C:\Users\my name\project dir\file.py"`,
			want: []string{"run", "node-B", "python", `C:\Users\my name\project dir\file.py`},
		},
		{
			name: "trailing escaped backslash inside double quotes",
			line: `"C:\Users\name\\" arg2`,
			want: []string{`C:\Users\name\`, "arg2"},
		},
		{
			name: "escaped double backslashes inside quotes",
			line: `"C:\\Users\\name\\\\" arg2`,
			want: []string{`C:\Users\name\\`, "arg2"},
		},
		{
			name: "escaped matching quotes inside quotes",
			line: `run node-B python "C:\Users\name\say \"hi\".py" 'it\'s.txt'`,
			want: []string{"run", "node-B", "python", `C:\Users\name\say "hi".py`, `it's.txt`},
		},
		{
			name: "empty quoted argument preserved",
			line: `cmd "" '' arg2`,
			want: []string{"cmd", "", "", "arg2"},
		},
		{
			name: "mixed single and double quotes inside each other",
			line: `echo "hello 'world'" 'foo "bar"'`,
			want: []string{"echo", "hello 'world'", `foo "bar"`},
		},
		{
			name:    "unclosed double quote",
			line:    `run node-B python "hello.py`,
			wantErr: true,
		},
		{
			name:    "unclosed single quote",
			line:    `run node-B python 'hello.py`,
			wantErr: true,
		},
		{
			name:    "escaped closing quote leaves quote unclosed",
			line:    `cmd "foo\"`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := splitConsoleArgs(tc.line)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("splitConsoleArgs(%q) expected error, got %#v", tc.line, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("splitConsoleArgs(%q) unexpected error: %v", tc.line, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("splitConsoleArgs(%q) = %#v, want %#v", tc.line, got, tc.want)
			}
		})
	}
}

func TestSplitCommandAndRemainder(t *testing.T) {
	tests := []struct {
		name          string
		line          string
		headCount     int
		wantHead      []string
		wantRemainder string
		wantErr       bool
	}{
		{
			name:          "exec preserves inner quotes verbatim",
			line:          `exec node-B grep "hello world" file.txt`,
			headCount:     2,
			wantHead:      []string{"exec", "node-B"},
			wantRemainder: `grep "hello world" file.txt`,
		},
		{
			name:          "shell preserves single quotes and operators",
			line:          `shell node-B echo 'a b' && echo "c d"`,
			headCount:     2,
			wantHead:      []string{"shell", "node-B"},
			wantRemainder: `echo 'a b' && echo "c d"`,
		},
		{
			name:          "stream preserves quotes and internal spacing",
			line:          `stream node-B "hello   world"  again`,
			headCount:     2,
			wantHead:      []string{"stream", "node-B"},
			wantRemainder: `"hello   world"  again`,
		},
		{
			name:          "quoted head token with verbatim remainder",
			line:          `exec "node B" echo "hi"`,
			headCount:     2,
			wantHead:      []string{"exec", "node B"},
			wantRemainder: `echo "hi"`,
		},
		{
			name:          "missing remainder",
			line:          `exec node-B`,
			headCount:     2,
			wantHead:      []string{"exec", "node-B"},
			wantRemainder: "",
		},
		{
			name:      "unclosed quote in head",
			line:      `exec "node-B whoami`,
			headCount: 2,
			wantErr:   true,
		},
		{
			name:          "unbalanced quote in remainder allowed verbatim",
			line:          `exec node-B echo 'raw`,
			headCount:     2,
			wantHead:      []string{"exec", "node-B"},
			wantRemainder: `echo 'raw`,
		},
		{
			name:          "peek command name only",
			line:          `EXEC node-B grep "a b"`,
			headCount:     1,
			wantHead:      []string{"EXEC"},
			wantRemainder: `node-B grep "a b"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotHead, gotRem, err := splitCommandAndRemainder(tc.line, tc.headCount)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error for %q, got head=%#v rem=%q", tc.line, gotHead, gotRem)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for %q: %v", tc.line, err)
			}
			if !reflect.DeepEqual(gotHead, tc.wantHead) || gotRem != tc.wantRemainder {
				t.Fatalf("splitCommandAndRemainder(%q, %d) = (%#v, %q), want (%#v, %q)",
					tc.line, tc.headCount, gotHead, gotRem, tc.wantHead, tc.wantRemainder)
			}
		})
	}
}

func TestPingTracker(t *testing.T) {
	pt := newPingTracker()

	pingID, err := pt.newPing("peer-A")
	if err != nil {
		t.Fatalf("newPing failed: %v", err)
	}
	if len(pingID) != 32 {
		t.Fatalf("expected 16-byte hex pingID (32 chars), got %d (%q)", len(pingID), pingID)
	}

	// Wrong peer must be rejected without consuming legitimate pending ping.
	if _, ok := pt.completePong("peer-evil", pingID); ok {
		t.Fatal("expected spoofed pong from wrong peer to be rejected")
	}
	// Unknown pingID must be rejected.
	if _, ok := pt.completePong("peer-A", "00000000000000000000000000000000"); ok {
		t.Fatal("expected unknown pong ID to be rejected")
	}
	// Legitimate peer succeeds once, replay fails.
	time.Sleep(5 * time.Millisecond)
	rtt, ok := pt.completePong("peer-A", pingID)
	if !ok || rtt <= 0 {
		t.Fatalf("expected valid pong with positive RTT, got ok=%v rtt=%v", ok, rtt)
	}
	if _, ok := pt.completePong("peer-A", pingID); ok {
		t.Fatal("expected replayed pong to be rejected")
	}

	// Expired pending ping must be rejected and evicted even without a newPing prune.
	staleID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pt.mu.Lock()
	pt.pendingPings[staleID] = pendingPing{peerID: "peer-A", sentAt: time.Now().Add(-pendingPingTTL - time.Second)}
	pt.mu.Unlock()
	if _, ok := pt.completePong("peer-A", staleID); ok {
		t.Fatal("expected expired pong (> pendingPingTTL) to be rejected")
	}
	pt.mu.Lock()
	_, stillPresent := pt.pendingPings[staleID]
	pt.mu.Unlock()
	if stillPresent {
		t.Fatal("expected expired pending ping entry to be evicted")
	}

	// Incoming ping payload validation and rate limiting (max 2/sec per peer).
	base := time.Now()
	if pt.allowIncomingPing("peer-B", "", base) {
		t.Fatal("expected empty ping payload to be rejected")
	}
	if pt.allowIncomingPing("peer-B", strings.Repeat("x", maxPingPayloadBytes+1), base) {
		t.Fatal("expected oversized ping payload (>64 bytes) to be rejected")
	}
	if !pt.allowIncomingPing("peer-B", "id1", base) {
		t.Fatal("expected 1st ping to be allowed")
	}
	if !pt.allowIncomingPing("peer-B", "id2", base.Add(100*time.Millisecond)) {
		t.Fatal("expected 2nd ping within 1s to be allowed")
	}
	if pt.allowIncomingPing("peer-B", "id3", base.Add(200*time.Millisecond)) {
		t.Fatal("expected 3rd ping within 1s to be rate-limited")
	}
	// Separate peer is unaffected.
	if !pt.allowIncomingPing("peer-C", "id1", base.Add(200*time.Millisecond)) {
		t.Fatal("expected ping from different peer to be allowed")
	}
	// After 1s window passes, peer-B is allowed again.
	if !pt.allowIncomingPing("peer-B", "id4", base.Add(time.Second)) {
		t.Fatal("expected ping after 1s window reset to be allowed")
	}
}
