package chain

import (
	"context"
	"fmt"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gfx-labs/ghost/abi"

	"github.com/oku-trade/poppie/internal/datastreams"
)

// VerifierVersion is the Data Streams Verifier whose storage layout DON
// reads; a digest served by any other verifier is refused.
const VerifierVersion = "Verifier 2.0.0"

// VerifierConfigsSlot is the Verifier's mapping(bytes32 configDigest =>
// Config) slot. Config's first word packs (from the low byte) a uint32,
// isActive at byte 4 and f at byte 5; its oracles mapping(address =>
// Signer{uint8 index, Role role}) is the next slot, role Signer = 1.
const VerifierConfigsSlot = 2

var (
	sigGetVerifier    = abi.SIG("getVerifier", abi.BYTES32)
	sigTypeAndVersion = abi.SIG("typeAndVersion")
)

// DON reads Data Streams DON configs (implements datastreams.DONSource):
// the VerifierProxy names the Verifier of a config digest; the Verifier's
// storage holds the config's f, whether it is active and its signer set.
// The proxy entry and the config word (written by setConfig, activation and
// deactivation) are read at every call; signers found are cached per digest
// while the verifier and the config word are unchanged.
type DON struct {
	c     *Client
	proxy common.Address

	mu      sync.Mutex
	version map[common.Address]bool // verifiers checked to be VerifierVersion
	cache   map[common.Hash]donEntry
}

type donEntry struct {
	verifier common.Address
	word     common.Hash
	signer   map[common.Address]bool
}

// NewDON reads configs through the VerifierProxy at proxy.
func NewDON(c *Client, proxy common.Address) *DON {
	return &DON{c: c, proxy: proxy, version: map[common.Address]bool{}, cache: map[common.Hash]donEntry{}}
}

// DON implements datastreams.DONSource.
func (d *DON) DON(ctx context.Context, block, digest common.Hash, addrs []common.Address) (datastreams.DON, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out, err := d.c.CallAt(ctx, ethereum.CallMsg{To: &d.proxy, Data: append(sigGetVerifier.Fn(), digest[:]...)}, block)
	if err != nil {
		return datastreams.DON{}, fmt.Errorf("verifier proxy getVerifier: %w", err)
	}
	v, err := abi.NewDecoder(out).Address()
	if err != nil {
		return datastreams.DON{}, fmt.Errorf("verifier proxy getVerifier: %w", err)
	}
	if v == (common.Address{}) {
		return datastreams.DON{}, fmt.Errorf("no verifier for the config digest at the verifier proxy")
	}
	if !d.version[v] {
		out, err := d.c.CallAt(ctx, ethereum.CallMsg{To: &v, Data: sigTypeAndVersion.Fn()}, block)
		if err != nil {
			return datastreams.DON{}, fmt.Errorf("verifier %s typeAndVersion: %w", v.Hex(), err)
		}
		s, err := abi.NewDecoder(out).DString()
		if err != nil || s != VerifierVersion {
			return datastreams.DON{}, fmt.Errorf("verifier %s is %q, want %q", v.Hex(), s, VerifierVersion)
		}
		d.version[v] = true
	}
	base := mapSlot(digest, big.NewInt(VerifierConfigsSlot))
	word, err := d.c.StorageAt(ctx, v, common.BigToHash(base), block)
	if err != nil {
		return datastreams.DON{}, fmt.Errorf("verifier %s config: %w", v.Hex(), err)
	}
	active, f := word[31-4] != 0, int(word[31-5])
	if word == (common.Hash{}) {
		return datastreams.DON{}, fmt.Errorf("verifier %s has no config for the digest", v.Hex())
	}
	if !active || f == 0 {
		return datastreams.DON{}, fmt.Errorf("verifier %s config inactive (active %v, f %d)", v.Hex(), active, f)
	}
	e, ok := d.cache[digest]
	if !ok || e.verifier != v || e.word != word {
		e = donEntry{verifier: v, word: word, signer: map[common.Address]bool{}}
		d.cache[digest] = e
	}
	oracles := new(big.Int).Add(base, big.NewInt(1))
	don := datastreams.DON{F: f, Signers: map[common.Address]bool{}}
	for _, a := range addrs {
		if !e.signer[a] {
			w, err := d.c.StorageAt(ctx, v, common.BigToHash(mapSlot(common.BytesToHash(a[:]), oracles)), block)
			if err != nil {
				return datastreams.DON{}, fmt.Errorf("verifier %s signer %s: %w", v.Hex(), a.Hex(), err)
			}
			if w[31-1] == 1 { // only signers are cached: a tampered report recovers random addresses
				e.signer[a] = true
			}
		}
		don.Signers[a] = e.signer[a]
	}
	return don, nil
}

// mapSlot is the storage slot of key in a mapping at slot.
func mapSlot(key common.Hash, slot *big.Int) *big.Int {
	return new(big.Int).SetBytes(crypto.Keccak256(key[:], common.BigToHash(slot).Bytes()))
}

var _ datastreams.DONSource = (*DON)(nil)
