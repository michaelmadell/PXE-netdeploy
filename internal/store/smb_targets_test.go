package store

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestSmbTargetsCRUDAndSyncState(t *testing.T) {
	ctx := context.Background()
	s, now := testStore(t)

	// Create a share-credential secret for the target.
	sec, err := s.CreateSecret(ctx, NewSecret{
		Name:           "smb-ro",
		Kind:           "share-credential",
		Hint:           ptr("netdeploy-smb"),
		KeyFingerprint: hash('k'),
		Seal: func(id string, valueVersion int64) ([]byte, error) {
			return []byte("sealed-secret"), nil
		},
	})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}

	// Create target with LocalPath + CredentialSecretID.
	created, err := s.CreateSmbTarget(ctx, SmbTarget{
		Name:               "Local Share",
		UNCPath:            `\\10.77.0.1\netdeploy-images`,
		LocalPath:          ptr(`C:\ProgramData\netdeploy-share`),
		CredentialSecretID: &sec.ID,
		Managed:            true,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}
	if created.ID == "" {
		t.Fatal("expected generated ID")
	}
	if created.Version != 1 {
		t.Fatalf("Version = %d, want 1", created.Version)
	}
	if !created.Managed || created.LocalPath == nil || *created.LocalPath != `C:\ProgramData\netdeploy-share` {
		t.Fatalf("created target fields: %+v", created)
	}
	if created.CredentialSecretID == nil || *created.CredentialSecretID != sec.ID {
		t.Fatalf("CredentialSecretID = %v, want %s", created.CredentialSecretID, sec.ID)
	}

	// Verify SmbTarget and ListSmbTargets.
	got, err := s.SmbTarget(ctx, created.ID)
	if err != nil {
		t.Fatalf("SmbTarget: %v", err)
	}
	if got.ID != created.ID || got.Name != created.Name || got.UNCPath != created.UNCPath {
		t.Fatalf("SmbTarget = %+v, want %+v", got, created)
	}
	if _, err := s.SmbTarget(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing SmbTarget = %v, want ErrNotFound", err)
	}

	list, err := s.ListSmbTargets(ctx)
	if err != nil {
		t.Fatalf("ListSmbTargets: %v", err)
	}
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("ListSmbTargets = %+v", list)
	}

	// Duplicate name returns ErrConflict.
	if _, err := s.CreateSmbTarget(ctx, SmbTarget{
		Name:    "Local Share",
		UNCPath: `\\10.77.0.2\other`,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate CreateSmbTarget = %v, want ErrConflict", err)
	}

	// UpdateSmbTarget bumps Version and rejects stale version with ErrPreconditionFailed.
	*now = now.Add(time.Minute)
	toUpdate := created
	toUpdate.UNCPath = `\\10.77.0.1\netdeploy-v2`
	updated, err := s.UpdateSmbTarget(ctx, toUpdate, created.Version)
	if err != nil {
		t.Fatalf("UpdateSmbTarget: %v", err)
	}
	if updated.Version != 2 || updated.UNCPath != `\\10.77.0.1\netdeploy-v2` {
		t.Fatalf("updated = %+v", updated)
	}
	if _, err := s.UpdateSmbTarget(ctx, toUpdate, 1); !errors.Is(err, ErrPreconditionFailed) {
		t.Fatalf("stale UpdateSmbTarget = %v, want ErrPreconditionFailed", err)
	}

	// Create a Windows image, boot image, and SMB profile referencing the target.
	iso := hash('a')
	u := completeUpload(t, s, iso, "win11.iso")
	im, _, err := s.CreateImageImport(ctx, NewImageImport{Name: "Win11", UploadID: u.ID}, "image.import")
	if err != nil {
		t.Fatalf("CreateImageImport: %v", err)
	}
	tree, err := s.InsertTree(ctx, NewTree{
		Kind:    TreeImage,
		Entries: []NewTreeEntry{{Path: "setup.exe", Fold: "setup.exe", SHA256: hash('b'), Size: 10}},
	})
	if err != nil {
		t.Fatalf("InsertTree: %v", err)
	}
	if err := s.CompleteImageImport(ctx, im.ID, ImportResult{Kind: "windows", TreeID: tree, Details: json.RawMessage(`{}`)}); err != nil {
		t.Fatalf("CompleteImageImport: %v", err)
	}
	bi, err := s.CreateBootImage(ctx, BootImageInput{
		Name: "pe", SourceImageID: im.ID, SourceIndex: 1, Architecture: "x64",
		ServerURLs: []string{"http://x"}, Builder: "auto", Bootmgr: "auto", TFTPBlockSize: 16384, TFTPWindowSize: 16,
	})
	if err != nil {
		t.Fatalf("CreateBootImage: %v", err)
	}
	prof, err := s.CreateProfile(ctx, ProfileInput{
		Name:                 "Win11 SMB",
		BootImageID:          bi.ID,
		InstallImageID:       im.ID,
		EditionIndex:         1,
		InstallMethod:        "smb",
		SMBTargetID:          &created.ID,
		Identity:             json.RawMessage(`{"mode":"none"}`),
		BootOrderAfterDeploy: "disk-first",
	})
	if err != nil {
		t.Fatalf("CreateProfile: %v", err)
	}

	// SmbTargetProfiles returns referencing profiles.
	profs, err := s.SmbTargetProfiles(ctx, created.ID)
	if err != nil {
		t.Fatalf("SmbTargetProfiles: %v", err)
	}
	if len(profs) != 1 || profs[0].ID != prof.ID {
		t.Fatalf("SmbTargetProfiles = %+v, want [%s]", profs, prof.ID)
	}

	// Verify smb.sync job kind is accepted by jobs table.
	syncJob, err := s.CreateJob(ctx, NewJob{Kind: "smb.sync", ResourceID: ptr(created.ID + ":" + im.ID)})
	if err != nil {
		t.Fatalf("CreateJob(smb.sync): %v", err)
	}

	// UpsertSmbTargetImage transitions: pending -> syncing -> ready.
	if err := s.UpsertSmbTargetImage(ctx, SmbTargetImage{
		SmbTargetID: created.ID,
		ImageID:     im.ID,
		TreeID:      tree,
		Status:      "pending",
		JobID:       &syncJob.ID,
	}); err != nil {
		t.Fatalf("UpsertSmbTargetImage(pending): %v", err)
	}
	row, err := s.SmbTargetImage(ctx, created.ID, im.ID)
	if err != nil || row.Status != "pending" || row.JobID == nil || *row.JobID != syncJob.ID {
		t.Fatalf("pending row = %+v, err = %v", row, err)
	}

	if err := s.UpsertSmbTargetImage(ctx, SmbTargetImage{
		SmbTargetID: created.ID,
		ImageID:     im.ID,
		TreeID:      tree,
		Status:      "syncing",
		JobID:       &syncJob.ID,
	}); err != nil {
		t.Fatalf("UpsertSmbTargetImage(syncing): %v", err)
	}
	row, err = s.SmbTargetImage(ctx, created.ID, im.ID)
	if err != nil || row.Status != "syncing" {
		t.Fatalf("syncing row = %+v, err = %v", row, err)
	}

	syncedAt := now.Add(2 * time.Minute).UTC()
	if err := s.UpsertSmbTargetImage(ctx, SmbTargetImage{
		SmbTargetID: created.ID,
		ImageID:     im.ID,
		TreeID:      tree,
		Status:      "ready",
		JobID:       &syncJob.ID,
		SyncedAt:    &syncedAt,
	}); err != nil {
		t.Fatalf("UpsertSmbTargetImage(ready): %v", err)
	}
	row, err = s.SmbTargetImage(ctx, created.ID, im.ID)
	if err != nil || row.Status != "ready" || row.SyncedAt == nil || !row.SyncedAt.Equal(syncedAt) {
		t.Fatalf("ready row = %+v, err = %v", row, err)
	}

	rows, err := s.ListSmbTargetImages(ctx, created.ID)
	if err != nil || len(rows) != 1 || rows[0].ImageID != im.ID {
		t.Fatalf("ListSmbTargetImages = %+v, err = %v", rows, err)
	}

	// DeleteSmbTargetImagesByImage returns deleted rows and removes them.
	deleted, err := s.DeleteSmbTargetImagesByImage(ctx, im.ID)
	if err != nil {
		t.Fatalf("DeleteSmbTargetImagesByImage: %v", err)
	}
	if len(deleted) != 1 || deleted[0].SmbTargetID != created.ID || deleted[0].ImageID != im.ID {
		t.Fatalf("deleted = %+v", deleted)
	}
	if _, err := s.SmbTargetImage(ctx, created.ID, im.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SmbTargetImage after delete = %v, want ErrNotFound", err)
	}

	// Re-insert a sync row, then DeleteSmbTarget removes target and cascades sync rows.
	if err := s.UpsertSmbTargetImage(ctx, SmbTargetImage{
		SmbTargetID: created.ID,
		ImageID:     im.ID,
		TreeID:      tree,
		Status:      "ready",
		SyncedAt:    &syncedAt,
	}); err != nil {
		t.Fatalf("re-insert UpsertSmbTargetImage: %v", err)
	}
	if err := s.DeleteSmbTarget(ctx, created.ID); err != nil {
		t.Fatalf("DeleteSmbTarget: %v", err)
	}
	if _, err := s.SmbTarget(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SmbTarget after delete = %v, want ErrNotFound", err)
	}
	if _, err := s.SmbTargetImage(ctx, created.ID, im.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SmbTargetImage after target delete = %v, want ErrNotFound", err)
	}
	if err := s.DeleteSmbTarget(ctx, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteSmbTarget = %v, want ErrNotFound", err)
	}
}

