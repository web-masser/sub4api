package service

import "testing"

func TestIncludedUnsentText(t *testing.T) {
	full := "Hello"
	if got := includedUnsentText("Hel", &full); got != "lo" {
		t.Fatalf("suffix = %q", got)
	}
	if got := includedUnsentText("Hello", &full); got != "" {
		t.Fatalf("repeat = %q", got)
	}
	if got := includedUnsentText("", &full); got != "Hello" {
		t.Fatalf("full = %q", got)
	}
	if got := includedUnsentText("other", &full); got != "" {
		t.Fatalf("divergent = %q", got)
	}
	if got := includedUnsentText("x", nil); got != "" {
		t.Fatalf("nil = %q", got)
	}
}
