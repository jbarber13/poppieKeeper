package state

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/storage"
	"github.com/googleapis/gax-go/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/option"
)

// fakeGCS serves the subset of GCS the store uses: XML object reads and
// JSON multipart uploads with ifGenerationMatch.
type fakeGCS struct {
	mu   sync.Mutex
	objs map[string]fakeObj
	gen  int64
	// lost: commit the next uploads but answer 503 (a reply lost in transit).
	lost int
	// beforeUpload runs once before the next upload is checked.
	beforeUpload func()
}

type fakeObj struct {
	data []byte
	gen  int64
}

func (f *fakeGCS) set(name string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen++
	f.objs[name] = fakeObj{data: data, gen: f.gen}
}

func (f *fakeGCS) obj(name string) fakeObj {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.objs[name]
}

func (f *fakeGCS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Query().Get("uploadType") == "multipart" {
		f.upload(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "unsupported", http.StatusNotImplemented)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/b1/") // XML read: /bucket/object
	f.mu.Lock()
	o, ok := f.objs[name]
	f.mu.Unlock()
	if !ok {
		http.Error(w, "no such object", http.StatusNotFound)
		return
	}
	w.Header().Set("X-Goog-Generation", strconv.FormatInt(o.gen, 10))
	w.Header().Set("Content-Length", strconv.Itoa(len(o.data)))
	_, _ = w.Write(o.data)
}

func (f *fakeGCS) upload(w http.ResponseWriter, r *http.Request) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	var meta struct{ Name string }
	var data []byte
	for i := range 2 {
		p, err := mr.NextPart()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(p)
		if i == 0 {
			_ = json.Unmarshal(raw, &meta)
		} else {
			data = raw
		}
	}
	f.mu.Lock()
	if hook := f.beforeUpload; hook != nil {
		f.beforeUpload = nil
		f.mu.Unlock()
		hook()
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	if want := r.URL.Query().Get("ifGenerationMatch"); want != "" && want != strconv.FormatInt(f.objs[meta.Name].gen, 10) {
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = w.Write([]byte(`{"error":{"code":412,"message":"conditionNotMet"}}`))
		return
	}
	f.gen++
	f.objs[meta.Name] = fakeObj{data: data, gen: f.gen}
	if f.lost > 0 {
		f.lost--
		http.Error(w, "lost reply", http.StatusServiceUnavailable)
		return
	}
	crc := binary.BigEndian.AppendUint32(nil, crc32.Checksum(data, crc32.MakeTable(crc32.Castagnoli)))
	_ = json.NewEncoder(w).Encode(map[string]string{"bucket": "b1", "name": meta.Name, "generation": strconv.FormatInt(f.gen, 10),
		"metageneration": "1", "size": strconv.Itoa(len(data)), "crc32c": base64.StdEncoding.EncodeToString(crc)})
}

func newFakeGCS(t *testing.T) (*fakeGCS, *GCS) {
	t.Helper()
	f := &fakeGCS{objs: map[string]fakeObj{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := storage.NewClient(context.Background(), option.WithEndpoint(srv.URL+"/storage/v1/"), option.WithoutAuthentication())
	require.NoError(t, err)
	t.Cleanup(func() { c.Close() })
	c.SetRetry(storage.WithBackoff(gax.Backoff{Initial: time.Millisecond, Max: 5 * time.Millisecond}))
	return f, NewGCS(c, "b1", "keeper", "arbitrum-c")
}

// Missing state refuses to run until an acknowledged init creates it, once.
func TestGCSInitCreatesOnce(t *testing.T) {
	f, g := newFakeGCS(t)
	_, err := g.Load()
	require.ErrorIs(t, err, ErrMissing)
	_, err = g.Init(false, "alice", "why", t0)
	require.ErrorContains(t, err, "--ack-bootstrap")
	_, err = g.Load()
	require.ErrorIs(t, err, ErrMissing, "a refused init writes nothing")

	st, err := g.Init(true, "alice", "first start", t0)
	require.NoError(t, err)
	require.Equal(t, uint64(1), st.Generation)
	require.Equal(t, "gs://b1/keeper", g.String())
	before := f.obj("keeper/state.json")
	_, err = g.Init(true, "bob", "again", t0)
	require.ErrorIs(t, err, ErrExists)
	require.Equal(t, before, f.obj("keeper/state.json"), "the second init did not overwrite")

	got, err := g.Load()
	require.NoError(t, err)
	require.Equal(t, "alice", got.Init.Operator)
}

func TestGCSSaveAndConflicts(t *testing.T) {
	f, g := newFakeGCS(t)
	a, err := g.Init(true, "alice", "first start", t0)
	require.NoError(t, err)
	b, err := g.Load()
	require.NoError(t, err)

	a.Name("rAAPL").SkipStreak = 1
	require.NoError(t, g.Save(a, t0.Add(time.Minute)))
	require.Equal(t, uint64(2), a.Generation)
	got, err := g.Load()
	require.NoError(t, err)
	want, _ := json.Marshal(a)
	have, _ := json.Marshal(got)
	require.JSONEq(t, string(want), string(have))

	// A writer on a stale generation is refused.
	b.Name("rAAPL").SkipStreak = 9
	require.ErrorIs(t, g.Save(b, t0), ErrConflict)
	require.Equal(t, uint64(1), b.Generation, "a failed save leaves the generation")

	// The object is replaced between the reread and the write: the
	// precondition refuses the write.
	f.beforeUpload = func() { f.set("keeper/state.json", f.obj("keeper/state.json").data) }
	err = g.Save(got, t0)
	require.ErrorIs(t, err, ErrConflict)
	require.ErrorContains(t, err, "object replaced during save")
	require.Equal(t, uint64(2), got.Generation)
	cur, err := g.Load()
	require.NoError(t, err)
	require.Equal(t, 1, cur.Names["rAAPL"].SkipStreak, "neither stale write landed")
}

func TestGCSLoadFailsClosed(t *testing.T) {
	f, g := newFakeGCS(t)
	st, err := g.Init(true, "alice", "first start", t0)
	require.NoError(t, err)
	for body, want := range map[string]error{
		`{"schema":1,`: ErrCorrupt,
		`{"schema":1,"generation":1,"profile":"arbitrum-c","halted":false}`: ErrCorrupt,
		`{"schema":1,"generation":0,"profile":"arbitrum-c"}`:                ErrCorrupt,
		``: ErrCorrupt,
		`{"schema":2,"generation":1,"profile":"arbitrum-c"}`: ErrSchema,
		`{"schema":1,"generation":1,"profile":"other"}`:      ErrProfile,
	} {
		f.set("keeper/state.json", []byte(body))
		_, err := g.Load()
		require.ErrorIs(t, err, want, body)
		err = g.Save(st, t0)
		require.ErrorIs(t, err, ErrConflict, body)
		require.Equal(t, body, string(f.obj("keeper/state.json").data), "a save never replaces unreadable state")
	}
}

// Concurrent CLI appends all land, once each, in some order.
func TestGCSConcurrentAppends(t *testing.T) {
	_, g := newFakeGCS(t)
	const n = 8
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- g.AppendOp(Op{Op: OpHalt, Operator: "bob", Reason: fmt.Sprint(i), At: t0}, labels)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	entries, err := g.ReadOps(0)
	require.NoError(t, err)
	require.Len(t, entries, n)
	seen := map[string]bool{}
	for _, e := range entries {
		require.NoError(t, e.Err)
		seen[e.Reason] = true
	}
	require.Len(t, seen, n)
	rest, err := g.ReadOps(entries[n-2].End)
	require.NoError(t, err)
	require.Equal(t, []Entry{entries[n-1]}, rest)
	require.ErrorContains(t, g.AppendOp(Op{Op: OpHold, Operator: "bob", Reason: "r", Args: map[string]string{"label": "rNOPE"}}, labels), "not an asset")
}

// A committed write whose reply is lost is retried by the client and fails
// its precondition; the store finds its own bytes and does not report a
// conflict or append twice.
func TestGCSLostReply(t *testing.T) {
	f, g := newFakeGCS(t)
	st, err := g.Init(true, "alice", "first start", t0)
	require.NoError(t, err)
	f.lost = 1
	require.NoError(t, g.Save(st, t0))
	require.Equal(t, uint64(2), st.Generation)
	require.NoError(t, g.Save(st, t0), "the next save is not a false conflict")

	f.lost = 1
	require.NoError(t, g.AppendOp(opBy(OpHalt, nil), labels))
	entries, err := g.ReadOps(0)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

// TestGCSSmoke runs against a real bucket when POPPIE_GCS_SMOKE_BUCKET and
// GOOGLE_APPLICATION_CREDENTIALS are set; it deletes what it wrote.
func TestGCSSmoke(t *testing.T) {
	bucket := os.Getenv("POPPIE_GCS_SMOKE_BUCKET")
	if bucket == "" || os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
		t.Skip("POPPIE_GCS_SMOKE_BUCKET and GOOGLE_APPLICATION_CREDENTIALS not set")
	}
	ctx := context.Background()
	c, err := storage.NewClient(ctx)
	require.NoError(t, err)
	defer c.Close()
	prefix := fmt.Sprintf("smoke/%d", time.Now().UnixNano())
	g := NewGCS(c, bucket, prefix, "arbitrum-c")
	defer func() {
		for _, name := range []string{g.state, g.log} {
			_ = c.Bucket(bucket).Object(name).Delete(ctx)
		}
	}()
	_, err = g.Load()
	require.ErrorIs(t, err, ErrMissing)
	st, err := g.Init(true, "smoke", "POP-124 smoke", time.Now())
	require.NoError(t, err)
	_, err = g.Init(true, "smoke", "again", time.Now())
	require.ErrorIs(t, err, ErrExists)
	stale, err := g.Load()
	require.NoError(t, err)
	require.NoError(t, g.Save(st, time.Now()))
	require.ErrorIs(t, g.Save(stale, time.Now()), ErrConflict)
	require.NoError(t, g.AppendOp(Op{Op: OpHalt, Operator: "smoke", Reason: "r", At: time.Now()}, nil))
	require.NoError(t, g.AppendOp(Op{Op: OpUnhalt, Operator: "smoke", Reason: "r", At: time.Now()}, nil))
	entries, err := g.ReadOps(0)
	require.NoError(t, err)
	require.Len(t, entries, 2)
}
