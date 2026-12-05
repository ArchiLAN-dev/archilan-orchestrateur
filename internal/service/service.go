package service

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"

	"archilan.fr/orchestrateur/internal/config"
	"archilan.fr/orchestrateur/internal/db"
	"archilan.fr/orchestrateur/internal/docker"
	"archilan.fr/orchestrateur/internal/portpool"
	"archilan.fr/orchestrateur/internal/storage"
	"archilan.fr/orchestrateur/internal/webhook"
)

var (
	ErrNotFound             = errors.New("session not found")
	ErrAlreadyExists        = errors.New("session already exists")
	ErrPortExhausted        = portpool.ErrExhausted
	ErrStorageNotConfigured = errors.New("storage not configured")
	// Story 38.31: an apworld that was never introspected, or whose stored introspection cannot be read, is not
	// an apworld without locations.
	ErrIntrospectionNotFound   = errors.New("introspection not found")
	ErrIntrospectionUnreadable = errors.New("introspection unreadable")
)

type Service struct {
	db      *db.DB
	docker  *docker.Client
	pool    *portpool.Pool
	webhook *webhook.Sender
	storage *storage.Client // nil if Minio not configured
	images  imageInspector  // the image verdicts are stamped with (story 38.8)
	// containers stops containers by name at boot recovery (story 17.26); the docker client in prod.
	containers containerStopper
	// logs reads a session container's logs for the admin (story 17.33); the docker client in prod.
	logs containerLogReader
	cfg        *config.Config
	log        *slog.Logger

	// Preflight test generations (stories 9.38/9.42): shared container-concurrency budget
	// and the in-memory slot-preflight job registry.
	preflightSem    chan struct{}
	slotPreflightMu sync.Mutex
	slotPreflights  map[string]*SlotPreflight
	// preflightMetaMu serialises the read-modify-writes of an apworld's verdict (review of story 44.6).
	preflightMetaMu sync.Mutex

	// requiredFiles holds the files a generation reads (story 44.2), in memory only.
	requiredFiles *requiredFileStore

	// The files the image's own worlds declare, listed once per image (story 44.3).
	declaredLister declaredFilesLister
	officialFiles  officialDeclaredFiles

	// stopping holds the sessions a stop or a delete is taking down: their AP server exits on purpose, and the
	// sweeper must not read that as a crash or an auto_shutdown.
	stopping sync.Map

	// Session volumes and the saves copied off them (story 17.37). saves is nil without MinIO.
	volumes           sessionVolumes
	saves             sessionSaves
	lastVolumeCollect time.Time
}

func New(
	database *db.DB,
	dockerClient *docker.Client,
	pool *portpool.Pool,
	webhookSender *webhook.Sender,
	storageCl *storage.Client,
	cfg *config.Config,
	log *slog.Logger,
) *Service {
	maxConcurrent := cfg.PreflightMaxConcurrent
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}

	svc := &Service{
		db:         database,
		docker:     dockerClient,
		pool:       pool,
		webhook:    webhookSender,
		storage:    storageCl,
		images:     dockerClient,
		containers: dockerClient,
		logs:       dockerClient,
		cfg:        cfg,
		log:        log,

		preflightSem:   make(chan struct{}, maxConcurrent),
		slotPreflights: map[string]*SlotPreflight{},
		requiredFiles:  newRequiredFileStore(cfg.RequiredFilesMaxBytes),
		declaredLister: dockerClient,
		volumes:        dockerClient,
	}
	// Assigned only when set: a nil *storage.Client in the interface would not compare to nil.
	if storageCl != nil {
		svc.saves = storageCl
	}
	return svc
}

// ReadMultidata reads the slot table of a pre-generated output archive (story 16.18).
//
// A party can be created from a seed generated elsewhere, and the archive is the only thing we
// get: its slots cannot be derived from a game selection nobody made here. Parsing happens in a
// one-shot, network-disabled container because a multidata is a pickle from an untrusted source.
func (s *Service) ReadMultidata(ctx context.Context, archive []byte, filename string) ([]byte, error) {
	return s.docker.ReadMultidata(ctx, archive, filename)
}

