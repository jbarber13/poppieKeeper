package evm

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/chains"
	"github.com/oku-trade/poppie/pkg/secrets"
)

// Module provides the chain Client: a quorum over every configured RPC
// endpoint.
var Module = fx.Module("evm",
	fx.Provide(New),
)

// New resolves the chain's RPC endpoint list (one secret, comma- or
// newline-separated URLs), dials every endpoint, verifies each reports
// the configured chain id, and wraps them in a Quorum client requiring a
// strict majority of the configured endpoints to agree.
//
// Startup is fail-fast: an endpoint on the wrong chain is a configuration
// error, and fewer healthy endpoints than the quorum threshold aborts
// (running below quorum would silently degrade to trusting a minority).
func New(lc fx.Lifecycle, chain chains.Chain, provider secrets.Provider, log *slog.Logger) (Client, error) {
	ctx := context.Background()
	log = log.With(slog.String("component", "evm"))

	raw, err := provider.GetSecret(ctx, chain.RPCURLSecretName)
	if err != nil {
		return nil, fmt.Errorf("resolve rpc urls: %w", err)
	}
	urls := SplitURLs(raw)
	if len(urls) == 0 {
		return nil, fmt.Errorf("secret %s contains no rpc urls", chain.RPCURLSecretName)
	}
	quorum := len(urls)/2 + 1

	var clients []Client
	var endpoints []string
	for i, url := range urls {
		client, err := dialVerified(ctx, url, chain)
		if err != nil {
			// A wrong-chain endpoint is a config error: fail fast rather
			// than treating it as an outage.
			if isWrongChain(err) {
				return nil, fmt.Errorf("rpc endpoint %d: %w", i, sanitizeErr(err))
			}
			log.Warn("rpc endpoint unavailable at startup",
				slog.String("op", "dial"),
				slog.Int("endpoint", i),
				slog.String("error", sanitizeErr(err).Error()),
			)
			continue
		}
		lc.Append(fx.StopHook(client.Close))
		clients = append(clients, client)
		endpoints = append(endpoints, fmt.Sprintf("endpoint-%d", i))
	}
	if len(clients) < quorum {
		return nil, fmt.Errorf("only %d/%d rpc endpoints healthy, quorum requires %d", len(clients), len(urls), quorum)
	}

	log.Info("rpc quorum ready",
		slog.String("op", "dial"),
		slog.Int("endpoints_configured", len(urls)),
		slog.Int("endpoints_healthy", len(clients)),
		slog.Int("quorum", quorum),
		slog.Uint64("chain_id", chain.ChainID),
	)
	if len(urls) == 1 {
		log.Warn("single rpc endpoint configured: no quorum protection",
			slog.String("op", "dial"),
			slog.String("error_kind", "rpc_no_quorum_protection"),
		)
		return clients[0], nil
	}
	return NewQuorum(log, clients, endpoints, len(urls)), nil
}

// SplitURLs parses a comma- and/or newline-separated URL list.
func SplitURLs(raw string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	}) {
		if url := strings.TrimSpace(part); url != "" {
			out = append(out, url)
		}
	}
	return out
}

type wrongChainError struct{ err error }

func (e wrongChainError) Error() string { return e.err.Error() }

func isWrongChain(err error) bool {
	_, ok := err.(wrongChainError)
	return ok
}

func dialVerified(ctx context.Context, url string, chain chains.Chain) (*ethclient.Client, error) {
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := ethclient.DialContext(dialCtx, url)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	chainID, err := client.ChainID(dialCtx)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("query chain id: %w", err)
	}
	if chainID.Uint64() != chain.ChainID {
		client.Close()
		return nil, wrongChainError{fmt.Errorf("reports chain id %d, configured chain %s expects %d",
			chainID.Uint64(), chain.Name, chain.ChainID)}
	}
	return client, nil
}
