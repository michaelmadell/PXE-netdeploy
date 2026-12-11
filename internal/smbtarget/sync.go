// Package smbtarget stages imported Windows ISO trees onto SMB targets
// (local filesystem path or remote SMB2/3 share) for setup.exe deployments
// (ADR 0037).
package smbtarget

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/cas"
	"github.com/michaelmadell/pxe-netdeploy/internal/events"
	"github.com/michaelmadell/pxe-netdeploy/internal/jobs"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbclient"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

// KindSync is the job kind for staging a Windows image onto an SMB target.
const KindSync = "smb.sync"

// ManifestName is written last in images/<imageId>/ once all files are copied.
const ManifestName = ".netdeploy-manifest.json"

// SyncParams are the JSON parameters for an smb.sync job.
type SyncParams struct {
	SmbTargetID string `json:"smbTargetId"`
	ImageID     string `json:"imageId"`
}

// Manifest records the completed staging state of an image on an SMB target.
type Manifest struct {
	ImageID   string `json:"imageId"`
	TreeID    string `json:"treeId"`
	SetupPath string `json:"setupPath"`
}

// TestResult reports the outcome of probing an SMB target.
type TestResult struct {
	OK           bool     `json:"ok"`
	WriteOK      bool     `json:"writeOk"`
	ClientReadOK bool     `json:"clientReadOk"`
	Message      string   `json:"message"`
	Warnings     []string `json:"warnings,omitempty"`
}

// SecretReader decrypts a share-credential secret into an SMB credential.
type SecretReader interface {
	ReadShareCredential(ctx context.Context, secretID string) (*smbclient.Credential, error)
}

// SyncerOptions configure a Syncer.
type SyncerOptions struct {
	Store   *store.Store
	Content *cas.Store
	Secrets SecretReader
	Events  *events.Bus
	Logger  *slog.Logger
}

// Syncer runs smb.sync jobs and probes/cleans SMB targets.
type Syncer struct {
	st      *store.Store
	content *cas.Store
	secrets SecretReader
	events  *events.Bus
	log     *slog.Logger
	now     func() time.Time

	// Test hook invoked before each file copy in syncImage.
	beforeFileCopy func(relPath string)
}

// NewSyncer returns a configured Syncer.
func NewSyncer(o SyncerOptions) *Syncer {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Syncer{
		st:      o.Store,
		content: o.Content,
		secrets: o.Secrets,
		events:  o.Events,
		log:     o.Logger.With("svc", "smbtarget"),
		now:     time.Now,
	}
}

// Kind returns the jobs.Kind to register with the job runner.
func (s *Syncer) Kind() jobs.Kind {
	return jobs.Kind{
		Name:    KindSync,
		Lane:    jobs.LaneImport,
		Run:     s.run,
		Abandon: s.abandon,
	}
}