// UploadApworld hashes the binary, stores it in Minio, generates the YAML template via
// a one-shot Archipelago container, stores the template, and returns both.
//
// withPartner gives the test generation started here a partner player (story 38.30).
func (s *Service) UploadApworld(ctx context.Context, data []byte, withPartner bool) (hash string, yamlData []byte, err error) {
	if s.storage == nil {
		return "", nil, ErrStorageNotConfigured
	}

	sum := sha256.Sum256(data)
	hash = fmt.Sprintf("%x", sum)

	if err = s.storage.UploadApworld(ctx, hash, data); err != nil {
		return hash, nil, fmt.Errorf("upload apworld: %w", err)
	}

	yamlData, err = s.docker.GenerateTemplate(ctx, data, hash)
	if err != nil {
		// Template generation failure is non-fatal: some apworlds have Python bugs
		// that prevent template generation but are otherwise valid for generation.
		// We store an empty template and continue so the apworld can still be used.
		s.log.Warn("template generation failed, continuing without template", "hash", hash, "err", err)
		yamlData = []byte{}
	}

	if len(yamlData) > 0 {
		if err = s.storage.UploadApworldTemplate(ctx, hash, yamlData); err != nil {
			return hash, yamlData, fmt.Errorf("upload template: %w", err)
		}
	}

	game := extractApworldGame(yamlData)
	if game == "" {
		game = extractGameFromZip(data)
	}
	// A re-upload of the same hash re-runs the preflight (story 9.38 AC5), but the
	// admin's force-allow override survives: read it back before rewriting the sidecar.
	overridden := false
	if existing, metaErr := s.storage.GetApworldMeta(ctx, hash); metaErr == nil && existing.Preflight != nil {
		overridden = existing.Preflight.Overridden
	}
	if metaErr := s.storage.UploadApworldMeta(ctx, storage.ApworldMeta{
		Hash:      hash,
		Game:      game,
		Preflight: &storage.ApworldPreflight{Status: PreflightStatusPending, Overridden: overridden},
	}); metaErr != nil {
		s.log.Warn("failed to store apworld metadata", "hash", hash, "err", metaErr)
	}

	// Run option type introspection in background; failure is non-fatal.
	go func() {
		bgCtx := context.Background()
		typesJSON, intrErr := s.docker.IntrospectOptions(bgCtx, data, hash)
		if intrErr != nil {
			s.log.Warn("failed to introspect option types", "hash", hash, "err", intrErr)
			return
		}
		typesJSON = s.cleanIntrospection(hash, typesJSON)
		if storeErr := s.storage.UploadApworldOptionTypes(bgCtx, hash, typesJSON); storeErr != nil {
			s.log.Warn("failed to store option types", "hash", hash, "err", storeErr)
		}
	}()

	// Solo test generation in background (story 9.38); failure is non-fatal for the upload.
	go func() {
		if _, pfErr := s.RunApworldPreflight(context.Background(), hash, nil, withPartner, ""); pfErr != nil {
			s.log.Warn("apworld preflight did not complete", "hash", hash, "err", pfErr)
		}
	}()

	return hash, yamlData, nil
}

// OptionTypeOverride is the type classification for one option from Python introspection.
type OptionTypeOverride struct {
	Type           string         `json:"type"`
	DefaultWeights map[string]int `json:"defaultWeights,omitempty"`
	// Defaults and ValidKeys describe an OptionDict (story 9.33): a mapping of setting names
	// to literal values, which used to be reported as "weights" and lost its defaults to an
	// integer coercion that raised on the first string.
	Defaults  map[string]any `json:"defaults,omitempty"`
	ValidKeys []string       `json:"validKeys,omitempty"`
	// Keys carries, per sub-setting, the values it accepts (story 9.51). Emitted only for the
	// worlds whose OptionDict declares a `schema`; absent - not empty - for every other one,
	// which is the difference between "no vocabulary is declared" and "it declares none".
	Keys map[string]DictSubOption `json:"keys,omitempty"`
	// Authoritative range bounds + default from introspection (story 9.25),
	// emitted only for range options; override the template-parsed values.
	Min     *int `json:"min,omitempty"`
	Max     *int `json:"max,omitempty"`
	Default *int `json:"default,omitempty"`
}

// DictSubOption is what one sub-setting of an OptionDict accepts (story 9.51).
type DictSubOption struct {
	Values []string `json:"values,omitempty"`
}

