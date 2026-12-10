package smbtarget

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/cas"
	"github.com/michaelmadell/pxe-netdeploy/internal/events"
	"github.com/michaelmadell/pxe-netdeploy/internal/jobs"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

type testEnv struct {
	st      *store.Store
	content *cas.Store
	events  *events.Bus
	runner  *jobs.Runner
	syncer  *Syncer
	cancel  context.CancelFunc
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	data := t.TempDir()
	st, err := store.Open(ctx, data, store.Options{})
	if err != nil {
		cancel()
		t.Fatalf("store.Open: %v", err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	content, err := cas.Open(ctx, cas.Options{
		Root:    filepath.Join(data, "content"),
		Store:   st,
		Reserve: func() int64 { return 0 },
		Logger:  quiet,
	})
	if err != nil {
		st.Close()
		cancel()
		t.Fatalf("cas.Open: %v", err)
	}
	bus := events.New()
	syncer := NewSyncer(SyncerOptions{
		Store:   st,
		Content: content,
		Events:  bus,
		Logger:  quiet,
	})
	runner := jobs.New(jobs.Options{
		Store:            st,
		Events:           bus,
		Logger:           quiet,
		ProgressInterval: 10 * time.Millisecond,
		PollInterval:     50 * time.Millisecond,
	})
	runner.Register(syncer.Kind())
	if err := runner.Start(ctx); err != nil {
		st.Close()
		cancel()
		t.Fatalf("runner.Start: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		<-runner.Done()
		st.Close()
	})
	return &testEnv{
		st:      st,
		content: content,
		events:  bus,
		runner:  runner,
		syncer:  syncer,
		cancel:  cancel,
	}
}

func (e *testEnv) seedWindowsImage(t *testing.T, name string, files map[string]string) (store.Image, string) {
	t.Helper()
	ctx := context.Background()

	// Create a completed upload so we can create an image row cleanly.
	sum := sha256.Sum256([]byte(name + "-iso"))
	isoHash := hex.EncodeToString(sum[:])
	filename := name + ".iso"
	u, err := e.st.CreateUpload(ctx, store.NewUpload{
		Length:    1024,
		Filename:  &filename,
		HashState: []byte("h"),
		ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatalf("CreateUpload: %v", err)
	}
	if err := e.st.CheckpointUpload(ctx, u.ID, store.UploadCheckpoint{
		Offset:    1024,
		HashState: []byte("h"),
		SHA256:    &isoHash,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CheckpointUpload: %v", err)
	}
	im, _, err := e.st.CreateImageImport(ctx, store.NewImageImport{
		Name:     name,
		UploadID: u.ID,
	}, "image.import")
	if err != nil {
		t.Fatalf("CreateImageImport: %v", err)
	}

	stg, err := e.content.NewStaging("seed-" + im.ID)
	if err != nil {
		t.Fatalf("NewStaging: %v", err)
	}
	for p, body := range files {
		if _, _, err := stg.Add(p, strings.NewReader(body)); err != nil {
			t.Fatalf("Staging.Add(%s): %v", p, err)
		}
	}
	var treeID string
	if _, err := stg.Commit(ctx, store.TreeImage, func(ctx context.Context, id string) error {
		treeID = id
		return e.st.CompleteImageImport(ctx, im.ID, store.ImportResult{
			Kind:    "windows",
			TreeID:  id,
			Details: json.RawMessage(`{}`),
		})
	}); err != nil {
		t.Fatalf("Staging.Commit: %v", err)
	}
	im, err = e.st.Image(ctx, im.ID)
	if err != nil {
		t.Fatalf("Image: %v", err)
	}
	return im, treeID
}

func (e *testEnv) waitJob(t *testing.T, jobID string) store.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		j, err := e.st.Job(context.Background(), jobID)
		if err != nil {
			t.Fatalf("Job(%s): %v", jobID, err)
		}
		if j.Status == store.JobSucceeded || j.Status == store.JobFailed || j.Status == store.JobCancelled {
			return j
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for job %s", jobID)
	return store.Job{}
}

func TestSyncLocalTargetCopiesTreeAndWritesManifest(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	im, treeID := e.seedWindowsImage(t, "Win11-24H2", map[string]string{
		"setup.exe":           "MZ-setup-binary",
		"sources/install.wim": "MSWIM-payload-bytes",
	})
	shareDir := t.TempDir()
	target, err := e.st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:      "Local Share",
		UNCPath:   `\\127.0.0.1\netdeploy-images`,
		LocalPath: &shareDir,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	resID := target.ID + ":" + im.ID
	job, err := e.st.CreateJob(ctx, store.NewJob{
		Kind:       KindSync,
		ResourceID: &resID,
		Params:     SyncParams{SmbTargetID: target.ID, ImageID: im.ID},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	e.runner.Wake()

	finished := e.waitJob(t, job.ID)
	if finished.Status != store.JobSucceeded {
		t.Fatalf("job status = %s, want succeeded (err=%s)", finished.Status, string(finished.Error))
	}

	// Verify copied files under images/<imageId>/.
	imgDir := filepath.Join(shareDir, "images", im.ID)
	gotSetup, err := os.ReadFile(filepath.Join(imgDir, "setup.exe"))
	if err != nil || string(gotSetup) != "MZ-setup-binary" {
		t.Fatalf("setup.exe = %q, err=%v", string(gotSetup), err)
	}
	gotWim, err := os.ReadFile(filepath.Join(imgDir, "sources", "install.wim"))
	if err != nil || string(gotWim) != "MSWIM-payload-bytes" {
		t.Fatalf("sources/install.wim = %q, err=%v", string(gotWim), err)
	}

	// Verify .netdeploy-manifest.json.
	manifestBytes, err := os.ReadFile(filepath.Join(imgDir, ".netdeploy-manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	wantSetupPath := "images/" + im.ID + "/setup.exe"
	if m.ImageID != im.ID || m.TreeID != treeID || m.SetupPath != wantSetupPath {
		t.Fatalf("manifest = %+v, want {ImageID:%s TreeID:%s SetupPath:%s}", m, im.ID, treeID, wantSetupPath)
	}

	// Verify DB row is ready.
	row, err := e.st.SmbTargetImage(ctx, target.ID, im.ID)
	if err != nil {
		t.Fatalf("SmbTargetImage: %v", err)
	}
	if row.Status != "ready" || row.TreeID != treeID || row.SyncedAt == nil || row.Error != nil {
		t.Fatalf("SmbTargetImage = %+v, want status=ready treeId=%s", row, treeID)
	}

	// Re-run sync with same treeId: must be a fast no-op (does not rewrite setup.exe).
	past := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	setupFile := filepath.Join(imgDir, "setup.exe")
	if err := os.Chtimes(setupFile, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	job2, err := e.st.CreateJob(ctx, store.NewJob{
		Kind:       KindSync,
		ResourceID: &resID,
		Params:     SyncParams{SmbTargetID: target.ID, ImageID: im.ID},
	})
	if err != nil {
		t.Fatalf("CreateJob (resync): %v", err)
	}
	e.runner.Wake()

	finished2 := e.waitJob(t, job2.ID)
	if finished2.Status != store.JobSucceeded {
		t.Fatalf("resync job status = %s, want succeeded (err=%s)", finished2.Status, string(finished2.Error))
	}
	fi, err := os.Stat(setupFile)
	if err != nil {
		t.Fatalf("Stat setup.exe: %v", err)
	}
	if !fi.ModTime().Equal(past) {
		t.Fatalf("setup.exe modtime changed (%v -> %v); expected fast no-op", past, fi.ModTime())
	}
}

func TestSyncCancelledLeavesNoManifestAndMarksFailed(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	im, _ := e.seedWindowsImage(t, "Win11-Cancel", map[string]string{
		"setup.exe":           "MZ-setup-binary",
		"sources/install.wim": "MSWIM-payload-bytes",
	})
	shareDir := t.TempDir()
	target, err := e.st.CreateSmbTarget(ctx, store.SmbTarget{
		Name:      "Cancel Share",
		UNCPath:   `\\127.0.0.1\netdeploy-cancel`,
		LocalPath: &shareDir,
	})
	if err != nil {
		t.Fatalf("CreateSmbTarget: %v", err)
	}

	resID := target.ID + ":" + im.ID
	job, err := e.st.CreateJob(ctx, store.NewJob{
		Kind:       KindSync,
		ResourceID: &resID,
		Params:     SyncParams{SmbTargetID: target.ID, ImageID: im.ID},
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}

	// Cancel the job mid-sync right before the second file is copied.
	e.syncer.beforeFileCopy = func(relPath string) {
		if relPath == "sources/install.wim" {
			_, _ = e.runner.Cancel(context.Background(), job.ID)
		}
	}
	e.runner.Wake()

	finished := e.waitJob(t, job.ID)
	if finished.Status == store.JobSucceeded {
		t.Fatalf("expected cancelled/failed job, got succeeded")
	}

	// Manifest MUST NOT exist.
	manifestPath := filepath.Join(shareDir, "images", im.ID, ".netdeploy-manifest.json")
	if _, err := os.Stat(manifestPath); !os.IsNotExist(err) {
		t.Fatalf("manifest exists after cancelled sync (err=%v)", err)
	}

	// DB row MUST be failed (not ready).
	row, err := e.st.SmbTargetImage(ctx, target.ID, im.ID)
	if err != nil {
		t.Fatalf("SmbTargetImage: %v", err)
	}
	if row.Status != "failed" {
		t.Fatalf("SmbTargetImage.Status = %q, want failed", row.Status)
	}
}

func TestTestTargetProbesWriteReadDelete(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()

	// 1. Writable localPath succeeds and cleans up its probe file.
	writableDir := t.TempDir()
	res := e.syncer.TestTarget(ctx, store.SmbTarget{
		Name:      "Writable",
		LocalPath: &writableDir,
	}, nil, nil)
	if !res.OK || !res.WriteOK {
		t.Fatalf("TestTarget(writable) = %+v, want OK=true WriteOK=true", res)
	}
	entries, err := os.ReadDir(writableDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("probe file was not deleted: %v", entries)
	}

	// 2. Missing localPath fails cleanly.
	missingDir := filepath.Join(t.TempDir(), "does-not-exist")
	resMissing := e.syncer.TestTarget(ctx, store.SmbTarget{
		Name:      "Missing",
		LocalPath: &missingDir,
	}, nil, nil)
	if resMissing.OK || resMissing.WriteOK || resMissing.Message == "" {
		t.Fatalf("TestTarget(missing) = %+v, want OK=false WriteOK=false with message", resMissing)
	}

	// 3. Unwritable localPath (a regular file, not a directory) fails cleanly.
	notADir := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(notADir, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	resFile := e.syncer.TestTarget(ctx, store.SmbTarget{
		Name:      "NotADir",
		LocalPath: &notADir,
	}, nil, nil)
	if resFile.OK || resFile.WriteOK || resFile.Message == "" {
		t.Fatalf("TestTarget(file) = %+v, want OK=false WriteOK=false with message", resFile)
	}
}

func TestFindSetupPath(t *testing.T) {
	if p, ok := FindSetupPath([]store.TreeEntry{
		{Path: "sources/setup.exe"},
		{Path: "SETUP.EXE"},
	}); !ok || p != "SETUP.EXE" {
		t.Fatalf("FindSetupPath(root) = %q, %v; want SETUP.EXE, true", p, ok)
	}
	if p, ok := FindSetupPath([]store.TreeEntry{
		{Path: "sources/install.wim"},
		{Path: "Sources/Setup.exe"},
	}); !ok || p != "Sources/Setup.exe" {
		t.Fatalf("FindSetupPath(sources) = %q, %v; want Sources/Setup.exe, true", p, ok)
	}
	if p, ok := FindSetupPath([]store.TreeEntry{
		{Path: "sources/install.wim"},
	}); ok {
		t.Fatalf("FindSetupPath(missing) = %q, true; want false", p)
	}
}

func TestRemoveImage(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	shareDir := t.TempDir()
	imgDir := filepath.Join(shareDir, "images", "img-123")
	if err := os.MkdirAll(filepath.Join(imgDir, "sources"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, "setup.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	target := store.SmbTarget{Name: "Local", LocalPath: &shareDir}
	if err := e.syncer.RemoveImage(ctx, target, nil, "img-123"); err != nil {
		t.Fatalf("RemoveImage: %v", err)
	}
	if _, err := os.Stat(imgDir); !os.IsNotExist(err) {
		t.Fatalf("expected imgDir removed, err=%v", err)
	}
	// Idempotent when already absent.
	if err := e.syncer.RemoveImage(ctx, target, nil, "img-123"); err != nil {
		t.Fatalf("RemoveImage(second): %v", err)
	}
}
