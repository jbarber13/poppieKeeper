// Package runlock provides a short-lived per-role/per-chain lease. It is
// used only by push runs: monitor must never be suppressed, because its job
// is to keep alerting even while push is halted or broken.
package runlock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"cloud.google.com/go/storage"
	"go.uber.org/fx"
	"google.golang.org/api/googleapi"

	"github.com/oku-trade/poppie/pkg/config"
)

var ErrHeld = errors.New("run lock already held")

type Lease struct {
	Token     string    `json:"token"`
	Owner     string    `json:"owner"`
	ExpiresAt time.Time `json:"expires_at"`
}

type Handle struct {
	backend backend
	lease   Lease
	log     *slog.Logger
}

type Manager struct {
	backend backend
	ttl     time.Duration
	owner   string
	log     *slog.Logger
}

type backend interface {
	Acquire(ctx context.Context, lease Lease) error
	Release(ctx context.Context, lease Lease) error
	Name() string
}

var Module = fx.Module("runlock", fx.Provide(New))

func New(lc fx.Lifecycle, log *slog.Logger, cfg *config.Config) (*Manager, error) {
	owner, err := ownerID()
	if err != nil {
		return nil, err
	}
	ttl := cfg.RunTimeout + 30*time.Second
	log = log.With(slog.String("component", "runlock"))
	switch {
	case cfg.OpsBucket != "":
		client, err := storage.NewClient(context.Background())
		if err != nil {
			return nil, fmt.Errorf("storage client: %w", err)
		}
		lc.Append(fx.StopHook(client.Close))
		return &Manager{
			backend: &gcsBackend{object: client.Bucket(cfg.OpsBucket).Object("locks/" + cfg.Chain + "/push.json")},
			ttl:     ttl,
			owner:   owner,
			log:     log,
		}, nil
	case cfg.HaltDir != "":
		return &Manager{
			backend: &fileBackend{path: filepath.Join(cfg.HaltDir, "lock-"+cfg.Chain+"-push.json")},
			ttl:     ttl,
			owner:   owner,
			log:     log,
		}, nil
	default:
		log.Warn("push overlap lock disabled: set POPPIE_OPS_BUCKET (prod) or POPPIE_HALT_DIR (dev)",
			slog.String("error_kind", "runlock_disabled"),
		)
		return &Manager{backend: noopBackend{}, ttl: ttl, owner: owner, log: log}, nil
	}
}

func NewFileManager(log *slog.Logger, path string, ttl time.Duration) *Manager {
	owner, err := ownerID()
	if err != nil {
		owner = "unknown"
	}
	return &Manager{
		backend: &fileBackend{path: path},
		ttl:     ttl,
		owner:   owner,
		log:     log.With(slog.String("component", "runlock")),
	}
}

func (m *Manager) Acquire(ctx context.Context) (*Handle, error) {
	lease := Lease{Token: token(), Owner: m.owner, ExpiresAt: time.Now().UTC().Add(m.ttl)}
	if err := m.backend.Acquire(ctx, lease); err != nil {
		if errors.Is(err, ErrHeld) {
			m.log.WarnContext(ctx, "push run skipped because another push lease is active",
				slog.String("op", "runlock_acquire"),
				slog.String("error_kind", "run_overlap"),
				slog.String("backend", m.backend.Name()),
			)
		}
		return nil, err
	}
	m.log.InfoContext(ctx, "push run lock acquired",
		slog.String("op", "runlock_acquire"),
		slog.String("backend", m.backend.Name()),
		slog.Time("expires_at", lease.ExpiresAt),
	)
	return &Handle{backend: m.backend, lease: lease, log: m.log}, nil
}

func (h *Handle) Release(ctx context.Context) {
	if h == nil {
		return
	}
	if err := h.backend.Release(ctx, h.lease); err != nil {
		h.log.WarnContext(ctx, "failed to release push run lock",
			slog.String("op", "runlock_release"),
			slog.String("error", err.Error()),
		)
	}
}