// GetApworldOptionTypes returns introspected type overrides for an apworld's options.
// Returns nil (no error) if storage is not configured or the types file does not exist yet.
func (s *Service) GetApworldOptionTypes(ctx context.Context, hash string) map[string]OptionTypeOverride {
	if s.storage == nil {
		return nil
	}
	raw, found, err := s.downloadIntrospection(ctx, hash)
	if err != nil || !found {
		return nil
	}
	var parsed struct {
		Options map[string]OptionTypeOverride `json:"options"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	return parsed.Options
}

// GetApworldLocations returns the introspected static location names for an apworld,
// read from the same introspection sidecar as the option types (story 9.25 pipeline).
// Returns nil (no error) if storage is not configured or the sidecar does not exist yet.
//
// Story 38.31: an empty list means the world declares no location (Minecraft Modded builds them from the player's
// options). An apworld never introspected gives ErrIntrospectionNotFound, an unreadable sidecar
// ErrIntrospectionUnreadable, so the caller never mistakes either for a world without locations.
func (s *Service) GetApworldLocations(ctx context.Context, hash string) ([]string, error) {
	if s.storage == nil {
		return nil, ErrStorageNotConfigured
	}
	raw, found, err := s.downloadIntrospection(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("download introspection %s: %w", hash, err)
	}
	if !found {
		return nil, ErrIntrospectionNotFound
	}
	return parseApworldLocations(raw)
}

// parseApworldLocations reads the location list of an introspection sidecar. A sidecar written before story 4.14
// has no "locations" key: an empty list, not an error.
func parseApworldLocations(raw []byte) ([]string, error) {
	var parsed struct {
		Locations []string `json:"locations"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrIntrospectionUnreadable, err)
	}
	if parsed.Locations == nil {
		return []string{}, nil
	}
	return parsed.Locations, nil
}

// ApworldItems is the static item list and the item groups of an apworld (story 9.58, archilan.fr):
// item_name_to_id keys and item_name_groups, without Archipelago's implicit "Everything" group.
type ApworldItems struct {
	Items  []string            `json:"items"`
	Groups map[string][]string `json:"itemGroups"`
}

// GetApworldItems returns the introspected item names and item groups of an apworld, read from
// the same introspection sidecar as its locations. Empty (never nil) when storage is not
// configured, the sidecar does not exist yet, or it was written before the image knew items.
func (s *Service) GetApworldItems(ctx context.Context, hash string) ApworldItems {
	empty := ApworldItems{Items: []string{}, Groups: map[string][]string{}}
	if s.storage == nil {
		return empty
	}
	raw, found, err := s.downloadIntrospection(ctx, hash)
	if err != nil || !found {
		return empty
	}
	return parseApworldItems(raw)
}

func parseApworldItems(raw []byte) ApworldItems {
	parsed := ApworldItems{}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return ApworldItems{Items: []string{}, Groups: map[string][]string{}}
	}
	if parsed.Items == nil {
		parsed.Items = []string{}
	}
	if parsed.Groups == nil {
		parsed.Groups = map[string][]string{}
	}
	return parsed
}

// ListApworlds returns metadata for all uploaded apworlds that have a .json sidecar.
func (s *Service) ListApworlds(ctx context.Context) ([]storage.ApworldMeta, error) {
	if s.storage == nil {
		return nil, ErrStorageNotConfigured
	}
	return s.storage.ListApworlds(ctx)
}

// extractApworldGame reads the game name from the `game:` line of a YAML template.
func extractApworldGame(yamlData []byte) string {
	for _, line := range strings.Split(string(yamlData), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "game:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return ""
}

// extractGameFromZip reads the game name from archipelago.json inside the apworld ZIP.
// Falls back to the top-level package folder name if archipelago.json is absent or malformed.
func extractGameFromZip(data []byte) string {
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return ""
	}

	var folderName string
	for _, f := range r.File {
		parts := strings.SplitN(f.Name, "/", 2)
		if len(parts) >= 1 && parts[0] != "" && folderName == "" {
			folderName = parts[0]
		}

		base := f.Name
		if idx := strings.LastIndex(f.Name, "/"); idx >= 0 {
			base = f.Name[idx+1:]
		}
		if base != "archipelago.json" {
			continue
		}

		rc, openErr := f.Open()
		if openErr != nil {
			continue
		}
		raw, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			continue
		}

		var meta struct {
			Game string `json:"game"`
			Name string `json:"name"`
		}
		if jsonErr := json.Unmarshal(raw, &meta); jsonErr != nil {
			continue
		}
		if meta.Game != "" {
			return meta.Game
		}
		if meta.Name != "" {
			return meta.Name
		}
	}

	return folderName
}

