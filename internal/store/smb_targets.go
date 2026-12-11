package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

var (
	// ErrConflict: a unique constraint conflict (alias of ErrDuplicate).
	ErrConflict = ErrDuplicate
	// ErrPreconditionFailed: optimistic lock version mismatch (alias of ErrVersionMismatch).
	ErrPreconditionFailed = ErrVersionMismatch
)

// SmbTarget is an smb_targets row (ADR 0037).
type SmbTarget struct {
	ID                      string
	Name                    string
	UNCPath                 string
	LocalPath               *string
	CredentialSecretID      *string
	WriteCredentialSecretID *string
	Managed                 bool
	Version                 int
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// SmbTargetImage tracks the staging state of one image on one SMB target.
type SmbTargetImage struct {
	SmbTargetID string
	ImageID     string
	TreeID      string
	Status      string
	JobID       *string
	Error       *string
	SyncedAt    *time.Time
}

const smbTargetCols = `id, name, unc_path, local_path, credential_secret_id, write_credential_secret_id, managed, version, created_at, updated_at`

const smbTargetImageCols = `smb_target_id, image_id, tree_id, status, job_id, synced_at, error`

func scanSmbTarget(r rowScanner) (SmbTarget, error) {
	var t SmbTarget
	var localPath, credID, writeCredID sql.NullString
	var managed int
	var created, updated int64
	if err := r.Scan(&t.ID, &t.Name, &t.UNCPath, &localPath, &credID, &writeCredID, &managed, &t.Version, &created, &updated); err != nil {
		return SmbTarget{}, err
	}
	t.LocalPath = fromNullStr(localPath)
	t.CredentialSecretID = fromNullStr(credID)
	t.WriteCredentialSecretID = fromNullStr(writeCredID)
	t.Managed = managed == 1
	t.CreatedAt, t.UpdatedAt = fromMS(created), fromMS(updated)
	return t, nil
}

func scanSmbTargetImage(r rowScanner) (SmbTargetImage, error) {
	var row SmbTargetImage
	var jobID, errMsg sql.NullString
	var syncedAt sql.NullInt64
	if err := r.Scan(&row.SmbTargetID, &row.ImageID, &row.TreeID, &row.Status, &jobID, &syncedAt, &errMsg); err != nil {
		return SmbTargetImage{}, err
	}
	row.JobID = fromNullStr(jobID)
	row.SyncedAt = fromNullMS(syncedAt)
	row.Error = fromNullStr(errMsg)
	return row, nil
}

// ListSmbTargets returns all SMB targets ordered by name then id.
func (s *Store) ListSmbTargets(ctx context.Context) ([]SmbTarget, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+smbTargetCols+` FROM smb_targets ORDER BY name, id`)
	if err != nil {
		return nil, fmt.Errorf("store: list smb targets: %w", err)
	}
	defer rows.Close()
	out := make([]SmbTarget, 0)
	for rows.Next() {
		t, err := scanSmbTarget(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list smb targets: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list smb targets: %w", err)
	}
	return out, nil
}

// SmbTarget reads one SMB target by ID. Returns ErrNotFound if missing.
func (s *Store) SmbTarget(ctx context.Context, id string) (SmbTarget, error) {
	t, err := scanSmbTarget(s.r.QueryRowContext(ctx, `SELECT `+smbTargetCols+` FROM smb_targets WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return SmbTarget{}, ErrNotFound
	}
	if err != nil {
		return SmbTarget{}, fmt.Errorf("store: read smb target: %w", err)
	}
	return t, nil
}

// CreateSmbTarget inserts a new SMB target. Returns ErrConflict on duplicate name.
func (s *Store) CreateSmbTarget(ctx context.Context, t SmbTarget) (SmbTarget, error) {
	id := t.ID
	if id == "" {
		id = newID()
	}
	now := ms(s.now())
	_, err := s.w.ExecContext(ctx, `INSERT INTO smb_targets (id, name, unc_path, local_path, credential_secret_id, write_credential_secret_id, managed, version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		id, t.Name, t.UNCPath, nullStr(t.LocalPath), nullStr(t.CredentialSecretID), nullStr(t.WriteCredentialSecretID), boolInt(t.Managed), now, now)
	if err != nil {
		if uniqueViolation(err, "") {
			return SmbTarget{}, fmt.Errorf("%w: smb target name %q", ErrConflict, t.Name)
		}
		return SmbTarget{}, fmt.Errorf("store: create smb target: %w", err)
	}
	return s.SmbTarget(ctx, id)
}

// UpdateSmbTarget replaces an SMB target's mutable fields if its version matches wantVersion.
// Returns ErrNotFound, ErrPreconditionFailed, or ErrConflict.
func (s *Store) UpdateSmbTarget(ctx context.Context, t SmbTarget, wantVersion int) (SmbTarget, error) {
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var v int
		if err := tx.QueryRowContext(ctx, `SELECT version FROM smb_targets WHERE id = ?`, t.ID).Scan(&v); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: update smb target: %w", err)
		}
		if v != wantVersion {
			return ErrPreconditionFailed
		}
		_, err := tx.ExecContext(ctx, `UPDATE smb_targets
			SET name = ?, unc_path = ?, local_path = ?, credential_secret_id = ?, write_credential_secret_id = ?, managed = ?, version = version + 1, updated_at = ?
			WHERE id = ?`,
			t.Name, t.UNCPath, nullStr(t.LocalPath), nullStr(t.CredentialSecretID), nullStr(t.WriteCredentialSecretID), boolInt(t.Managed), ms(s.now()), t.ID)
		if err != nil {
			if uniqueViolation(err, "") {
				return fmt.Errorf("%w: smb target name %q", ErrConflict, t.Name)
			}
			return fmt.Errorf("store: update smb target: %w", err)
		}
		return nil
	})
	if err != nil {
		return SmbTarget{}, err
	}
	return s.SmbTarget(ctx, t.ID)
}

