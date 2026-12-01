package main

import "testing"

func TestStartupRejectsInvalidHostIdentityBeforeReadingCredentials(t *testing.T) {
	for _, host := range []string{"", "h123456", "h12345678", "h123456/", "H1234567", "h123456A"} {
		t.Run(host, func(t *testing.T) {
			t.Setenv("MORDE_HOST_ID", host)
			t.Setenv("MORDE_RUNTIME_GENERATION", "1")
			if validHostID(host) {
				t.Fatalf("invalid Host ID %q accepted", host)
			}
			if err := run(); err == nil || err.Error() != "invalid Host ID" {
				t.Fatalf("startup error = %v", err)
			}
			if err := healthcheck(); err == nil || err.Error() != "invalid Host ID" {
				t.Fatalf("healthcheck error = %v", err)
			}
		})
	}
	if !validHostID("h123abc9") {
		t.Fatal("valid Host ID rejected")
	}
}

func TestStartupRejectsInvalidGenerationBeforeReadingCredentials(t *testing.T) {
	for _, generation := range []string{"", "0", "-1", "abc", "9223372036854775808"} {
		t.Run(generation, func(t *testing.T) {
			t.Setenv("MORDE_HOST_ID", "h1234567")
			t.Setenv("MORDE_RUNTIME_GENERATION", generation)
			if err := run(); err == nil || err.Error() != "invalid runtime generation" {
				t.Fatalf("startup error = %v", err)
			}
		})
	}
}
