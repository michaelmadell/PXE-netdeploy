package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/michaelmadell/pxe-netdeploy/internal/api"
	"github.com/michaelmadell/pxe-netdeploy/internal/secrets"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbclient"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbhost"
	"github.com/michaelmadell/pxe-netdeploy/internal/smbtarget"
	"github.com/michaelmadell/pxe-netdeploy/internal/store"
)

type vaultShareCredentialReader struct {
	vault *secrets.Vault
}

func (r vaultShareCredentialReader) ReadShareCredential(ctx context.Context, secretID string) (*smbclient.Credential, error) {
	c, err := r.vault.Credential(ctx, secretID, string(api.SecretKindShareCredential))
	if err != nil {
		return nil, err
	}
	return &smbclient.Credential{Username: c.Username, Password: c.Password}, nil
}

func smbTargetNotFound(id string) api.Problem {
	return newProblem(http.StatusNotFound, "not_found", "Not found", "No SMB target "+id+".", nil)
}

func trimOptString(p *string) *string {
	if p == nil {
		return nil
	}
	v := strings.TrimSpace(*p)
	if v == "" {
		return nil
	}
	return &v
}

func (s *Server) forbiddenSmbLocalDirs() []string {
	var dirs []string
	if s.dataDir != "" {
		dirs = append(dirs, s.dataDir)
	}
	if s.content != nil && s.content.Root() != "" {
		dirs = append(dirs, s.content.Root())
	}
	return dirs
}

func cleanOptPath(p *string) *string {
	v := trimOptString(p)
	if v == nil {
		return nil
	}
	c := filepath.Clean(*v)
	return &c
}

func (s *Server) validateSmbTargetInput(ctx context.Context, b *api.SmbTargetInput) ([]fieldError, error) {
	var fields []fieldError
	name := strings.TrimSpace(b.Name)
	if !validName(name) {
		fields = append(fields, fieldError{field: "name", message: "must be 1 to 200 characters"})
	}
	if _, _, _, err := smbclient.ParseUNC(strings.TrimSpace(b.UncPath)); err != nil {
		fields = append(fields, fieldError{field: "uncPath", message: err.Error()})
	}
	if lp := trimOptString(b.LocalPath); lp != nil {
		if err := smbhost.ValidateLocalPath(*lp, s.forbiddenSmbLocalDirs()...); err != nil {
			fields = append(fields, fieldError{field: "localPath", message: strings.TrimPrefix(err.Error(), "smbhost: ")})
		}
	}
	for _, ref := range []struct {
		field string
		id    *string
	}{
		{"credentialSecretId", trimOptString(b.CredentialSecretId)},
		{"writeCredentialSecretId", trimOptString(b.WriteCredentialSecretId)},
	} {
		if ref.id == nil {
			continue
		}
		sec, err := s.store.Secret(ctx, *ref.id)
		if errors.Is(err, store.ErrNotFound) {
			fields = append(fields, fieldError{field: ref.field, message: "no such secret"})
			continue
		}
		if err != nil {
			return nil, err
		}
		if sec.Kind != string(api.SecretKindShareCredential) {
			fields = append(fields, fieldError{field: ref.field, message: "secret must have kind share-credential"})
		}
	}
	return fields, nil
}

func (s *Server) smbTargetToAPI(ctx context.Context, t store.SmbTarget) (api.SmbTarget, error) {
	rows, err := s.store.ListSmbTargetImages(ctx, t.ID)
	if err != nil {
		return api.SmbTarget{}, err
	}
	synced := make([]api.SmbSyncedImage, len(rows))
	for i, r := range rows {
		imgName := r.ImageID
		if im, err := s.store.Image(ctx, r.ImageID); err == nil {
			imgName = im.Name
		}
		synced[i] = api.SmbSyncedImage{
			ImageId:   r.ImageID,
			ImageName: imgName,
			Status:    api.SmbSyncedImageStatus(r.Status),
			JobId:     r.JobID,
			SyncedAt:  r.SyncedAt,
			Error:     r.Error,
		}
	}
	id := t.ID
	etag := versionETag(int64(t.Version))
	created := t.CreatedAt
	updated := t.UpdatedAt
	managed := t.Managed
	return api.SmbTarget{
		Id:                      &id,
		Etag:                    &etag,
		CreatedAt:               &created,
		UpdatedAt:               &updated,
		Name:                    t.Name,
		UncPath:                 t.UNCPath,
		LocalPath:               t.LocalPath,
		CredentialSecretId:      t.CredentialSecretID,
		WriteCredentialSecretId: t.WriteCredentialSecretID,
		Managed:                 &managed,
		SyncedImages:            &synced,
	}, nil
}

