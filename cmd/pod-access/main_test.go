package main

import "testing"

func TestTCPConfigurationBoundary(t *testing.T) {
	cfg, err := tcpConfig("", "", "/missing/cert", "/missing/key")
	if err != nil || cfg != nil {
		t.Fatal("disabled TCP must not require unrelated credentials")
	}
	for _, domain := range []string{"", "https://invalid", "tcp.example.org"} {
		if _, err := tcpConfig(":8443", domain, "/missing/cert", "/missing/key"); err == nil {
			t.Fatalf("enabled TCP accepted missing domain/cert: %q", domain)
		}
	}
}
