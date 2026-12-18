// Package nonce tracks the keeper account nonce locally, re-syncing from
// the chain on demand. At one push per interval collisions are unlikely;
// local tracking plus Reset-on-error covers rapid in-process retries.
package oracle

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/ethereum/go-ethereum/common"

	"github.com/oku-trade/poppie/pkg/evm"
	"github.com/oku-trade/poppie/pkg/perrors"
	"github.com/oku-trade/poppie/pkg/signer"
)

// NonceManager hands out nonces for the keeper account.
type NonceManager struct {
	mu     sync.Mutex
	client evm.Client
	addr   common.Address
	next   uint64
	synced bool
	log    *slog.Logger
}

// NewNonceManager constructs a NonceManager for the signer's address.
func NewNonceManager(log *slog.Logger, client evm.Client, s signer.GasSigner) *NonceManager {
	return &NonceManager{
		client: client,
		addr:   s.Address(),
		log:    log.With(slog.String("component", "nonce")),
	}
}

// Next returns the nonce for the next transaction, syncing from the chain
// (pending count) on first use or after Reset.
func (m *NonceManager) Next(ctx context.Context) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.synced {
		n, err := m.client.PendingNonceAt(ctx, m.addr)
		if err != nil {
			return 0, perrors.New(perrors.KindNonce, true, fmt.Errorf("pending nonce: %w", err))
		}
		m.log.DebugContext(ctx, "nonce synced from chain",
			slog.String("op", "nonce_sync"),
			slog.String("keeper", m.addr.Hex()),
			slog.Uint64("nonce", n),
		)
		m.next = n
		m.synced = true
	}
	return m.next, nil
}

// OnSent records that a transaction with the current nonce was accepted by
// the node.
func (m *NonceManager) OnSent() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.next++
}

// Reset drops local state so the next call re-syncs from the chain. Call
// after any send error that could leave the local nonce wrong.
func (m *NonceManager) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.log.Info("nonce state reset, will re-sync from chain",
		slog.String("op", "nonce_reset"),
		slog.String("keeper", m.addr.Hex()),
	)
	m.synced = false
}