// ListSmbTargets implements GET /smb-targets.
func (s *Server) ListSmbTargets(ctx context.Context, _ api.ListSmbTargetsRequestObject) (api.ListSmbTargetsResponseObject, error) {
	list, err := s.store.ListSmbTargets(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]api.SmbTarget, len(list))
	for i, t := range list {
		item, err := s.smbTargetToAPI(ctx, t)
		if err != nil {
			return nil, err
		}
		items[i] = item
	}
	return api.ListSmbTargets200JSONResponse{Items: items}, nil
}

// CreateSmbTarget implements POST /smb-targets.
func (s *Server) CreateSmbTarget(ctx context.Context, req api.CreateSmbTargetRequestObject) (api.CreateSmbTargetResponseObject, error) {
	if req.Body == nil {
		return api.CreateSmbTarget400ApplicationProblemPlusJSONResponse{
			ProblemApplicationProblemPlusJSONResponse: badRequest("A JSON body is required."),
		}, nil
	}
	fields, err := s.validateSmbTargetInput(ctx, req.Body)
	if err != nil {
		return nil, err
	}
	if len(fields) > 0 {
		return api.CreateSmbTarget422ApplicationProblemPlusJSONResponse(unprocessable(fields)), nil
	}
	t, err := s.store.CreateSmbTarget(ctx, store.SmbTarget{
		Name:                    strings.TrimSpace(req.Body.Name),
		UNCPath:                 strings.TrimSpace(req.Body.UncPath),
		LocalPath:               cleanOptPath(req.Body.LocalPath),
		CredentialSecretID:      trimOptString(req.Body.CredentialSecretId),
		WriteCredentialSecretID: trimOptString(req.Body.WriteCredentialSecretId),
		Managed:                 false,
	})
	if errors.Is(err, store.ErrConflict) {
		return api.CreateSmbTarget409ApplicationProblemPlusJSONResponse(
			newProblem(http.StatusConflict, "smb_target_exists", "SMB target already exists",
				fmt.Sprintf("An SMB target named %q already exists.", strings.TrimSpace(req.Body.Name)), nil)), nil
	}
	if err != nil {
		return nil, err
	}
	out, err := s.smbTargetToAPI(ctx, t)
	if err != nil {
		return nil, err
	}
	return api.CreateSmbTarget201JSONResponse(out), nil
}

