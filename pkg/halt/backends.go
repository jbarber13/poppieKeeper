package halt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"cloud.google.com/go/storage"
	"go.uber.org/fx"
	"google.golang.org/api/googleapi"

	"github.com/oku-trade/poppie/pkg/config"
)

// Module provides the *Manager. Backend selection:
//   - POPPIE_OPS_BUCKET set -> GCS object halt/<chain>.json (production)
//   - POPPIE_HALT_DIR set   -> local file <dir>/halt-<chain>.json (dev)
//   - neither               -> disabled, with a loud startup warning
var Module = fx.Module("halt",
	fx.Provide(New),
)

// New selects the backend from config.
func New(lc fx.Lifecycle, log *slog.Logger, cfg *config.Config) (*Manager, error) {
	switch {
	case cfg.OpsBucket != "":
		client, err := storage.NewClient(context.Background())
		if err != nil {
			return nil, fmt.Errorf("storage client: %w", err)
		}
		lc.Append(fx.StopHook(client.Close))
		backend := &gcsBackend{
			object: client.Bucket(cfg.OpsBucket).Object("halt/" + cfg.Chain + ".json"),
			name:   fmt.Sprintf("gs://%s/halt/%s.json", cfg.OpsBucket, cfg.Chain),
		}
		return NewManager(log, backend, cfg.HaltFailureStreak), nil
	case cfg.HaltDir != "":
		return NewManager(log, &fileBackend{
			path: filepath.Join(cfg.HaltDir, "halt-"+cfg.Chain+".json"),
		}, cfg.HaltFailureStreak), nil
	default:
		log.Warn("halt latch disabled: set POPPIE_OPS_BUCKET (prod) or POPPIE_HALT_DIR (dev)",
			slog.String("component", "halt"),
			slog.String("error_kind", "halt_disabled"),
		)
		return NewManager(log, noopBackend{}, 0), nil
	}
}

// --- GCS backend ---

type gcsBackend struct {
	object *storage.ObjectHandle
	name   string
}

func (b *gcsBackend) Name() string { return b.name }

func (b *gcsBackend) Load(ctx context.Context) (Snapshot, error) {
	r, err := b.object.NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Data: data, Generation: r.Attrs.Generation, Exists: true}, nil
}

func (b *gcsBackend) Store(ctx context.Context, snap Snapshot, data []byte) error {
	obj := b.object
	if snap.Exists {
		obj = obj.If(storage.Conditions{GenerationMatch: snap.Generation})
	} else {
		obj = obj.If(storage.Conditions{DoesNotExist: true})
	}
	w := obj.NewWriter(ctx)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		if isPreconditionFailed(err) {
			return ErrConflict
		}
		return err
	}
	if err := w.Close(); err != nil {
		if isPreconditionFailed(err) {
			return ErrConflict
		}
		return err
	}
	return nil
}

func isPreconditionFailed(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == 412
}

// --- file backend (local development) ---

type fileBackend struct {
	path string
}

func (b *fileBackend) Name() string { return b.path }

func (b *fileBackend) Load(_ context.Context) (Snapshot, error) {
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return Snapshot{}, nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Data: data, Exists: true}, nil
}

func (b *fileBackend) Store(_ context.Context, _ Snapshot, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(b.path, data, 0o644)
}

// NewFileManager constructs a file-backed Manager directly, for tests.
func NewFileManager(log *slog.Logger, path string, failureStreakAt int) *Manager {
	return NewManager(log, &fileBackend{path: path}, failureStreakAt)
}

// --- noop backend (halt disabled) ---

type noopBackend struct{}

func (noopBackend) Name() string                                  { return "disabled" }
func (noopBackend) Load(context.Context) (Snapshot, error)        { return Snapshot{}, nil }
func (noopBackend) Store(context.Context, Snapshot, []byte) error { return nil }
