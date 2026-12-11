package main

import (
	"context"
	"testing"

	"github.com/michaelmadell/pxe-netdeploy/internal/smbhost"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

func TestCheckSmbTargetNameAvailableAndOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir, store.Options{})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	if err := checkSmbTargetNameAvailable(ctx, st, "Local SMB"); err != nil {
		t.Fatalf("expected name to be available, got: %v", err)
	}

	if _, err := st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:    "Local SMB",
		UNCPath: `\\10.77.0.1\netdeploy-images`,
	}); err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	if err := checkSmbTargetNameAvailable(ctx, st, "Local SMB"); err == nil {
		t.Fatal("expected error for duplicate SMB target name, got nil")
	}

	// If recordManagedSmbTarget fails on duplicate name, it must not leave an orphaned secret.
	_, err = recordManagedSmbTarget(ctx, st, dataDir, "Local SMB", "netdeploy-smb", "SuperSecretPass!1", smbhost.CreateResult{
		UNCPath:   `\\10.77.0.1\netdeploy-images`,
		LocalPath: "/srv/netdeploy-share",
	})
	if err == nil {
		t.Fatal("expected error from duplicate recordManagedSmbTarget, got nil")
	}
	n, err := st.CountSecrets(ctx)
	if err != nil {
		t.Fatalf("CountSecrets: %v", err)
	}
	if n != 0 {
		t.Fatalf("CountSecrets = %d, want 0 (orphaned secret must be cleaned up)", n)
	}
}
