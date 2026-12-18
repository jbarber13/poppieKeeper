package signer

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// LocalModule provides a GasSigner backed by a raw private key from the
// POPPIE_PRIVATE_KEY environment variable. Dev only.
var LocalModule = fx.Module("signer-local",
	fx.Provide(NewLocalFromEnv),
)

// LocalSigner signs with an in-memory private key.
type LocalSigner struct {
	key  *ecdsa.PrivateKey
	addr common.Address
}

// NewLocalFromEnv reads POPPIE_PRIVATE_KEY (hex, with or without 0x).
func NewLocalFromEnv(log *slog.Logger) (GasSigner, error) {
	raw := strings.TrimPrefix(os.Getenv("POPPIE_PRIVATE_KEY"), "0x")
	if raw == "" {
		return nil, fmt.Errorf("POPPIE_PRIVATE_KEY is required for the local signer")
	}
	s, err := NewLocal(raw)
	if err != nil {
		return nil, err
	}
	log.Info("local signer ready",
		slog.String("component", "signer"),
		slog.String("keeper", s.Address().Hex()),
	)
	return s, nil
}

// NewLocal constructs a LocalSigner from a hex private key.
func NewLocal(hexKey string) (*LocalSigner, error) {
	key, err := crypto.HexToECDSA(strings.TrimPrefix(hexKey, "0x"))
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	return &LocalSigner{key: key, addr: crypto.PubkeyToAddress(key.PublicKey)}, nil
}

func (s *LocalSigner) Address() common.Address { return s.addr }

func (s *LocalSigner) SignTx(_ context.Context, tx *types.Transaction, chainID *big.Int) (*types.Transaction, error) {
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(chainID), s.key)
	if err != nil {
		return nil, perrors.New(perrors.KindSigner, true, err)
	}
	return signed, nil
}