// ReplaceSmbTarget implements PUT /smb-targets/{smbTargetId}.
func (s *Server) ReplaceSmbTarget(ctx context.Context, req api.ReplaceSmbTargetRequestObject) (api.ReplaceSmbTargetResponseObject, error) {
	if req.Body == nil {
		return api.ReplaceSmbTarget400ApplicationProblemPlusJSONResponse{
			ProblemApplicationProblemPlusJSONResponse: badRequest("A JSON body is required."),
		}, nil
	}
	wantVer, ok := parseETag(req.Params.IfMatch)
	if !ok {
		return api.ReplaceSmbTarget412ApplicationProblemPlusJSONResponse(etagMismatch()), nil
	}
	cur, err := s.store.SmbTarget(ctx, req.SmbTargetId)
	if errors.Is(err, store.ErrNotFound) {
		return api.ReplaceSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	}
	if err != nil {
		return nil, err
	}
	fields, err := s.validateSmbTargetInput(ctx, req.Body)
	if err != nil {
		return nil, err
	}
	if len(fields) > 0 {
		return api.ReplaceSmbTarget422ApplicationProblemPlusJSONResponse(unprocessable(fields)), nil
	}
	t, err := s.store.UpdateSmbTarget(ctx, store.SmbTarget{
		ID:                      req.SmbTargetId,
		Name:                    strings.TrimSpace(req.Body.Name),
		UNCPath:                 strings.TrimSpace(req.Body.UncPath),
		LocalPath:               cleanOptPath(req.Body.LocalPath),
		CredentialSecretID:      trimOptString(req.Body.CredentialSecretId),
		WriteCredentialSecretID: trimOptString(req.Body.WriteCredentialSecretId),
		Managed:                 cur.Managed,
	}, int(wantVer))
	switch {
	case errors.Is(err, store.ErrNotFound):
		return api.ReplaceSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	case errors.Is(err, store.ErrPreconditionFailed):
		return api.ReplaceSmbTarget412ApplicationProblemPlusJSONResponse(etagMismatch()), nil
	case errors.Is(err, store.ErrConflict):
		return api.ReplaceSmbTarget409ApplicationProblemPlusJSONResponse(
			newProblem(http.StatusConflict, "smb_target_exists", "SMB target already exists",
				fmt.Sprintf("An SMB target named %q already exists.", strings.TrimSpace(req.Body.Name)), nil)), nil
	case err != nil:
		return nil, err
	}
	out, err := s.smbTargetToAPI(ctx, t)
	if err != nil {
		return nil, err
	}
	return api.ReplaceSmbTarget200JSONResponse(out), nil
}

// DeleteSmbTarget implements DELETE /smb-targets/{smbTargetId}.
func (s *Server) DeleteSmbTarget(ctx context.Context, req api.DeleteSmbTargetRequestObject) (api.DeleteSmbTargetResponseObject, error) {
	if _, err := s.store.SmbTarget(ctx, req.SmbTargetId); errors.Is(err, store.ErrNotFound) {
		return api.DeleteSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	} else if err != nil {
		return nil, err
	}
	profiles, err := s.store.SmbTargetProfiles(ctx, req.SmbTargetId)
	if err != nil {
		return nil, err
	}
	if len(profiles) > 0 {
		names := make([]string, len(profiles))
		for i, p := range profiles {
			names[i] = fmt.Sprintf("%q", p.Name)
		}
		return api.DeleteSmbTarget409ApplicationProblemPlusJSONResponse(
			newProblem(http.StatusConflict, "smb_target_in_use", "SMB target in use",
				fmt.Sprintf("This SMB target is used by profile(s): %s.", strings.Join(names, ", ")), nil)), nil
	}
	if err := s.store.DeleteSmbTarget(ctx, req.SmbTargetId); errors.Is(err, store.ErrNotFound) {
		return api.DeleteSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	} else if err != nil {
		return nil, err
	}
	return api.DeleteSmbTarget204Response{}, nil
}

func (s *Server) resolveSmbTargetCredentials(ctx context.Context, t store.SmbTarget) (writeCred, readCred *smbclient.Credential, err error) {
	readSecret := func(id *string) (*smbclient.Credential, error) {
		if id == nil || *id == "" {
			return nil, nil
		}
		if s.vault == nil {
			return nil, errors.New("secrets vault is unavailable")
		}
		c, err := s.vault.Credential(ctx, *id, string(api.SecretKindShareCredential))
		if err != nil {
			return nil, err
		}
		return &smbclient.Credential{Username: c.Username, Password: c.Password}, nil
	}
	readCred, err = readSecret(t.CredentialSecretID)
	if err != nil {
		return nil, nil, err
	}
	if t.LocalPath == nil || *t.LocalPath == "" {
		if t.WriteCredentialSecretID != nil && *t.WriteCredentialSecretID != "" {
			writeCred, err = readSecret(t.WriteCredentialSecretID)
			if err != nil {
				return nil, nil, err
			}
		} else {
			writeCred = readCred
		}
	}
	return writeCred, readCred, nil
}

