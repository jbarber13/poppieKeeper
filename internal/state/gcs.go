package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"path"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
)

// GCS is the store in a GCS bucket (K-51): state.json and operator.log under
// a prefix, every write conditional on the generation read before it.
// Versioned backups are the bucket's object versioning.
type GCS struct {
	bucket  *storage.BucketHandle
	where   string
	state   string
	log     string
	profile string
}

// gcsTimeout bounds each store call.
const gcsTimeout = 30 * time.Second

// appendAttempts bounds AppendOp's retries on a concurrent append.
const appendAttempts = 10

// errStale is a failed generation precondition.
var errStale = errors.New("generation precondition failed")

// NewGCS returns the store for profile in bucket under prefix.
func NewGCS(c *storage.Client, bucket, prefix, profile string) *GCS {
	return &GCS{bucket: c.Bucket(bucket), where: "gs://" + path.Join(bucket, prefix), profile: profile,
		state: path.Join(prefix, "state.json"), log: path.Join(prefix, "operator.log")}
}

func (g *GCS) String() string { return g.where }

// get reads an object and its generation (0: no object).
func (g *GCS) get(ctx context.Context, name string) ([]byte, int64, error) {
	r, err := g.bucket.Object(name).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", name, err)
	}
	defer r.Close()
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, 0, fmt.Errorf("read %s: %w", name, err)
	}
	return raw, r.Attrs.Generation, nil
}

// put writes data if the object's generation is still gen (0: no object);
// otherwise errStale. The client retries a write whose outcome it did not
// see, and the retry of a committed write fails its precondition, so a
// failed put rereads: an object that begins with data holds this write.
func (g *GCS) put(ctx context.Context, name string, gen int64, data []byte) error {
	o := g.bucket.Object(name)
	if gen == 0 {
		o = o.If(storage.Conditions{DoesNotExist: true})
	} else {
		o = o.If(storage.Conditions{GenerationMatch: gen})
	}
	w := o.NewWriter(ctx)
	w.ChunkSize = 0 // one request
	_, err := w.Write(data)
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		return nil
	}
	if cur, _, rerr := g.get(ctx, name); rerr == nil && bytes.HasPrefix(cur, data) {
		return nil
	}
	if e := (*googleapi.Error)(nil); errors.As(err, &e) && e.Code == http.StatusPreconditionFailed {
		return errStale
	}
	return fmt.Errorf("write %s: %w", name, err)
}

// Load reads state.json; see Store.Load.
func (g *GCS) Load() (*State, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gcsTimeout)
	defer cancel()
	raw, gen, err := g.get(ctx, g.state)
	if err != nil {
		return nil, err
	}
	if gen == 0 {
		return nil, ErrMissing
	}
	return decode(raw, g.profile)
}

// Save writes st if the object's generation still equals st.Generation, then
// increments st.Generation; see Store.Save.
func (g *GCS) Save(st *State, now time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), gcsTimeout)
	defer cancel()
	raw, gen, err := g.get(ctx, g.state)
	if err != nil {
		return err
	}
	if gen == 0 {
		return fmt.Errorf("%w: reread before save: %v", ErrConflict, ErrMissing)
	}
	cur, err := decode(raw, g.profile)
	if err != nil {
		return fmt.Errorf("%w: reread before save: %v", ErrConflict, err)
	}
	if cur.Generation != st.Generation {
		return fmt.Errorf("%w: object %d, ours %d", ErrConflict, cur.Generation, st.Generation)
	}
	next := *st
	next.Generation++
	next.UpdatedAt = now.UTC()
	data, err := encode(&next)
	if err != nil {
		return err
	}
	if err := g.put(ctx, g.state, gen, data); errors.Is(err, errStale) {
		return fmt.Errorf("%w: object replaced during save", ErrConflict)
	} else if err != nil {
		return err
	}
	st.Generation, st.UpdatedAt = next.Generation, next.UpdatedAt
	return nil
}

// Init creates the first state; see Store.Init.
func (g *GCS) Init(ackBootstrap bool, operator, reason string, now time.Time) (*State, error) {
	st, err := first(g.profile, ackBootstrap, operator, reason, now)
	if err != nil {
		return nil, err
	}
	data, err := encode(st)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gcsTimeout)
	defer cancel()
	if err := g.put(ctx, g.state, 0, data); errors.Is(err, errStale) {
		return nil, ErrExists
	} else if err != nil {
		return nil, err
	}
	return st, nil
}

// AppendOp appends op to operator.log, retrying when another append lands
// first; see Store.AppendOp.
func (g *GCS) AppendOp(op Op, labels []string) error {
	line, err := opLine(op, labels)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), gcsTimeout)
	defer cancel()
	for range appendAttempts {
		log, gen, err := g.get(ctx, g.log)
		if err != nil {
			return err
		}
		if len(log) > 0 && log[len(log)-1] != '\n' {
			log = append(log, '\n')
		}
		if err := g.put(ctx, g.log, gen, append(log, line...)); !errors.Is(err, errStale) {
			return err
		}
		time.Sleep(time.Duration(rand.Int64N(int64(100 * time.Millisecond))))
	}
	return fmt.Errorf("operator.log: %d concurrent appends won, try again", appendAttempts)
}

// ReadOps returns the complete lines of operator.log from offset on; see
// Store.ReadOps.
func (g *GCS) ReadOps(offset int64) ([]Entry, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gcsTimeout)
	defer cancel()
	log, _, err := g.get(ctx, g.log)
	if err != nil {
		return nil, err
	}
	return parseOps(log, offset)
}