func token() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func ownerID() (string, error) {
	host, err := os.Hostname()
	if err != nil {
		return "", fmt.Errorf("hostname: %w", err)
	}
	return fmt.Sprintf("%s:%d", host, os.Getpid()), nil
}

// --- GCS backend ---

type gcsBackend struct{ object *storage.ObjectHandle }

func (b *gcsBackend) Name() string { return "gcs" }

func (b *gcsBackend) Acquire(ctx context.Context, lease Lease) error {
	data, _ := json.Marshal(lease)
	if err := writeGCS(ctx, b.object.If(storage.Conditions{DoesNotExist: true}), data); err == nil {
		return nil
	} else if !isPreconditionFailed(err) {
		return err
	}

	existing, gen, err := b.load(ctx)
	if err != nil {
		return err
	}
	if time.Now().UTC().Before(existing.ExpiresAt) {
		return fmt.Errorf("%w until %s by %s", ErrHeld, existing.ExpiresAt.Format(time.RFC3339), existing.Owner)
	}
	if err := writeGCS(ctx, b.object.If(storage.Conditions{GenerationMatch: gen}), data); err != nil {
		if isPreconditionFailed(err) {
			return ErrHeld
		}
		return err
	}
	return nil
}

func (b *gcsBackend) Release(ctx context.Context, lease Lease) error {
	existing, gen, err := b.load(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Token != lease.Token {
		return nil
	}
	if err := b.object.If(storage.Conditions{GenerationMatch: gen}).Delete(ctx); err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
		if isPreconditionFailed(err) {
			return nil
		}
		return err
	}
	return nil
}

func (b *gcsBackend) load(ctx context.Context) (Lease, int64, error) {
	r, err := b.object.NewReader(ctx)
	if err != nil {
		return Lease{}, 0, err
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		return Lease{}, 0, err
	}
	var lease Lease
	if err := json.Unmarshal(data, &lease); err != nil {
		// Corrupt lock data fails open after overwriting with a fresh lease:
		// an old corrupt object should not permanently stop push forever.
		lease.ExpiresAt = time.Time{}
	}
	return lease, r.Attrs.Generation, nil
}

func writeGCS(ctx context.Context, obj *storage.ObjectHandle, data []byte) error {
	w := obj.NewWriter(ctx)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func isPreconditionFailed(err error) bool {
	var gerr *googleapi.Error
	return errors.As(err, &gerr) && gerr.Code == 412
}

// --- file backend ---

type fileBackend struct{ path string }

func (b *fileBackend) Name() string { return b.path }

func (b *fileBackend) Acquire(_ context.Context, lease Lease) error {
	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}
	data, _ := json.Marshal(lease)
	for {
		f, err := os.OpenFile(b.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			_, werr := f.Write(data)
			cerr := f.Close()
			if werr != nil {
				return werr
			}
			return cerr
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		existing, err := readFileLease(b.path)
		if err != nil || time.Now().UTC().After(existing.ExpiresAt) {
			_ = os.Remove(b.path)
			continue
		}
		return fmt.Errorf("%w until %s by %s", ErrHeld, existing.ExpiresAt.Format(time.RFC3339), existing.Owner)
	}
}

func (b *fileBackend) Release(_ context.Context, lease Lease) error {
	existing, err := readFileLease(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || existing.Token != lease.Token {
		return nil
	}
	return os.Remove(b.path)
}

func readFileLease(path string) (Lease, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Lease{}, err
	}
	var lease Lease
	if err := json.Unmarshal(data, &lease); err != nil {
		return Lease{}, err
	}
	return lease, nil
}

type noopBackend struct{}

func (noopBackend) Name() string                         { return "disabled" }
func (noopBackend) Acquire(context.Context, Lease) error { return nil }
func (noopBackend) Release(context.Context, Lease) error { return nil }