// DeleteSmbTarget deletes an SMB target and cascades its smb_target_images rows.
// Returns ErrNotFound if missing.
func (s *Store) DeleteSmbTarget(ctx context.Context, id string) error {
	res, err := s.w.ExecContext(ctx, `DELETE FROM smb_targets WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete smb target: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SmbTargetProfiles returns all profiles that reference the given SMB target.
func (s *Store) SmbTargetProfiles(ctx context.Context, id string) ([]Profile, error) {
	ids, err := s.ids(ctx, `SELECT id FROM profiles WHERE smb_target_id = ? ORDER BY id`, id)
	if err != nil {
		return nil, fmt.Errorf("store: smb target profiles: %w", err)
	}
	out := make([]Profile, 0, len(ids))
	for _, pid := range ids {
		p, err := s.Profile(ctx, pid)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// ListSmbTargetImages returns all image sync rows for a target ordered by image_id.
func (s *Store) ListSmbTargetImages(ctx context.Context, targetID string) ([]SmbTargetImage, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+smbTargetImageCols+` FROM smb_target_images WHERE smb_target_id = ? ORDER BY image_id`, targetID)
	if err != nil {
		return nil, fmt.Errorf("store: list smb target images: %w", err)
	}
	defer rows.Close()
	out := make([]SmbTargetImage, 0)
	for rows.Next() {
		row, err := scanSmbTargetImage(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list smb target images: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list smb target images: %w", err)
	}
	return out, nil
}

// SmbTargetImage reads one image sync row for a target. Returns ErrNotFound if missing.
func (s *Store) SmbTargetImage(ctx context.Context, targetID, imageID string) (SmbTargetImage, error) {
	row, err := scanSmbTargetImage(s.r.QueryRowContext(ctx, `SELECT `+smbTargetImageCols+` FROM smb_target_images WHERE smb_target_id = ? AND image_id = ?`, targetID, imageID))
	if errors.Is(err, sql.ErrNoRows) {
		return SmbTargetImage{}, ErrNotFound
	}
	if err != nil {
		return SmbTargetImage{}, fmt.Errorf("store: read smb target image: %w", err)
	}
	return row, nil
}

// UpsertSmbTargetImage inserts or updates the sync state for (SmbTargetID, ImageID).
func (s *Store) UpsertSmbTargetImage(ctx context.Context, row SmbTargetImage) error {
	_, err := s.w.ExecContext(ctx, `INSERT INTO smb_target_images (smb_target_id, image_id, tree_id, status, job_id, synced_at, error)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (smb_target_id, image_id) DO UPDATE SET
			tree_id = excluded.tree_id,
			status = excluded.status,
			job_id = excluded.job_id,
			synced_at = excluded.synced_at,
			error = excluded.error`,
		row.SmbTargetID, row.ImageID, row.TreeID, row.Status, nullStr(row.JobID), nullMS(row.SyncedAt), nullStr(row.Error))
	if err != nil {
		return fmt.Errorf("store: upsert smb target image: %w", err)
	}
	return nil
}

// DeleteSmbTargetImagesByImage deletes all sync rows for imageID and returns the removed rows.
func (s *Store) DeleteSmbTargetImagesByImage(ctx context.Context, imageID string) ([]SmbTargetImage, error) {
	var deleted []SmbTargetImage
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT `+smbTargetImageCols+` FROM smb_target_images WHERE image_id = ? ORDER BY smb_target_id`, imageID)
		if err != nil {
			return fmt.Errorf("store: select smb target images by image: %w", err)
		}
		deleted = make([]SmbTargetImage, 0)
		for rows.Next() {
			row, err := scanSmbTargetImage(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("store: scan smb target images by image: %w", err)
			}
			deleted = append(deleted, row)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("store: iterate smb target images by image: %w", err)
		}
		rows.Close()

		if _, err := tx.ExecContext(ctx, `DELETE FROM smb_target_images WHERE image_id = ?`, imageID); err != nil {
			return fmt.Errorf("store: delete smb target images by image: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return deleted, nil
}