func TestDeleteSecretInUseBySmbTarget(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)

	mkSecret := func(name string) Secret {
		t.Helper()
		sec, err := s.CreateSecret(ctx, NewSecret{
			Name:           name,
			Kind:           "share-credential",
			KeyFingerprint: hash('s'),
			Seal:           func(string, int64) ([]byte, error) { return []byte("sealed"), nil },
		})
		if err != nil {
			t.Fatalf("CreateSecret(%s): %v", name, err)
		}
		return sec
	}

	readSec := mkSecret("smb-read")
	writeSec := mkSecret("smb-write")

	target, err := s.CreateSmbTarget(ctx, SmbTarget{
		Name:                    "Protected Share",
		UNCPath:                 `\\10.77.0.1\protected`,
		CredentialSecretID:      &readSec.ID,
		WriteCredentialSecretID: &writeSec.ID,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	for _, id := range []string{readSec.ID, writeSec.ID} {
		if err := s.DeleteSecret(ctx, id); !errors.Is(err, ErrSecretInUse) {
			t.Fatalf("DeleteSecret(%s) = %v, want ErrSecretInUse", id, err)
		}
	}

	if err := s.DeleteSmbTarget(ctx, target.ID); err != nil {
		t.Fatalf("DeleteSmbTarget: %v", err)
	}
	for _, id := range []string{readSec.ID, writeSec.ID} {
		if err := s.DeleteSecret(ctx, id); err != nil {
			t.Fatalf("DeleteSecret(%s) after target delete: %v", id, err)
		}
	}
}