// TestSmbTarget implements POST /smb-targets/{smbTargetId}/test.
func (s *Server) TestSmbTarget(ctx context.Context, req api.TestSmbTargetRequestObject) (api.TestSmbTargetResponseObject, error) {
	t, err := s.store.SmbTarget(ctx, req.SmbTargetId)
	if errors.Is(err, store.ErrNotFound) {
		return api.TestSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	}
	if err != nil {
		return nil, err
	}
	writeCred, readCred, err := s.resolveSmbTargetCredentials(ctx, t)
	if err != nil {
		return api.TestSmbTarget200JSONResponse{
			Ok:           false,
			WriteOk:      false,
			ClientReadOk: false,
			Message:      "Could not read share credential: " + err.Error(),
		}, nil
	}
	res := s.smbSyncer.TestTarget(ctx, t, writeCred, readCred)
	out := api.SmbTargetTestResult{
		Ok:           res.OK,
		WriteOk:      res.WriteOK,
		ClientReadOk: res.ClientReadOK,
		Message:      res.Message,
	}
	if len(res.Warnings) > 0 {
		w := res.Warnings
		out.Warnings = &w
	}
	return api.TestSmbTarget200JSONResponse(out), nil
}

// SyncSmbTarget implements POST /smb-targets/{smbTargetId}/sync.
func (s *Server) SyncSmbTarget(ctx context.Context, req api.SyncSmbTargetRequestObject) (api.SyncSmbTargetResponseObject, error) {
	t, err := s.store.SmbTarget(ctx, req.SmbTargetId)
	if errors.Is(err, store.ErrNotFound) {
		return api.SyncSmbTarget404ApplicationProblemPlusJSONResponse(smbTargetNotFound(req.SmbTargetId)), nil
	}
	if err != nil {
		return nil, err
	}

	var imageIDs []string
	if req.Body != nil && req.Body.ImageId != nil && strings.TrimSpace(*req.Body.ImageId) != "" {
		imageID := strings.TrimSpace(*req.Body.ImageId)
		im, err := s.store.Image(ctx, imageID)
		if errors.Is(err, store.ErrNotFound) {
			return api.SyncSmbTarget404ApplicationProblemPlusJSONResponse(imageNotFound(imageID)), nil
		}
		if err != nil {
			return nil, err
		}
		if im.Status != store.ImageReady || im.TreeID == nil || *im.TreeID == "" {
			return api.SyncSmbTarget422ApplicationProblemPlusJSONResponse(
				newProblem(http.StatusUnprocessableEntity, "image_not_ready", "Image is not ready",
					fmt.Sprintf("Image %q is not ready to sync.", im.Name), nil)), nil
		}
		entries, err := s.store.TreeEntries(ctx, *im.TreeID)
		if err != nil {
			return nil, err
		}
		if _, ok := smbtarget.FindSetupPath(entries); !ok {
			return api.SyncSmbTarget422ApplicationProblemPlusJSONResponse(
				newProblem(http.StatusUnprocessableEntity, "missing_setup_exe", "Image does not contain setup.exe",
					fmt.Sprintf("Image %q does not contain setup.exe or sources/setup.exe.", im.Name), nil)), nil
		}
		imageIDs = []string{im.ID}
	} else {
		profiles, err := s.store.SmbTargetProfiles(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, p := range profiles {
			if p.InstallImageID == "" || seen[p.InstallImageID] {
				continue
			}
			im, err := s.store.Image(ctx, p.InstallImageID)
			if err != nil || im.Status != store.ImageReady || im.TreeID == nil || *im.TreeID == "" {
				continue
			}
			seen[im.ID] = true
			imageIDs = append(imageIDs, im.ID)
		}
	}

	jobIDs := make([]string, 0, len(imageIDs))
	for _, imageID := range imageIDs {
		jobID, err := s.enqueueSmbSync(ctx, t.ID, imageID)
		if err != nil {
			return nil, err
		}
		if jobID != "" {
			jobIDs = append(jobIDs, jobID)
		}
	}
	if len(jobIDs) > 0 && s.jobs != nil {
		s.jobs.Wake()
	}
	return api.SyncSmbTarget202JSONResponse{JobIds: jobIDs}, nil
}

func (s *Server) enqueueSmbSync(ctx context.Context, targetID, imageID string) (string, error) {
	resID := targetID + ":" + imageID
	job, err := s.store.CreateJob(ctx, store.NewJob{
		Kind:       smbtarget.KindSync,
		ResourceID: &resID,
		Params:     smbtarget.SyncParams{SmbTargetID: targetID, ImageID: imageID},
	})
	if errors.Is(err, store.ErrResourceBusy) {
		active, _, lerr := s.store.ListJobs(ctx, store.JobFilter{Kind: smbtarget.KindSync, ResourceID: resID, Limit: 5})
		if lerr != nil {
			return "", lerr
		}
		for _, j := range active {
			if !j.Finished() {
				return j.ID, nil
			}
		}
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var treeID string
	if im, err := s.store.Image(ctx, imageID); err == nil && im.TreeID != nil {
		treeID = *im.TreeID
	}
	if err := s.store.UpsertSmbTargetImage(ctx, store.SmbTargetImage{
		SmbTargetID: targetID,
		ImageID:     imageID,
		TreeID:      treeID,
		Status:      "pending",
		JobID:       &job.ID,
	}); err != nil {
		slog.Warn("record pending smb sync state", "target_id", targetID, "image_id", imageID, "err", err)
	}
	s.jobEvent(job)
	return job.ID, nil
}

// AutoCreateSmbTarget implements POST /smb-targets/auto-create.
func (s *Server) AutoCreateSmbTarget(ctx context.Context, req api.AutoCreateSmbTargetRequestObject) (api.AutoCreateSmbTargetResponseObject, error) {
	b := req.Body
	if b == nil {
		return api.AutoCreateSmbTarget400ApplicationProblemPlusJSONResponse{
			ProblemApplicationProblemPlusJSONResponse: badRequest("A JSON body is required."),
		}, nil
	}
	name := strings.TrimSpace(b.Name)
	var fields []fieldError
	if !validName(name) {
		fields = append(fields, fieldError{field: "name", message: "must be 1 to 200 characters"})
	}
	if strings.TrimSpace(b.ShareName) == "" {
		fields = append(fields, fieldError{field: "shareName", message: "is required"})
	}
	if strings.TrimSpace(b.Username) == "" {
		fields = append(fields, fieldError{field: "username", message: "is required"})
	}
	if b.Password == "" {
		fields = append(fields, fieldError{field: "password", message: "is required"})
	}
	if len(fields) > 0 {
		return api.AutoCreateSmbTarget422ApplicationProblemPlusJSONResponse(unprocessable(fields)), nil
	}

	if s.vault == nil {
		return nil, errors.New("secrets vault is unavailable")
	}

	// Check for duplicate target name before modifying OS state.
	existing, err := s.store.ListSmbTargets(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range existing {
		if t.Name == name {
			return api.AutoCreateSmbTarget409ApplicationProblemPlusJSONResponse(
				newProblem(http.StatusConflict, "smb_target_exists", "SMB target already exists",
					fmt.Sprintf("An SMB target named %q already exists.", name), nil)), nil
		}
	}

	probe := s.smbProbe
	if probe == nil {
		probe = smbhost.Probe
	}
	caps := probe(s.dataDir)

	localPath := ""
	if lp := trimOptString(b.LocalPath); lp != nil {
		localPath = *lp
	} else {
		localPath = caps.DefaultSharePath
	}
	if localPath != "" {
		if err := smbhost.ValidateLocalPath(localPath, s.forbiddenSmbLocalDirs()...); err != nil {
			return api.AutoCreateSmbTarget422ApplicationProblemPlusJSONResponse(
				unprocessable([]fieldError{{field: "localPath", message: strings.TrimPrefix(err.Error(), "smbhost: ")}})), nil
		}
	}
	hostAddr := ""
	if ha := trimOptString(b.HostAddress); ha != nil {
		hostAddr = *ha
	} else if len(caps.HostAddresses) > 0 {
		hostAddr = caps.HostAddresses[0].Address
	}
	setPrivate := b.SetInterfacePrivate != nil && *b.SetInterfacePrivate

	autoCreate := s.smbAutoCreate
	if autoCreate == nil {
		autoCreate = smbhost.AutoCreate
	}
	res, err := autoCreate(ctx, smbhost.CreateRequest{
		DataDir:             s.dataDir,
		ShareName:           strings.TrimSpace(b.ShareName),
		LocalPath:           localPath,
		HostAddress:         hostAddr,
		Username:            strings.TrimSpace(b.Username),
		Password:            b.Password,
		SetInterfacePrivate: setPrivate,
	})
	if errors.Is(err, smbhost.ErrUnsupportedHost) {
		return api.AutoCreateSmbTarget422ApplicationProblemPlusJSONResponse(
			newProblem(http.StatusUnprocessableEntity, "unsupported_host", "Unsupported host", err.Error(), nil)), nil
	}
	if err != nil {
		return api.AutoCreateSmbTarget422ApplicationProblemPlusJSONResponse(
			newProblem(http.StatusUnprocessableEntity, "auto_create_failed", "Failed to create SMB share", err.Error(), nil)), nil
	}

	username := strings.TrimSpace(b.Username)
	plain := secrets.Credential{Username: username, Password: b.Password}.Encode()
	sec, err := s.vault.Create(ctx, name+" credentials", "Auto-created SMB share credential", string(api.SecretKindShareCredential), plain, &username)
	if err != nil {
		return nil, err
	}

	lp := res.LocalPath
	secID := sec.ID
	target, err := s.store.CreateSmbTarget(ctx, store.SmbTarget{
		Name:               name,
		UNCPath:            res.UNCPath,
		LocalPath:          &lp,
		CredentialSecretID: &secID,
		Managed:            true,
	})
	if err != nil {
		if derr := s.store.DeleteSecret(ctx, sec.ID); derr != nil {
			slog.Warn("cleanup orphaned smb secret", "secret_id", sec.ID, "err", derr)
		}
		if errors.Is(err, store.ErrConflict) {
			return api.AutoCreateSmbTarget409ApplicationProblemPlusJSONResponse(
				newProblem(http.StatusConflict, "smb_target_exists", "SMB target already exists",
					fmt.Sprintf("An SMB target named %q already exists.", name), nil)), nil
		}
		return nil, err
	}
	apiTarget, err := s.smbTargetToAPI(ctx, target)
	if err != nil {
		return nil, err
	}
	warnings := res.Warnings
	if warnings == nil {
		warnings = []string{}
	}
	return api.AutoCreateSmbTarget201JSONResponse{
		Target:   apiTarget,
		Warnings: warnings,
	}, nil
}

// cleanupSmbTargetImages removes staged image directories best-effort for every
// SMB target that had imageID synced. Failures are logged and never fail the caller.
func (s *Server) cleanupSmbTargetImages(ctx context.Context, imageID string, targetIDs []string) {
	if s.smbSyncer == nil || len(targetIDs) == 0 {
		return
	}
	bgCtx := context.WithoutCancel(ctx)
	for _, tid := range targetIDs {
		t, err := s.store.SmbTarget(bgCtx, tid)
		if err != nil {
			continue
		}
		writeCred, _, err := s.resolveSmbTargetCredentials(bgCtx, t)
		if err != nil {
			slog.Warn("resolve smb credentials for image cleanup", "target_id", tid, "image_id", imageID, "err", err)
			continue
		}
		rmCtx, cancel := context.WithTimeout(bgCtx, 10*time.Second)
		err = s.smbSyncer.RemoveImage(rmCtx, t, writeCred, imageID)
		cancel()
		if err != nil {
			slog.Warn("remove synced image from smb target", "target_id", tid, "target_name", t.Name, "image_id", imageID, "err", err)
		}
	}
}
