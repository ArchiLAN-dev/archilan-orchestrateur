package service

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	yaml "gopkg.in/yaml.v2"

	"archilan.fr/orchestrateur/internal/db"
	"archilan.fr/orchestrateur/internal/docker"
	"archilan.fr/orchestrateur/internal/storage"
	"archilan.fr/orchestrateur/internal/templateparser"
	"archilan.fr/orchestrateur/internal/webhook"
)

var (
	ErrAlreadyInProgress       = errors.New("session already in progress")
	ErrSessionNotReady         = errors.New("session not ready")
	ErrInvalidMode             = errors.New("invalid release/collect mode")
	ErrInvalidGenerationOption = errors.New("invalid generation option")
)

// GenerateRequest carries the parameters for a multiworld generation.
type GenerateRequest struct {
	SessionID     string
	AdminPassword string
	Seed          string // optional
	// Optional generation options (Archipelago generator section). Nil/empty = use the
	// generator's host.yaml default. Validated by validateGenerationOptions; see epic 27.
	PlandoOptions []string // subset of: bosses, items, texts, connections
	Race          *bool    // encrypted race roms + race mode
	Spoiler       *int     // 0..3
	// ProgressionCap: k of the cap on hosted progression (story 56.6), nil = off, 1 < k <= 10.
	ProgressionCap *float64
	// RequiredFileIDs: staged files this generation consumes (story 44.2).
	RequiredFileIDs []string
}

var validPlandoOptions = map[string]bool{
	"bosses": true, "items": true, "texts": true, "connections": true,
}

// validateGenerationOptions reports whether the optional generation options are well-formed.
// Nil/empty fields are valid (the generator default applies).
func validateGenerationOptions(req GenerateRequest) bool {
	for _, p := range req.PlandoOptions {
		if !validPlandoOptions[p] {
			return false
		}
	}
	if req.ProgressionCap != nil && (*req.ProgressionCap <= 1 || *req.ProgressionCap > 10) {
		return false
	}
	return req.Spoiler == nil || (*req.Spoiler >= 0 && *req.Spoiler <= 3)
}

// LaunchRequest carries the parameters for launching a session.
type LaunchRequest struct {
	SessionID      string
	ServerPassword string
	AdminPassword  string
	// Optional AP server_options overrides for this session. Empty string / nil pointer
	// means "use the launch-script default". Validated by validateServerOptions; see epic 27.
	ReleaseMode         string // disabled|enabled|goal|auto|auto-enabled
	CollectMode         string // disabled|enabled|goal|auto|auto-enabled
	RemainingMode       string // enabled|disabled|goal
	CountdownMode       string // enabled|disabled|auto
	DisableItemCheat    *bool
	HintCost            *int // 0..100
	LocationCheckPoints *int // >= 0
	AutoShutdown        *int // >= 0 (seconds; 0 = never)
	Compatibility       *int // 0|1|2

	// SlotNames is the multiworld roster, ordered by Archipelago slot number, forwarded to the
	// bridge as SLOT_NAMES (story 16.18). Our own generated seeds carry an injected observer
	// slot the bridge attaches to by name; a seed generated elsewhere has none, so the bridge
	// has to be told which slot to attach to instead of assuming one is waiting for it.
	SlotNames []SlotName
}

// SlotName names one slot of the multiworld for the bridge.
type SlotName struct {
	Name string `json:"name"`
	Game string `json:"game"`
}

// serverOptionsJSON is the persisted form of a session's AP server_options. It is stored at
// launch and replayed verbatim on relaunch-from-save, so a resumed session keeps the exact
// config it was launched with - crucially auto_shutdown, without which an idle resumed session
// would never stop again (and previously every other option reverted to its default on resume).
type serverOptionsJSON struct {
	ReleaseMode         string `json:"releaseMode,omitempty"`
	CollectMode         string `json:"collectMode,omitempty"`
	RemainingMode       string `json:"remainingMode,omitempty"`
	CountdownMode       string `json:"countdownMode,omitempty"`
	DisableItemCheat    *bool  `json:"disableItemCheat,omitempty"`
	HintCost            *int   `json:"hintCost,omitempty"`
	LocationCheckPoints *int   `json:"locationCheckPoints,omitempty"`
	AutoShutdown        *int   `json:"autoShutdown,omitempty"`
	Compatibility       *int   `json:"compatibility,omitempty"`
	// SlotNames is stored with the options because the bridge needs it on every launch of a seed
	// generated elsewhere, not only the first: without it, a relaunch asks for a "Bridge" slot
	// the seed does not have and nothing is tracked any more (story 16.20).
	SlotNames []SlotName `json:"slotNames,omitempty"`
}

// marshalServerOptions serializes the optional AP server_options of a launch request for storage.
func marshalServerOptions(req LaunchRequest) (string, error) {
	b, err := json.Marshal(serverOptionsJSON{
		ReleaseMode:         req.ReleaseMode,
		CollectMode:         req.CollectMode,
		RemainingMode:       req.RemainingMode,
		CountdownMode:       req.CountdownMode,
		DisableItemCheat:    req.DisableItemCheat,
		HintCost:            req.HintCost,
		LocationCheckPoints: req.LocationCheckPoints,
		AutoShutdown:        req.AutoShutdown,
		Compatibility:       req.Compatibility,
		SlotNames:           req.SlotNames,
	})
	return string(b), err
}