// FindSetupPath locates the Windows Setup executable within a tree's entries.
// It prefers root setup.exe (case-insensitive), falling back to sources/setup.exe.
func FindSetupPath(entries []store.TreeEntry) (string, bool) {
	var fallback string
	for _, e := range entries {
		if strings.EqualFold(e.Path, "setup.exe") {
			return e.Path, true
		}
		if fallback == "" && strings.EqualFold(e.Path, "sources/setup.exe") {
			fallback = e.Path
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

// FindSetupPath delegates to the package-level FindSetupPath helper.
func (s *Syncer) FindSetupPath(entries []store.TreeEntry) (string, bool) {
	return FindSetupPath(entries)
}

func (s *Syncer) run(ctx context.Context, r *jobs.Run) error {
	var p SyncParams
	if err := r.Params(&p); err != nil || p.SmbTargetID == "" || p.ImageID == "" {
		return jobs.Fail(http.StatusBadRequest, "bad_sync_params", "Invalid SMB sync parameters", "smbTargetId and imageId are required.")
	}
	jobID := r.Job.ID
	treeID, err := s.syncImage(ctx, r, p.SmbTargetID, p.ImageID, jobID)
	if err == nil {
		s.publish(p.ImageID)
		return nil
	}

	// Always mark the target-image row failed (never ready) on any error or
	// cancellation. Never write .netdeploy-manifest.json on failure.
	errMsg := err.Error()
	if errors.Is(err, context.Canceled) {
		errMsg = "sync cancelled"
	} else if errors.Is(err, context.DeadlineExceeded) {
		errMsg = "sync timed out"
	}
	if uerr := s.st.UpsertSmbTargetImage(context.WithoutCancel(ctx), store.SmbTargetImage{
		SmbTargetID: p.SmbTargetID,
		ImageID:     p.ImageID,
		TreeID:      treeID,
		Status:      "failed",
		JobID:       &jobID,
		Error:       &errMsg,
	}); uerr != nil {
		s.log.Error("record smb sync failure", "target_id", p.SmbTargetID, "image_id", p.ImageID, "err", uerr)
	}
	s.publish(p.ImageID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Syncer) abandon(ctx context.Context, j store.Job, reason string) error {
	var p SyncParams
	if err := json.Unmarshal(j.Params, &p); err != nil || p.SmbTargetID == "" || p.ImageID == "" {
		return nil
	}
	var treeID string
	if existing, err := s.st.SmbTargetImage(ctx, p.SmbTargetID, p.ImageID); err == nil {
		treeID = existing.TreeID
	}
	msg := "sync " + reason
	jobID := j.ID
	if err := s.st.UpsertSmbTargetImage(ctx, store.SmbTargetImage{
		SmbTargetID: p.SmbTargetID,
		ImageID:     p.ImageID,
		TreeID:      treeID,
		Status:      "failed",
		JobID:       &jobID,
		Error:       &msg,
	}); err != nil {
		return err
	}
	s.publish(p.ImageID)
	return nil
}

func (s *Syncer) syncImage(ctx context.Context, r *jobs.Run, targetID, imageID, jobID string) (string, error) {
	target, err := s.st.SmbTarget(ctx, targetID)
	if err != nil {
		return "", fmt.Errorf("smbtarget: load target %s: %w", targetID, err)
	}
	img, err := s.st.Image(ctx, imageID)
	if err != nil {
		return "", fmt.Errorf("smbtarget: load image %s: %w", imageID, err)
	}
	if img.Status != store.ImageReady || img.TreeID == nil || *img.TreeID == "" {
		return "", fmt.Errorf("smbtarget: image %s is not ready", imageID)
	}
	treeID := *img.TreeID

	entries, err := s.st.TreeEntries(ctx, treeID)
	if err != nil {
		return treeID, fmt.Errorf("smbtarget: list tree %s: %w", treeID, err)
	}
	relSetup, ok := FindSetupPath(entries)
	if !ok {
		return treeID, fmt.Errorf("smbtarget: image %s does not contain setup.exe", imageID)
	}

	if err := s.st.UpsertSmbTargetImage(ctx, store.SmbTargetImage{
		SmbTargetID: targetID,
		ImageID:     imageID,
		TreeID:      treeID,
		Status:      "syncing",
		JobID:       &jobID,
	}); err != nil {
		return treeID, err
	}

	writeCred, err := s.resolveWriteCredential(ctx, target)
	if err != nil {
		return treeID, err
	}

	r.Progress(0, "Connecting to "+target.Name)
	w, err := openWriter(ctx, target, writeCred, false)
	if err != nil {
		return treeID, err
	}
	defer w.Close()

	imageDir := path.Join("images", imageID)
	manifestPath := path.Join(imageDir, ManifestName)
	wantManifest := Manifest{
		ImageID:   imageID,
		TreeID:    treeID,
		SetupPath: path.Join(imageDir, relSetup),
	}

	// Fast no-op if the existing manifest matches this tree and setupPath.
	if existing, ok := readManifest(w, manifestPath); ok && existing == wantManifest {
		now := s.now().UTC()
		if err := s.st.UpsertSmbTargetImage(ctx, store.SmbTargetImage{
			SmbTargetID: targetID,
			ImageID:     imageID,
			TreeID:      treeID,
			Status:      "ready",
			JobID:       &jobID,
			SyncedAt:    &now,
		}); err != nil {
			return treeID, err
		}
		r.Progress(100, "Already synced")
		return treeID, nil
	}

	// Hold CAS sweep while copying blobs so they cannot be removed mid-sync.
	release := s.content.HoldSweep()
	defer release()

	// Remove any stale or partial previous copy before starting.
	if err := w.RemoveAll(imageDir); err != nil {
		return treeID, fmt.Errorf("smbtarget: clean %s: %w", imageDir, err)
	}
	if err := w.MkdirAll(imageDir); err != nil {
		return treeID, fmt.Errorf("smbtarget: mkdir %s: %w", imageDir, err)
	}

	var totalBytes int64
	for _, e := range entries {
		totalBytes += e.Size
	}

	createdDirs := map[string]bool{imageDir: true}
	var copiedBytes int64
	buf := make([]byte, 256*1024)

	for _, e := range entries {
		if s.beforeFileCopy != nil {
			s.beforeFileCopy(e.Path)
		}
		if err := ctx.Err(); err != nil {
			return treeID, err
		}

		dstPath := path.Join(imageDir, e.Path)
		dstDir := path.Dir(dstPath)
		if !createdDirs[dstDir] {
			if err := w.MkdirAll(dstDir); err != nil {
				return treeID, fmt.Errorf("smbtarget: mkdir %s: %w", dstDir, err)
			}
			createdDirs[dstDir] = true
		}

		if err := s.copyBlob(ctx, w, e, dstPath, buf, func(n int64) {
			copiedBytes += n
			pct := 0
			if totalBytes > 0 {
				pct = int((copiedBytes * 99) / totalBytes)
				if pct > 99 {
					pct = 99
				}
			}
			r.Progress(pct, "Syncing "+e.Path)
		}); err != nil {
			return treeID, err
		}
	}

	if err := ctx.Err(); err != nil {
		return treeID, err
	}

	// Write .netdeploy-manifest.json LAST via temp file + rename so an
	// interrupted sync never leaves a valid manifest.
	if err := writeManifest(w, manifestPath, wantManifest); err != nil {
		return treeID, fmt.Errorf("smbtarget: write manifest: %w", err)
	}

	now := s.now().UTC()
	if err := s.st.UpsertSmbTargetImage(ctx, store.SmbTargetImage{
		SmbTargetID: targetID,
		ImageID:     imageID,
		TreeID:      treeID,
		Status:      "ready",
		JobID:       &jobID,
		SyncedAt:    &now,
	}); err != nil {
		return treeID, err
	}
	r.Progress(100, "Synced")
	return treeID, nil
}

func (s *Syncer) copyBlob(ctx context.Context, w Writer, e store.TreeEntry, dstPath string, buf []byte, onBytes func(int64)) error {
	blobPath, err := s.content.BlobPath(e.SHA256)
	if err != nil {
		return fmt.Errorf("smbtarget: blob %s: %w", e.Path, err)
	}
	src, err := os.Open(blobPath)
	if err != nil {
		return fmt.Errorf("smbtarget: open blob %s: %w", e.Path, err)
	}
	defer src.Close()

	dst, err := w.Create(dstPath)
	if err != nil {
		return fmt.Errorf("smbtarget: create %s: %w", dstPath, err)
	}

	for {
		if err := ctx.Err(); err != nil {
			_ = dst.Close()
			return err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			nw, werr := dst.Write(buf[:nr])
			if werr != nil {
				_ = dst.Close()
				return fmt.Errorf("smbtarget: write %s: %w", dstPath, werr)
			}
			if nw != nr {
				_ = dst.Close()
				return fmt.Errorf("smbtarget: short write %s", dstPath)
			}
			onBytes(int64(nw))
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			_ = dst.Close()
			return fmt.Errorf("smbtarget: read blob %s: %w", e.Path, rerr)
		}
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("smbtarget: close %s: %w", dstPath, err)
	}
	return nil
}

func (s *Syncer) resolveWriteCredential(ctx context.Context, t store.SmbTarget) (*smbclient.Credential, error) {
	if t.LocalPath != nil && *t.LocalPath != "" {
		return nil, nil
	}
	var secretID string
	if t.WriteCredentialSecretID != nil && *t.WriteCredentialSecretID != "" {
		secretID = *t.WriteCredentialSecretID
	} else if t.CredentialSecretID != nil && *t.CredentialSecretID != "" {
		secretID = *t.CredentialSecretID
	}
	if secretID == "" {
		return nil, nil
	}
	if s.secrets == nil {
		return nil, errors.New("smbtarget: secrets reader is unavailable")
	}
	cred, err := s.secrets.ReadShareCredential(ctx, secretID)
	if err != nil {
		return nil, fmt.Errorf("smbtarget: read share credential: %w", err)
	}
	return cred, nil
}

func readManifest(w Writer, p string) (Manifest, bool) {
	f, err := w.Open(p)
	if err != nil {
		return Manifest{}, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64*1024))
	if err != nil {
		return Manifest{}, false
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, false
	}
	return m, true
}

func writeManifest(w Writer, p string, m Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := p + ".tmp"
	f, err := w.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = w.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = w.Remove(tmp)
		return err
	}
	if err := w.Rename(tmp, p); err != nil {
		_ = w.Remove(tmp)
		return err
	}
	return nil
}

// TestTarget verifies server write/read/delete access (via localPath or SMB2)
// and, when UNCPath is set, probes client read access over SMB2 using readCred.
func (s *Syncer) TestTarget(ctx context.Context, t store.SmbTarget, writeCred, readCred *smbclient.Credential) TestResult {
	isLocal := t.LocalPath != nil && *t.LocalPath != ""

	w, err := openWriter(ctx, t, writeCred, true)
	if err != nil {
		return TestResult{OK: false, WriteOK: false, Message: err.Error()}
	}
	probeErr := probeWriteReadDelete(w)
	_ = w.Close()
	if probeErr != nil {
		return TestResult{OK: false, WriteOK: false, Message: probeErr.Error()}
	}

	res := TestResult{WriteOK: true}

	if t.UNCPath == "" {
		res.OK = true
		res.Message = "Write/read/delete check succeeded."
		return res
	}

	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sh, err := smbclient.Dial(readCtx, t.UNCPath, readCred)
	if err != nil {
		if isLocal {
			res.OK = true
			res.Warnings = append(res.Warnings, "Client SMB read check failed: "+err.Error())
			res.Message = "Local path write/read/delete succeeded; client SMB read check failed."
		} else {
			res.OK = false
			res.Message = "Write check succeeded, but client SMB read check failed: " + err.Error()
		}
		return res
	}
	_, rdErr := sh.ReadDir("")
	_ = sh.Close()
	if rdErr != nil {
		if isLocal {
			res.OK = true
			res.Warnings = append(res.Warnings, "Client SMB directory listing failed: "+rdErr.Error())
			res.Message = "Local path write/read/delete succeeded; client SMB listing failed."
		} else {
			res.OK = false
			res.Message = "Write check succeeded, but client SMB listing failed: " + rdErr.Error()
		}
		return res
	}

	res.ClientReadOK = true
	res.OK = true
	res.Message = "Write and client SMB read checks succeeded."
	return res
}

func probeWriteReadDelete(w Writer) error {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	name := ".netdeploy-probe-" + hex.EncodeToString(rnd[:])
	payload := []byte("netdeploy-smb-probe\n")

	f, err := w.Create(name)
	if err != nil {
		return fmt.Errorf("write probe failed: %w", err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = w.Remove(name)
		return fmt.Errorf("write probe payload failed: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = w.Remove(name)
		return fmt.Errorf("close probe file failed: %w", err)
	}

	rf, err := w.Open(name)
	if err != nil {
		_ = w.Remove(name)
		return fmt.Errorf("read probe failed: %w", err)
	}
	got, rerr := io.ReadAll(io.LimitReader(rf, 1024))
	_ = rf.Close()
	if rerr != nil {
		_ = w.Remove(name)
		return fmt.Errorf("read probe payload failed: %w", rerr)
	}
	if !bytes.Equal(got, payload) {
		_ = w.Remove(name)
		return errors.New("read probe content mismatch")
	}

	if err := w.Remove(name); err != nil {
		return fmt.Errorf("delete probe failed: %w", err)
	}
	return nil
}

// RemoveImage deletes the staged directory images/<imageId>/ from target t.
// Missing directories return nil.
func (s *Syncer) RemoveImage(ctx context.Context, t store.SmbTarget, writeCred *smbclient.Credential, imageID string) error {
	if imageID == "" {
		return errors.New("smbtarget: imageID is required")
	}
	w, err := openWriter(ctx, t, writeCred, false)
	if err != nil {
		return err
	}
	defer w.Close()
	if err := w.RemoveAll(path.Join("images", imageID)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("smbtarget: remove image %s: %w", imageID, err)
	}
	return nil
}

func (s *Syncer) publish(imageID string) {
	s.events.Publish(events.Event{Type: events.ImageUpdated, ResourceID: imageID})
}
