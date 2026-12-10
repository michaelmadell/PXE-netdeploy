package smbclient

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseUNC(t *testing.T) {
	tests := []struct {
		in               string
		host, share, sub string
	}{
		{`\\nas01\backups`, "nas01", "backups", ""},
		{`\\nas01\backups\netdeploy\x`, "nas01", "backups", "netdeploy/x"},
		{`//10.0.0.5/b/c`, "10.0.0.5", "b", "c"},
	}
	for _, tc := range tests {
		h, s, sub, err := ParseUNC(tc.in)
		if err != nil || h != tc.host || s != tc.share || sub != tc.sub {
			t.Errorf("ParseUNC(%q) = (%q, %q, %q, %v), want (%q, %q, %q, nil)", tc.in, h, s, sub, err, tc.host, tc.share, tc.sub)
		}
	}
	for _, bad := range []string{`C:\x`, `\\nas01`, `\\nas01\\x`, `\\a\b\..\c`, `\\a\b\.\c`} {
		if _, _, _, err := ParseUNC(bad); err == nil {
			t.Errorf("ParseUNC(%q) succeeded, want error", bad)
		}
	}
}

func TestDialErrorNeverLeaksPassword(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	secret := "SuperSecretPass!9876"
	_, err := Dial(ctx, `\\127.0.0.1:1\share`, &Credential{Username: "smbuser", Password: secret})
	if err == nil {
		t.Fatal("expected dial error on port 1")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked password: %v", err)
	}
}