// applyServerOptions deserializes a stored server_options blob onto a launch request, so a
// relaunch replays the original config instead of falling back to launch-script defaults.
func applyServerOptions(req *LaunchRequest, blob string) error {
	var o serverOptionsJSON
	if err := json.Unmarshal([]byte(blob), &o); err != nil {
		return err
	}
	req.ReleaseMode = o.ReleaseMode
	req.CollectMode = o.CollectMode
	req.RemainingMode = o.RemainingMode
	req.CountdownMode = o.CountdownMode
	req.DisableItemCheat = o.DisableItemCheat
	req.HintCost = o.HintCost
	req.LocationCheckPoints = o.LocationCheckPoints
	req.AutoShutdown = o.AutoShutdown
	req.Compatibility = o.Compatibility
	req.SlotNames = o.SlotNames
	return nil
}

// validAPMode reports whether a release/collect mode value is accepted. The empty
// string is allowed and means "don't pass the flag - let the AP launch script default".
func validAPMode(mode string) bool {
	switch mode {
	case "", "disabled", "enabled", "goal", "auto", "auto-enabled":
		return true
	default:
		return false
	}
}

func validRemainingMode(mode string) bool {
	switch mode {
	case "", "enabled", "disabled", "goal":
		return true
	default:
		return false
	}
}

func validCountdownMode(mode string) bool {
	switch mode {
	case "", "enabled", "disabled", "auto":
		return true
	default:
		return false
	}
}

func intInRange(v *int, min, max int) bool {
	return v == nil || (*v >= min && *v <= max)
}

// validateServerOptions reports whether all optional server_options on the request are
// well-formed. Nil/empty fields are always valid (the launch-script default applies).
func validateServerOptions(req LaunchRequest) bool {
	return validAPMode(req.ReleaseMode) &&
		validAPMode(req.CollectMode) &&
		validRemainingMode(req.RemainingMode) &&
		validCountdownMode(req.CountdownMode) &&
		intInRange(req.HintCost, 0, 100) &&
		intInRange(req.LocationCheckPoints, 0, 1<<31-1) &&
		intInRange(req.AutoShutdown, 0, 1<<31-1) &&
		intInRange(req.Compatibility, 0, 2)
}

