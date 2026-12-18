package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"cloud.google.com/go/storage"
)

// onchainCursor tracks the last scanned block per chain in GCS so we
// only report new events and never re-alert on the same event.
type onchainCursor struct {
	LastBlock uint64 `json:"last_block"`
}

const (
	// cursor object path in GCS. The monitor SA's IAM condition in
	// infra/main.go scopes write access to this prefix.
	cursorPrefix = "monitor/event-cursor/"
)

// checkOnchainEvents fetches new oracle contract events since the last
// scan and reports security-relevant changes (admin/keeper/pause/config).
func (r *Runner) checkOnchainEvents(ctx context.Context) []Finding {
	if r.opsBucket == nil {
		return nil // no GCS bucket configured
	}

	cursorPath := cursorPrefix + r.chain.Name + ".json"

	// load cursor
	cursor, err := r.loadCursor(ctx, cursorPath)
	if err != nil {
		r.log.WarnContext(ctx, "failed to load event cursor, using default lookback",
			slog.String("op", "onchain_events"),
			slog.String("error", err.Error()),
		)
	}

	// determine from-block
	var fromBlock uint64
	if cursor.LastBlock > 0 {
		fromBlock = cursor.LastBlock + 1
	}

	// fetch events
	events, headBlock, err := r.reader.GetRecentEvents(ctx, fromBlock)
	// Persist progress before handling the error: GetRecentEvents scans in
	// chunks and reports the highest block it actually scanned, so a
	// partial failure still advances the cursor. Without this, a failed
	// run rescanned the same range next time, the range grew every
	// interval, and the failure became self-reinforcing.
	if headBlock > cursor.LastBlock {
		cursor.LastBlock = headBlock
		if saveErr := r.saveCursor(ctx, cursorPath, cursor); saveErr != nil {
			r.log.WarnContext(ctx, "failed to save event cursor",
				slog.String("op", "onchain_events"),
				slog.String("error", saveErr.Error()),
			)
		}
	}
	if err != nil {
		return []Finding{{
			Check:    "onchain_events",
			Severity: SeverityError,
			Message:  fmt.Sprintf("failed to fetch oracle events: %v", err),
		}}
	}

	if len(events) == 0 {
		return nil
	}

	// convert events to findings
	var findings []Finding
	for _, e := range events {
		sev := SeverityWarning
		if e.Severity == "critical" {
			sev = SeverityError
		}
		findings = append(findings, Finding{
			Check:    "onchain_event",
			Severity: sev,
			Message:  fmt.Sprintf("[block %d] %s: %s (tx: %s)", e.Block, e.Name, e.Description, e.TxHash.Hex()[:18]),
		})
		r.log.WarnContext(ctx, "oracle contract event detected",
			slog.String("op", "onchain_events"),
			slog.String("event", e.Name),
			slog.String("severity", e.Severity),
			slog.Uint64("block", e.Block),
			slog.String("tx_hash", e.TxHash.Hex()),
			slog.String("description", e.Description),
		)
	}
	return findings
}

func (r *Runner) loadCursor(ctx context.Context, path string) (onchainCursor, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	reader, err := r.opsBucket.Object(path).NewReader(ctx)
	if err != nil {
		if err == storage.ErrObjectNotExist {
			return onchainCursor{}, nil
		}
		return onchainCursor{}, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return onchainCursor{}, err
	}
	var c onchainCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return onchainCursor{}, err
	}
	return c, nil
}

// saveCursor persists the scan cursor.
//
// It deliberately detaches from the caller's context. The cursor is saved
// on the error path too, and that error is usually the run deadline
// expiring; a derived context would already be cancelled and the save
// would fail exactly when persisting progress matters most. Only the
// cancellation is dropped, not the deadline: the write still gets its own
// 5s bound. The one-shot job exits right after Run returns, and this
// write is what stops a failed run from rescanning the same range.
func (r *Runner) saveCursor(ctx context.Context, path string, cursor onchainCursor) error {
	data, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	writer := r.opsBucket.Object(path).NewWriter(ctx)
	writer.ContentType = "application/json"
	if _, err := writer.Write(data); err != nil {
		writer.Close()
		return err
	}
	return writer.Close()
}
