package main

import (
	"slices"
	"strings"
	"testing"
)

func TestLocalOnlyListeners(t *testing.T) {
	got, err := listenAddresses("127.0.0.1:5480, [::1]:5481, localhost:5482", true)
	want := []string{"127.0.0.1:5480", "[::1]:5481", "127.0.0.1:5482"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("loopback addresses = %v, %v, want %v", got, err, want)
	}

	for _, raw := range []string{
		"0.0.0.0:5480", "[::]:5480", ":5480", "192.0.2.1:5480", "127.0.0.2:5480",
		"localhost.example:5480", "[::ffff:127.0.0.1]:5480", "[::1%zone]:5480",
		"", "localhost", "localhost:", "127.0.0.1:65536", "localhost:http", "::1:5480",
		"127.0.0.1:5480,", "localhost:5480, 0.0.0.0:5481",
	} {
		got, err := listenAddresses(raw, true)
		if got != nil || err == nil || !strings.Contains(err.Error(), "--local-only") {
			t.Errorf("expected full refusal for %q, got %v, %v", raw, got, err)
		}
	}
}

func TestUnrestrictedListeners(t *testing.T) {
	got, err := listenAddresses("127.0.0.1:5480, 192.0.2.1:5480", false)
	if err != nil || !slices.Equal(got, []string{"127.0.0.1:5480", "192.0.2.1:5480"}) {
		t.Fatalf("existing multi-interface configuration changed: %v, %v", got, err)
	}
}