// GetApworldTemplate returns the default YAML template for an apworld.
// Returns ErrNotFound if Minio is not configured or no template is stored for this hash.
func (s *Service) GetApworldTemplate(ctx context.Context, hash string) ([]byte, error) {
	if s.storage == nil {
		return nil, ErrNotFound
	}
	data, found, err := s.storage.DownloadApworldTemplate(ctx, hash)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrNotFound
	}
	return data, nil
}

type containerStopper interface {
	Stop(ctx context.Context, containerID string) error
	Remove(ctx context.Context, containerID string) error
}

// RecoverFromDB restores the port pool from persisted container and session records.
//
// Sessions caught mid-generation or mid-launch by the restart are crashed FIRST (story 17.26): their
// goroutines died with the old process, so nothing else would ever release their ports, and a
// reservation made before the crash kept those ports out of the pool until the next restart.
func (s *Service) RecoverFromDB(ctx context.Context) error {
	if err := s.crashInterruptedSessions(ctx); err != nil {
		return fmt.Errorf("crash interrupted sessions: %w", err)
	}

	// Recover legacy Bridge-only container ports
	ports, err := s.db.AllPorts()
	if err != nil {
		return fmt.Errorf("recover containers: %w", err)
	}
	for port, sessionID := range ports {
		s.pool.Reserve(port, sessionID)
		s.log.Info("recovered container from db", "session_id", sessionID, "port", port)
	}

	// Recover session ports: only running sessions hold one (see AllSessionPorts).
	sessionPorts, err := s.db.AllSessionPorts()
	if err != nil {
		return fmt.Errorf("recover sessions: %w", err)
	}
	for port, sessionID := range sessionPorts {
		s.pool.Reserve(port, sessionID)
		s.log.Info("recovered session port from db", "session_id", sessionID, "port", port)
	}

	// Then the ports paused or crashed sessions keep for their relaunch (story 17.27), after the
	// running ones so a reservation never takes a port that is live.
	if err := s.recoverPortReservations(time.Now().UTC()); err != nil {
		return fmt.Errorf("recover port reservations: %w", err)
	}

	return nil
}

// crashInterruptedSessions crashes the sessions a restart caught in generation or launch and tells
// the API, which would otherwise wait for its own watchdog. An interrupted launch may have left its
// containers running, by their well-known names since their ids are only persisted on "running":
// they are stopped so they release the host port before it goes back to the pool.
func (s *Service) crashInterruptedSessions(ctx context.Context) error {
	sessions, err := s.db.ListSessions()
	if err != nil {
		return err
	}
	var interrupted []*db.Session
	for _, sess := range sessions {
		switch sess.Status {
		case "launching":
			_ = s.containers.Stop(ctx, fmt.Sprintf("archilan-bridge-%s", sess.SessionID))
			_ = s.containers.Stop(ctx, fmt.Sprintf("ap-server-%s", sess.SessionID))
			interrupted = append(interrupted, sess)
		case "generating":
			// Its generation container may still hold the file the launcher provided (story 44.2).
			_ = s.containers.Remove(ctx, fmt.Sprintf("archilan-gen-%s", sess.SessionID))
			interrupted = append(interrupted, sess)
		}
	}
	if err := s.db.CrashAllTransitSessions(); err != nil {
		return err
	}
	for _, sess := range interrupted {
		s.log.Warn("boot recovery: crashing session interrupted by the restart", "session_id", sess.SessionID, "status", sess.Status)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "session.crashed",
			SessionID: sess.SessionID,
			Error:     fmt.Sprintf("orchestrateur restarted while %s", sess.Status),
		})
	}
	return nil
}

type CreateRequest struct {
	SessionID      string
	ServerPassword string
	AdminPassword  string
}

// Create allocates a port, starts a Bridge container, and records it in the DB.
// It returns immediately; the container.ready webhook fires asynchronously once healthy.
func (s *Service) Create(ctx context.Context, req CreateRequest) (int, error) {
	existing, err := s.db.Get(req.SessionID)
	if err != nil {
		return 0, err
	}
	if existing != nil {
		return 0, ErrAlreadyExists
	}

	port, err := s.pool.Acquire(req.SessionID)
	if err != nil {
		return 0, err
	}

	now := time.Now().UTC()
	if err := s.db.Insert(&db.Container{
		SessionID: req.SessionID,
		Port:      port,
		Status:    "starting",
		Image:     s.cfg.BridgeImage,
		CreatedAt: now,
		UpdatedAt: now,
	}); err != nil {
		s.pool.Release(port)
		return 0, fmt.Errorf("db insert: %w", err)
	}

	go s.startContainer(req.SessionID, port, req.ServerPassword, req.AdminPassword)

	return port, nil
}