// Generate starts an async multiworld generation for the given session.
// Returns ErrStorageNotConfigured if Minio is not configured.
// Returns ErrAlreadyInProgress if the session is already generating or launching.
func (s *Service) Generate(ctx context.Context, req GenerateRequest) error {
	if s.storage == nil {
		return ErrStorageNotConfigured
	}
	if !validateGenerationOptions(req) {
		return ErrInvalidGenerationOption
	}
	if len(req.RequiredFileIDs) > MaxRequiredFilesPerGeneration {
		return ErrTooManyRequiredFiles
	}
	if !s.requiredFiles.has(req.RequiredFileIDs, time.Now()) {
		return ErrRequiredFileExpired
	}

	existing, err := s.db.GetSession(req.SessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if existing != nil {
		switch existing.Status {
		case "generating", "launching", "running":
			return ErrAlreadyInProgress
		}
	}

	tarBuf, _, err := s.buildDataTar(ctx, req.SessionID, false)
	if err != nil {
		return fmt.Errorf("build data tar: %w", err)
	}

	// Consumed here, once nothing else can refuse the generation: one use, then gone with its container.
	requiredFiles, done, err := s.takeRequiredFiles(req.RequiredFileIDs)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	if existing == nil {
		if err := s.db.InsertSession(&db.Session{
			SessionID: req.SessionID,
			Status:    "pending",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			done()
			return fmt.Errorf("insert session: %w", err)
		}
	} else {
		if err := s.db.UpdateSessionStatus(req.SessionID, "pending", nil); err != nil {
			done()
			return fmt.Errorf("reset session status: %w", err)
		}
	}

	go func() {
		defer done()
		s.runGeneration(req, tarBuf, requiredFiles)
	}()
	return nil
}

func (s *Service) runGeneration(req GenerateRequest, tarData *bytes.Buffer, requiredFiles []RequiredFile) {
	sessionID := req.SessionID
	ctx := context.Background()
	deadline := time.Now().UTC().Add(s.cfg.GenerationTimeout)

	if err := s.db.UpdateSessionGenerating(sessionID, "", deadline); err != nil {
		s.log.Error("runGeneration: UpdateSessionGenerating failed", "session_id", sessionID, "err", err)
	}

	outputFile, jobID, err := s.docker.GenerateMultiworld(ctx, sessionID, req.Seed, docker.GenerateOptions{
		PlandoOptions: req.PlandoOptions,
		Race:          req.Race,
		Spoiler:       req.Spoiler,
		RequiredFiles: dockerRequiredFiles(requiredFiles),
		// Story 56.6: the image's opt-in cap on the progression a giant world hosts.
		ProgressionCap: req.ProgressionCap,
	}, tarData)
	// Store jobID now that we have it (container may already be removed, but useful for audit)
	if jobID != "" {
		_ = s.db.UpdateSessionGenerating(sessionID, jobID, deadline)
	}

	if err != nil {
		s.log.Error("runGeneration: GenerateMultiworld failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateSessionCrashed(sessionID)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "session.crashed",
			SessionID: sessionID,
			Error:     err.Error(),
		})
		return
	}

	if err := s.db.UpdateSessionGenerated(sessionID, outputFile); err != nil {
		s.log.Error("runGeneration: UpdateSessionGenerated failed", "session_id", sessionID, "err", err)
	}

	// Persist the WHOLE generated output (multidata, per-player patches, spoiler) to
	// durable storage (MinIO) as a single zip, so it can be reused per player via
	// launch-from-file and downloaded by admins. A copy/zip/upload failure is fatal to
	// the run: we must not advertise a session as generated without a retrievable artifact.
	const outputArchiveName = "archive.zip"
	outputKey := sessionID + "/output/" + outputArchiveName
	dirTar, err := s.docker.CopyOutputDirFromVolume(ctx, sessionID)
	if err != nil {
		s.log.Error("runGeneration: CopyOutputDirFromVolume failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateSessionCrashed(sessionID)
		s.webhook.Send(ctx, webhook.Payload{Event: "session.crashed", SessionID: sessionID, Error: err.Error()})
		return
	}
	zipData, err := buildOutputArtifact(dirTar)
	if err != nil {
		s.log.Error("runGeneration: buildOutputArtifact failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateSessionCrashed(sessionID)
		s.webhook.Send(ctx, webhook.Payload{Event: "session.crashed", SessionID: sessionID, Error: err.Error()})
		return
	}
	if err := s.storage.UploadSessionOutput(ctx, sessionID, outputArchiveName, zipData); err != nil {
		s.log.Error("runGeneration: UploadSessionOutput failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateSessionCrashed(sessionID)
		s.webhook.Send(ctx, webhook.Payload{Event: "session.crashed", SessionID: sessionID, Error: err.Error()})
		return
	}

	s.webhook.Send(ctx, webhook.Payload{
		Event:     "session.generated",
		SessionID: sessionID,
		OutputKey: outputKey,
	})
	s.log.Info("generation complete", "session_id", sessionID, "output_file", outputFile, "output_key", outputKey)
}

// isZipArtifact reports whether a launch artifact is a zip (new full-output archive)
// rather than a single legacy multidata file.
func isZipArtifact(filename string, data []byte) bool {
	if strings.HasSuffix(strings.ToLower(filename), ".zip") {
		return true
	}
	return len(data) >= 4 && data[0] == 'P' && data[1] == 'K' && data[2] == 0x03 && data[3] == 0x04
}

// buildOutputArtifact turns the captured /data/output tar into the stored artifact zip.
// If generation already produced a single bundle zip (AP_*.zip), that zip is itself the
// flat archive of the real files (multidata, patches, spoiler), so it is stored as-is -
// avoiding a confusing zip-in-zip. Otherwise the loose output files are packed flat.
func buildOutputArtifact(tarData []byte) ([]byte, error) {
	tr := tar.NewReader(bytes.NewReader(tarData))
	var single []byte
	count := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		count++
		if count == 1 && strings.HasSuffix(strings.ToLower(hdr.Name), ".zip") {
			b, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			single = b
		}
	}
	if count == 1 && single != nil {
		return single, nil
	}
	return tarToZip(tarData)
}

// tarToZip converts a Docker archive tar of /data/output into a flat zip (the
// "output/" prefix is stripped; directory entries are skipped).
func tarToZip(tarData []byte) ([]byte, error) {
	tr := tar.NewReader(bytes.NewReader(tarData))
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		name := strings.TrimPrefix(hdr.Name, "output/")
		name = strings.TrimPrefix(name, "/")
		if name == "" {
			continue
		}
		w, err := zw.Create(name)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(w, tr); err != nil { //nolint:gosec // bounded by generation output
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// zipToOutputTar converts a flat zip back into a tar that restores its files under
// /data/output when uploaded to the session volume.
func zipToOutputTar(zipData []byte) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "output/", Mode: 0755}); err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		// A save is the server's own file, never part of an output. The bridge and the AP server
		// read whatever *.apsave sits in this directory, and an imported archive comes from a member.
		if strings.HasSuffix(strings.ToLower(f.Name), ".apsave") {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			return nil, err
		}
		if err := tw.WriteHeader(&tar.Header{Name: "output/" + path.Base(f.Name), Mode: 0644, Size: int64(len(data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Launch starts an async session launch. The session must be in the "generated" state.
func (s *Service) Launch(ctx context.Context, req LaunchRequest) error {
	sess, err := s.db.GetSession(req.SessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return ErrNotFound
	}
	if sess.Status != "generated" {
		return ErrSessionNotReady
	}
	if !validateServerOptions(req) {
		return ErrInvalidMode
	}

	// Persist the options so a later relaunch-from-save replays the exact same config.
	if blob, err := marshalServerOptions(req); err != nil {
		return fmt.Errorf("marshal server options: %w", err)
	} else if err := s.db.SaveSessionServerOptions(req.SessionID, blob); err != nil {
		return fmt.Errorf("save server options: %w", err)
	}

	// Story 17.27: a relaunch gets back the port its session reserved on pause or crash.
	bridgePort, err := s.acquirePort(req.SessionID, time.Now().UTC())
	if err != nil {
		return err
	}
	apPort := bridgePort + s.cfg.APServerPortOffset

	deadline := time.Now().UTC().Add(s.cfg.LaunchTimeout)
	if err := s.db.UpdateSessionLaunching(req.SessionID, bridgePort, apPort, req.ServerPassword, req.AdminPassword, deadline); err != nil {
		s.pool.Release(bridgePort)
		return fmt.Errorf("update session launching: %w", err)
	}

	go s.startSession(req, bridgePort, apPort)
	return nil
}

// toDockerSlotNames converts the service-level roster to the docker layer's shape.
func toDockerSlotNames(slots []SlotName) []docker.SlotName {
	out := make([]docker.SlotName, 0, len(slots))
	for _, slot := range slots {
		out = append(out, docker.SlotName{Name: slot.Name, Game: slot.Game})
	}
	return out
}

func (s *Service) startSession(req LaunchRequest, bridgePort, apPort int) {
	ctx := context.Background()
	sessionID := req.SessionID
	serverPassword := req.ServerPassword
	adminPassword := req.AdminPassword

	crash := func(errMsg string) {
		s.log.Error("startSession crashed", "session_id", sessionID, "err", errMsg)
		// Guarded release: the sweeper may have already crashed this launch on deadline and the
		// port may have been re-Acquired by another session. Only release if we still own it.
		s.pool.ReleaseFor(bridgePort, sessionID)
		_ = s.db.UpdateSessionCrashed(sessionID)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "session.crashed",
			SessionID: sessionID,
			Error:     errMsg,
		})
	}

	// 1. Create AP server container
	apContainerID, err := s.docker.CreateAPServer(ctx, docker.APServerCreateConfig{
		SessionID:           sessionID,
		APPort:              apPort,
		ServerPassword:      serverPassword,
		AdminPassword:       adminPassword,
		APImage:             s.cfg.APImage,
		BridgeNetwork:       s.cfg.BridgeNetwork,
		ProxyNetwork:        s.cfg.ProxyNetwork,
		PublishHostPort:     s.cfg.PublishAPPort,
		ReleaseMode:         req.ReleaseMode,
		CollectMode:         req.CollectMode,
		RemainingMode:       req.RemainingMode,
		CountdownMode:       req.CountdownMode,
		DisableItemCheat:    req.DisableItemCheat,
		HintCost:            req.HintCost,
		LocationCheckPoints: req.LocationCheckPoints,
		AutoShutdown:        req.AutoShutdown,
		Compatibility:       req.Compatibility,
	})
	if err != nil {
		crash(fmt.Sprintf("create ap server: %s", err))
		return
	}

	// 2. Start AP server container
	if err := s.docker.Start(ctx, apContainerID, sessionID, apPort); err != nil {
		_ = s.docker.Remove(ctx, apContainerID)
		crash(fmt.Sprintf("start ap server: %s", err))
		return
	}

	// 3. Wait for the AP server to listen. From inside its container: the orchestrateur is on none
	// of the session networks.
	if !s.docker.WaitForPort(ctx, apContainerID, 38281, 60*time.Second) {
		_ = s.docker.Stop(ctx, apContainerID)
		_ = s.docker.Remove(ctx, apContainerID)
		crash("ap server port not reachable within 60s")
		return
	}

	// 4. Create Bridge container (volume already has data from generation step)
	bridgeContainerID, err := s.docker.Create(ctx, docker.CreateConfig{
		SessionID:        sessionID,
		Port:             bridgePort,
		BridgeToken:      s.cfg.BridgeToken,
		ServerPassword:   serverPassword,
		AdminPassword:    adminPassword,
		CentralAPIURL:    s.cfg.CentralAPIURL,
		CentralAPISecret: s.cfg.CentralAPISecret,
		SlotNames:        toDockerSlotNames(req.SlotNames),
	})
	if err != nil {
		_ = s.docker.Stop(ctx, apContainerID)
		_ = s.docker.Remove(ctx, apContainerID)
		crash(fmt.Sprintf("create bridge container: %s", err))
		return
	}

	// 5. Start Bridge container
	if err := s.docker.Start(ctx, bridgeContainerID, sessionID, bridgePort); err != nil {
		_ = s.docker.Remove(ctx, bridgeContainerID)
		_ = s.docker.Stop(ctx, apContainerID)
		_ = s.docker.Remove(ctx, apContainerID)
		crash(fmt.Sprintf("start bridge container: %s", err))
		return
	}

	// 6. Update session to running
	if err := s.db.UpdateSessionRunning(sessionID, bridgeContainerID, apContainerID); err != nil {
		s.log.Error("startSession: UpdateSessionRunning failed", "session_id", sessionID, "err", err)
	}

	// 7. Fire session.ready webhook
	s.webhook.Send(ctx, webhook.Payload{
		Event:      "session.ready",
		SessionID:  sessionID,
		Port:       apPort,
		BridgePort: bridgePort,
	})
	s.log.Info("session running", "session_id", sessionID, "bridge_port", bridgePort, "ap_port", apPort)
}

// LaunchFromFile injects a pre-built .archipelago file into the session volume and launches.
func (s *Service) LaunchFromFile(ctx context.Context, req LaunchRequest, fileData []byte, filename string) error {
	// Ensure session record exists
	existing, err := s.db.GetSession(req.SessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if existing != nil {
		switch existing.Status {
		case "generating", "launching", "running":
			return ErrAlreadyInProgress
		}
	}
	now := time.Now().UTC()
	if existing == nil {
		if err := s.db.InsertSession(&db.Session{
			SessionID: req.SessionID,
			Status:    "pending",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			return fmt.Errorf("insert session: %w", err)
		}
	}

	// A relaunch of a session whose volume was removed (story 17.37) gets its save back below: staging creates
	// the volume, so look first.
	volumeMissing := false
	if existing != nil && s.volumes != nil {
		exists, err := s.volumes.VolumeExists(ctx, req.SessionID)
		if err != nil {
			return fmt.Errorf("check volume: %w", err)
		}
		volumeMissing = !exists
	}

	// Stage the session's yamls + worlds from MinIO into the volume so downstream
	// tooling that rebuilds the world (reachability) finds /data/yamls and /data/worlds.
	// The provided file is the pre-generated multidata - no generation is run here.
	if s.storage != nil {
		// Story 9.56: the archive's own roster says whether it was generated with the observer slot, and is
		// the roster the bridge attaches by when the API sent none.
		withObserver := false
		if roster, err := s.archiveRoster(ctx, fileData, filename); err != nil {
			s.log.Warn("launch from file: could not read the archive roster", "session_id", req.SessionID, "err", err)
		} else {
			withObserver = hasObserverSlot(roster)
			if len(req.SlotNames) == 0 {
				req.SlotNames = roster
			}
		}
		tarBuf, n, err := s.buildDataTar(ctx, req.SessionID, withObserver)
		if err != nil {
			return fmt.Errorf("build data tar: %w", err)
		}
		if n > 0 {
			if err := s.docker.PutDataToVolume(ctx, req.SessionID, tarBuf); err != nil {
				return fmt.Errorf("stage data to volume: %w", err)
			}
		}
	}

	// Restore the generated output into /data/output. New runs ship the whole output
	// directory as a zip (multidata + patches + spoiler); legacy runs shipped a single
	// multidata file.
	if isZipArtifact(filename, fileData) {
		outTar, err := zipToOutputTar(fileData)
		if err != nil {
			return fmt.Errorf("unzip output: %w", err)
		}
		if err := s.docker.PutDataToVolume(ctx, req.SessionID, bytes.NewReader(outTar)); err != nil {
			return fmt.Errorf("restore output to volume: %w", err)
		}
	} else if strings.HasSuffix(strings.ToLower(filename), ".apsave") {
		return fmt.Errorf("refusing a save as launch artifact: %s", filename)
	} else if err := s.docker.InjectFileToVolume(ctx, req.SessionID, filename, fileData); err != nil {
		return fmt.Errorf("inject file to volume: %w", err)
	}
	if volumeMissing && s.saves != nil {
		if err := s.restoreSave(ctx, req.SessionID, fileData); err != nil {
			return err
		}
	}

	if err := s.db.UpdateSessionGenerated(req.SessionID, filename); err != nil {
		return fmt.Errorf("update session generated: %w", err)
	}

	return s.Launch(ctx, req)
}

// removeSessionContainers force-removes a session's bridge and AP server containers while
// keeping the data volume, so the session stays resumable from its .apsave. Best-effort:
// failures are logged, never propagated, so cleanup cannot block a stop/idle transition.
// Crashed sessions are intentionally NOT cleaned up here - their containers are kept for
// log inspection until an explicit DeleteSession.
func (s *Service) removeSessionContainers(ctx context.Context, sess *db.Session) {
	if sess.BridgeContainerID != nil {
		if err := s.docker.Remove(ctx, *sess.BridgeContainerID); err != nil {
			s.log.Warn("cleanup: remove bridge container failed", "session_id", sess.SessionID, "err", err)
		}
	}
	if err := s.docker.RemoveAPServer(ctx, sess.SessionID); err != nil {
		s.log.Warn("cleanup: remove AP server failed", "session_id", sess.SessionID, "err", err)
	}
}

// StopSession stops both containers, removes them (the volume is kept so the session stays
// resumable from its save), gives the port up, and marks the session as stopped. A manual stop
// expresses the intent to end the game: its port is not reserved (story 17.27).
func (s *Service) StopSession(ctx context.Context, sessionID string) error {
	return s.stopSession(ctx, sessionID, false)
}

// stopSession is StopSession; keepReservation leaves a port reservation in place, for the cleanup
// RestartSession runs on a crashed session that kept its port for this very restart.
func (s *Service) stopSession(ctx context.Context, sessionID string, keepReservation bool) error {
	sess, err := s.db.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return ErrNotFound
	}
	// Until the record says stopped: stopping both containers takes several seconds.
	defer s.beginStop(sessionID)()

	if sess.BridgeContainerID != nil {
		_ = s.docker.Stop(ctx, *sess.BridgeContainerID)
	}
	if sess.APContainerID != nil {
		_ = s.docker.Stop(ctx, *sess.APContainerID)
	}
	// Remove the now-stopped containers (keep the volume so the session stays resumable), and copy the save to
	// storage: the volume goes once unused past the retention, the save stays (story 17.37).
	s.removeSessionContainers(ctx, sess)
	s.archiveSaveBestEffort(ctx, sessionID)
	if sess.BridgePort != nil {
		// Owner-guarded: StopSession also runs as best-effort cleanup inside RestartSession on an
		// already-crashed session, whose port was released on crash and may have been re-Acquired
		// by another session. The stale bridge_port persists on the record, so an unguarded release
		// would steal the live owner's port. ReleaseFor only frees it if we still hold it, and
		// never touches a reservation.
		s.pool.ReleaseFor(*sess.BridgePort, sessionID)
	}
	if !keepReservation {
		s.dropPortReservation(sess)
	}

	if err := s.db.UpdateSessionStopped(sessionID); err != nil {
		return err
	}
	s.webhook.Send(ctx, webhook.Payload{
		Event:     "session.stopped",
		SessionID: sessionID,
	})
	return nil
}

// DeleteSession removes all resources for a session (containers, volume, DB record).
func (s *Service) DeleteSession(ctx context.Context, sessionID string) error {
	sess, err := s.db.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return ErrNotFound
	}
	defer s.beginStop(sessionID)()

	if sess.BridgeContainerID != nil {
		_ = s.docker.Remove(ctx, *sess.BridgeContainerID)
	}
	_ = s.docker.RemoveAPServer(ctx, sessionID)
	// The save outlives the volume (story 17.37): a deleted weekly's still downloads.
	s.archiveSaveBestEffort(ctx, sessionID)
	_ = s.docker.RemoveVolume(ctx, sessionID)

	// Owner-guarded release replaces a status-string guard: a stale bridge_port may now belong to
	// another session, so only a port this session still uses or reserves is given up.
	s.dropPortReservation(sess)

	return s.db.DeleteSession(sessionID)
}

// RestartSession attempts to restart a crashed session from its generated output file.
// withStoredServerOptions augments a launch request with the server_options the session was
// originally launched with, so a restart/relaunch replays that exact config instead of
// reverting to launch-script defaults (which silently dropped auto_shutdown and every other
// AP option on resume). A missing or corrupt blob leaves the request unchanged.
func (s *Service) withStoredServerOptions(sessionID string, req LaunchRequest) (LaunchRequest, error) {
	blob, err := s.db.GetSessionServerOptions(sessionID)
	if err != nil {
		return req, fmt.Errorf("get server options: %w", err)
	}
	if blob != nil {
		if err := applyServerOptions(&req, *blob); err != nil {
			s.log.Error("relaunch: invalid stored server options, using defaults", "session_id", sessionID, "err", err)
		}
	}
	return req, nil
}

func (s *Service) RestartSession(ctx context.Context, sessionID string) error {
	sess, err := s.db.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return ErrNotFound
	}
	if sess.Status != "crashed" {
		return ErrSessionNotReady
	}
	if sess.OutputFile == nil {
		return ErrSessionNotReady
	}

	// Best-effort cleanup, keeping the port the crash reserved for this restart (story 17.27).
	_ = s.stopSession(ctx, sessionID, true)
	if err := s.restoreVolumeIfMissing(ctx, sessionID); err != nil {
		return fmt.Errorf("restore volume: %w", err)
	}

	serverPassword := ""
	if sess.ServerPassword != nil {
		serverPassword = *sess.ServerPassword
	}
	adminPassword := ""
	if sess.AdminPassword != nil {
		adminPassword = *sess.AdminPassword
	}

	if err := s.db.UpdateSessionStatus(sessionID, "generated", nil); err != nil {
		return fmt.Errorf("reset session to generated: %w", err)
	}

	relaunch, err := s.withStoredServerOptions(sessionID, LaunchRequest{
		SessionID:      sessionID,
		ServerPassword: serverPassword,
		AdminPassword:  adminPassword,
	})
	if err != nil {
		return err
	}
	return s.Launch(ctx, relaunch)
}

// RelaunchFromSave resumes a session that went idle via Archipelago's auto_shutdown.
// The per-session volume is retained on idle, so the latest .apsave still sits in
// /data/output next to the multidata; re-launching the AP server on that volume makes
// MultiServer auto-load the save and resume progress. No regeneration, no MinIO round-trip.
func (s *Service) RelaunchFromSave(ctx context.Context, sessionID string) error {
	sess, err := s.db.GetSession(sessionID)
	if err != nil {
		return fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return ErrNotFound
	}
	// Idle sessions are persisted as "stopped" (the orchestrateur has no distinct idle
	// state); they carry the generated OutputFile and a retained volume. A live session
	// has nothing to relaunch.
	switch sess.Status {
	case "running", "launching", "generating":
		return ErrAlreadyInProgress
	}
	if sess.OutputFile == nil {
		return ErrSessionNotReady
	}

	// A volume removed after the retention is rebuilt from storage, save included (story 17.37).
	if err := s.restoreVolumeIfMissing(ctx, sessionID); err != nil {
		return fmt.Errorf("restore volume: %w", err)
	}

	// Force-remove any leftover (stopped) AP container so CreateAPServer can reuse the name.
	_ = s.docker.RemoveAPServer(ctx, sessionID)
	if sess.BridgeContainerID != nil {
		_ = s.docker.Remove(ctx, *sess.BridgeContainerID)
	}
	if sess.BridgePort != nil {
		// Drop a stale *used* entry only, owner-guarded so we never free a live port out from under
		// another session. ReleaseFor leaves the pause reservation alone: Launch below takes it
		// back, so the relaunch keeps its address (story 17.27).
		s.pool.ReleaseFor(*sess.BridgePort, sess.SessionID)
	}

	serverPassword := ""
	if sess.ServerPassword != nil {
		serverPassword = *sess.ServerPassword
	}
	adminPassword := ""
	if sess.AdminPassword != nil {
		adminPassword = *sess.AdminPassword
	}

	if err := s.db.UpdateSessionStatus(sessionID, "generated", nil); err != nil {
		return fmt.Errorf("reset session to generated: %w", err)
	}

	relaunch, err := s.withStoredServerOptions(sessionID, LaunchRequest{
		SessionID:      sessionID,
		ServerPassword: serverPassword,
		AdminPassword:  adminPassword,
	})
	if err != nil {
		return err
	}
	return s.Launch(ctx, relaunch)
}

// GetSession returns the session with the given ID.
func (s *Service) GetSession(ctx context.Context, sessionID string) (*db.Session, error) {
	sess, err := s.db.GetSession(sessionID)
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	if sess == nil {
		return nil, ErrNotFound
	}
	return sess, nil
}

// ---------------------------------------------------------------------------
// Configure
// ---------------------------------------------------------------------------

// SlotOptionsPayload carries structured options for server-side YAML generation.
type SlotOptionsPayload struct {
	PlayerName string
	Values     map[string]any
}

// ConfigureSlotInput is one slot entry for ConfigureSession.
// Either PlayerYaml or Options must be set; Options takes priority when both are present.
type ConfigureSlotInput struct {
	ApworldHash string
	PlayerYaml  string // mutually exclusive with Options
	Options     *SlotOptionsPayload
}

// apworldOptionKeys returns the set of valid option keys for a given template YAML.
func apworldOptionKeys(tmplData []byte) map[string]bool {
	opts := templateparser.Parse(tmplData)
	keys := make(map[string]bool, len(opts))
	for _, o := range opts {
		keys[o.Key] = true
	}
	return keys
}

// buildPlayerYaml generates an Archipelago player YAML from structured option values.
func buildPlayerYaml(playerName, gameName string, values map[string]any) (string, error) {
	if values == nil {
		values = map[string]any{}
	}
	data := map[string]any{
		"name":   playerName,
		"game":   gameName,
		gameName: values,
	}
	out, err := yaml.Marshal(data)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ConfigureRequest carries the parameters for a session configure call.
type ConfigureRequest struct {
	SessionID string
	Slots     []ConfigureSlotInput
}

// ConfigureSlotResult is the per-slot validation result from ConfigureSession.
type ConfigureSlotResult struct {
	PlayerName string
	Errors     []string
}

// ConfigureResult is returned by ConfigureSession.
type ConfigureResult struct {
	Valid bool
	Slots []ConfigureSlotResult
}

// parsePlayerName extracts the value of the top-level "name:" field from an Archipelago YAML.
// Returns an empty string if the field is absent.
func parsePlayerName(yamlStr string) string {
	for _, line := range strings.Split(yamlStr, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "name:") {
			name := strings.TrimSpace(strings.TrimPrefix(trimmed, "name:"))
			name = strings.Trim(name, "\"'")
			return name
		}
	}
	return ""
}

// ConfigureSession validates slots, then (if all valid) uploads player YAMLs +
// manifest to Minio and upserts the session as "draft" in the DB.
// Returns ErrStorageNotConfigured if Minio is not wired up.
// Returns ErrAlreadyInProgress if the session is generating, launching, or running.
func (s *Service) ConfigureSession(ctx context.Context, req ConfigureRequest) (*ConfigureResult, error) {
	if s.storage == nil {
		return nil, ErrStorageNotConfigured
	}

	existing, err := s.db.GetSession(req.SessionID)
	if err != nil {
		return nil, fmt.Errorf("get session: %w", err)
	}
	if existing != nil {
		switch existing.Status {
		case "generating", "launching", "running":
			return nil, ErrAlreadyInProgress
		}
	}

	type slotState struct {
		playerName string
		yaml       string
		errors     []string
	}
	states := make([]slotState, len(req.Slots))
	valid := true

	for i, slot := range req.Slots {
		var errs []string
		var playerName, playerYaml string

		if slot.Options != nil {
			// Options mode: look up game name from storage and build YAML.
			playerName = slot.Options.PlayerName
			if playerName == "" {
				errs = append(errs, "options.playerName est requis.")
			}
			if slot.ApworldHash == "" {
				errs = append(errs, "apworldHash est requis.")
			} else {
				exists, err := s.storage.ApworldExists(ctx, slot.ApworldHash)
				if err != nil {
					return nil, fmt.Errorf("check apworld for player %q: %w", playerName, err)
				}
				if !exists {
					errs = append(errs, "L'apworld est introuvable dans le stockage.")
				} else {
					meta, err := s.storage.GetApworldMeta(ctx, slot.ApworldHash)
					if err != nil {
						return nil, fmt.Errorf("get apworld meta for player %q: %w", playerName, err)
					}
					if len(slot.Options.Values) > 0 {
						tmplData, found, err := s.storage.DownloadApworldTemplate(ctx, slot.ApworldHash)
						if err != nil {
							return nil, fmt.Errorf("download template for player %q: %w", playerName, err)
						}
						if found {
							validKeys := apworldOptionKeys(tmplData)
							for k := range slot.Options.Values {
								if !validKeys[k] {
									errs = append(errs, fmt.Sprintf("Option inconnue : '%s'.", k))
								}
							}
						}
					}
					if playerName != "" && len(errs) == 0 {
						builtYaml, err := buildPlayerYaml(playerName, meta.Game, slot.Options.Values)
						if err != nil {
							return nil, fmt.Errorf("build player yaml for player %q: %w", playerName, err)
						}
						playerYaml = builtYaml
					}
				}
			}
		} else {
			// YAML mode (existing behaviour).
			playerName = parsePlayerName(slot.PlayerYaml)
			playerYaml = slot.PlayerYaml
			if playerName == "" {
				errs = append(errs, "Le YAML ne contient pas de champ 'name'.")
			}
			if strings.TrimSpace(slot.PlayerYaml) == "" {
				errs = append(errs, "playerYaml est requis.")
			}
			if slot.ApworldHash == "" {
				errs = append(errs, "apworldHash est requis.")
			} else {
				exists, err := s.storage.ApworldExists(ctx, slot.ApworldHash)
				if err != nil {
					return nil, fmt.Errorf("check apworld for player %q: %w", playerName, err)
				}
				if !exists {
					errs = append(errs, "L'apworld est introuvable dans le stockage.")
				}
			}
		}

		if len(errs) > 0 {
			valid = false
		}
		states[i] = slotState{playerName: playerName, yaml: playerYaml, errors: errs}
	}

	results := make([]ConfigureSlotResult, len(req.Slots))
	for i, st := range states {
		errs := st.errors
		if errs == nil {
			errs = []string{}
		}
		results[i] = ConfigureSlotResult{PlayerName: st.playerName, Errors: errs}
	}

	if !valid {
		return &ConfigureResult{Valid: false, Slots: results}, nil
	}

	for i := range req.Slots {
		filename := states[i].playerName + ".yaml"
		if err := s.storage.UploadSessionYaml(ctx, req.SessionID, filename, []byte(states[i].yaml)); err != nil {
			return nil, fmt.Errorf("upload yaml for player %q: %w", states[i].playerName, err)
		}
	}

	seen := map[string]bool{}
	refs := make([]storage.ApworldRef, 0, len(req.Slots))
	for _, slot := range req.Slots {
		if seen[slot.ApworldHash] {
			continue
		}
		seen[slot.ApworldHash] = true
		refs = append(refs, storage.ApworldRef{
			Hash:     slot.ApworldHash,
			Filename: slot.ApworldHash + ".apworld",
		})
	}
	if err := s.storage.UploadManifest(ctx, req.SessionID, &storage.Manifest{Apworlds: refs}); err != nil {
		return nil, fmt.Errorf("upload manifest: %w", err)
	}

	now := time.Now().UTC()
	if existing == nil {
		if err := s.db.InsertSession(&db.Session{
			SessionID: req.SessionID,
			Status:    "draft",
			CreatedAt: now,
			UpdatedAt: now,
		}); err != nil {
			return nil, fmt.Errorf("insert session: %w", err)
		}
	} else {
		if err := s.db.UpdateSessionStatus(req.SessionID, "draft", nil); err != nil {
			return nil, fmt.Errorf("update session to draft: %w", err)
		}
	}

	return &ConfigureResult{Valid: true, Slots: results}, nil
}