func (s *Service) startContainer(sessionID string, port int, serverPassword, adminPassword string) {
	ctx := context.Background()

	// Build tar from Minio files if storage is configured.
	var tarData io.Reader
	if s.storage != nil {
		tr, n, err := s.buildDataTar(ctx, sessionID, true)
		if err != nil {
			s.log.Error("build data tar failed", "session_id", sessionID, "err", err)
			_ = s.db.UpdateStatus(sessionID, "crashed", nil)
			s.webhook.Send(ctx, webhook.Payload{
				Event:     "container.crashed",
				SessionID: sessionID,
				Port:      port,
				Error:     err.Error(),
			})
			return
		}
		if n > 0 {
			tarData = tr
		}
	}

	containerID, err := s.docker.Create(ctx, docker.CreateConfig{
		SessionID:      sessionID,
		Port:           port,
		BridgeToken:    s.cfg.BridgeToken,
		ServerPassword: serverPassword,
		AdminPassword:  adminPassword,
	})
	if err != nil {
		s.log.Error("container create failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateStatus(sessionID, "crashed", nil)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "container.crashed",
			SessionID: sessionID,
			Port:      port,
			Error:     err.Error(),
		})
		return
	}

	if tarData != nil {
		if err := s.docker.PutArchive(ctx, containerID, tarData); err != nil {
			s.log.Error("put archive failed", "session_id", sessionID, "err", err)
			_ = s.db.UpdateStatus(sessionID, "crashed", nil)
			s.webhook.Send(ctx, webhook.Payload{
				Event:     "container.crashed",
				SessionID: sessionID,
				Port:      port,
				Error:     err.Error(),
			})
			return
		}
	}

	if err := s.docker.Start(ctx, containerID, sessionID, port); err != nil {
		s.log.Error("container start failed", "session_id", sessionID, "err", err)
		_ = s.db.UpdateStatus(sessionID, "crashed", nil)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "container.crashed",
			SessionID: sessionID,
			Port:      port,
			Error:     err.Error(),
		})
		return
	}

	_ = s.db.UpdateStatus(sessionID, "starting", &containerID)
	s.log.Info("container created", "session_id", sessionID, "container_id", containerID, "port", port)
}

// buildDataTar downloads apworld and YAML files from Minio and returns a tar archive
// ready to be uploaded into the container at /data. Returns the number of files written.
// All entries are owned by UID/GID 1000 (bridge user) so the bridge process can write to them.
//
// withObserver adds the historical "Bridge" observer yaml: only for a multiworld generated with it (story 9.56).
func (s *Service) buildDataTar(ctx context.Context, sessionID string, withObserver bool) (*bytes.Buffer, int, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	written := 0

	// Create directories with bridge user ownership so the bridge process can write to them.
	for _, dir := range []string{"worlds/", "yamls/", "saves/", "output/"} {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeDir,
			Name:     dir,
			Mode:     0755,
			Uid:      1000,
			Gid:      1000,
		}); err != nil {
			return nil, 0, err
		}
	}

	manifest, err := s.storage.ReadManifest(ctx, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("read manifest: %w", err)
	}

	for _, ref := range manifest.Apworlds {
		data, err := s.storage.DownloadApworld(ctx, ref.Hash)
		if err != nil {
			return nil, 0, fmt.Errorf("download apworld %s: %w", ref.Filename, err)
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: "worlds/" + ref.Filename, Mode: 0644, Size: int64(len(data)), Uid: 1000, Gid: 1000,
		}); err != nil {
			return nil, 0, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, 0, err
		}
		written++
	}

	yamls, err := s.storage.ListSessionYamls(ctx, sessionID)
	if err != nil {
		return nil, 0, fmt.Errorf("list yamls: %w", err)
	}
	for _, name := range yamls {
		data, err := s.storage.DownloadSessionYaml(ctx, sessionID, name)
		if err != nil {
			return nil, 0, fmt.Errorf("download yaml %s: %w", name, err)
		}
		if err := tw.WriteHeader(&tar.Header{
			Name: "yamls/" + name, Mode: 0644, Size: int64(len(data)), Uid: 1000, Gid: 1000,
		}); err != nil {
			return nil, 0, err
		}
		if _, err := tw.Write(data); err != nil {
			return nil, 0, err
		}
		written++
	}

	// Story 9.56: a game generated from now on has no observer slot - the bridge attaches to the first real
	// slot. A multiworld generated before still has one, and the yamls staged next to it must match it, or the
	// exact reachability rebuild would not find the same world again.
	if !withObserver {
		if err := tw.Close(); err != nil {
			return nil, 0, err
		}
		return &buf, written, nil
	}
	bridgeYaml := []byte("name: Bridge\ngame: Archipelago\nArchipelago:\n  progression_balancing: 0\n  accessibility: items\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "yamls/_bridge_observer.yaml", Mode: 0644, Size: int64(len(bridgeYaml)), Uid: 1000, Gid: 1000,
	}); err != nil {
		return nil, 0, err
	}
	if _, err := tw.Write(bridgeYaml); err != nil {
		return nil, 0, err
	}
	written++

	if err := tw.Close(); err != nil {
		return nil, 0, err
	}
	return &buf, written, nil
}

// HandleDockerEvent processes events from the Docker event stream.
func (s *Service) HandleDockerEvent(ctx context.Context, event docker.Event) {
	c, err := s.db.Get(event.SessionID)
	if err != nil || c == nil {
		return
	}

	switch event.Type {
	case docker.EventStart:
		_ = s.db.UpdateStatus(event.SessionID, "running", &event.ContainerID)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "container.ready",
			SessionID: event.SessionID,
			Port:      c.Port,
		})
		s.log.Info("container ready", "session_id", event.SessionID, "port", c.Port)

	case docker.EventDie:
		_ = s.db.UpdateStatus(event.SessionID, "crashed", &event.ContainerID)
		s.webhook.Send(ctx, webhook.Payload{
			Event:     "container.crashed",
			SessionID: event.SessionID,
			Port:      c.Port,
			Error:     fmt.Sprintf("exit code %s", event.ExitCode),
		})
		s.log.Warn("container crashed", "session_id", event.SessionID, "exit_code", event.ExitCode)
	}
}

func (s *Service) Stop(ctx context.Context, sessionID string) error {
	c, err := s.db.Get(sessionID)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrNotFound
	}
	if c.ContainerID == nil {
		return fmt.Errorf("container not yet created")
	}
	if err := s.docker.Stop(ctx, *c.ContainerID); err != nil {
		return err
	}
	return s.db.UpdateStatus(sessionID, "stopped", c.ContainerID)
}

func (s *Service) Reload(ctx context.Context, sessionID string) error {
	c, err := s.db.Get(sessionID)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrNotFound
	}
	if c.ContainerID == nil {
		return fmt.Errorf("container not yet created")
	}
	if err := s.docker.Restart(ctx, *c.ContainerID); err != nil {
		return err
	}
	return s.db.UpdateStatus(sessionID, "starting", c.ContainerID)
}

func (s *Service) Remove(ctx context.Context, sessionID string) error {
	c, err := s.db.Get(sessionID)
	if err != nil {
		return err
	}
	if c == nil {
		return ErrNotFound
	}
	if c.ContainerID != nil {
		if err := s.docker.Remove(ctx, *c.ContainerID); err != nil {
			return err
		}
	}
	s.pool.Release(c.Port)
	return s.db.Delete(sessionID)
}

func (s *Service) Get(ctx context.Context, sessionID string) (*db.Container, error) {
	c, err := s.db.Get(sessionID)
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, ErrNotFound
	}
	s.syncStatus(ctx, c)
	return c, nil
}

func (s *Service) List() ([]*db.Container, error) {
	return s.db.List()
}

// syncStatus queries Docker for the real state of a single container and updates the record in-place.
func (s *Service) syncStatus(ctx context.Context, c *db.Container) {
	if c.ContainerID == nil {
		return
	}
	info, err := s.docker.Inspect(ctx, *c.ContainerID)
	if err != nil {
		s.log.Warn("inspect failed", "session_id", c.SessionID, "err", err)
		return
	}
	var live string
	if info == nil {
		live = "crashed"
	} else {
		live = dockerStatusToApp(*info)
	}
	if live != c.Status {
		c.Status = live
		_ = s.db.UpdateStatus(c.SessionID, live, c.ContainerID)
	}
}

func dockerStatusToApp(info docker.ContainerStatus) string {
	switch info.Status {
	case "running", "restarting":
		return "running"
	case "created":
		return "starting"
	case "exited", "dead":
		if info.ExitCode == 0 {
			return "stopped"
		}
		return "crashed"
	default:
		return info.Status
	}
}
