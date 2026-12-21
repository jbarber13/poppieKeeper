package datastreams

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// DON is a config digest's DON as recorded on chain: its fault tolerance
// and which of the addresses asked about are its signers.
type DON struct {
	F       int
	Signers map[common.Address]bool
}

// DONSource reads the DON of an active config digest at a block. It fails
// when the digest has no active config or the config cannot be read.
type DONSource interface {
	DON(ctx context.Context, block, digest common.Hash, addrs []common.Address) (DON, error)
}

// proof is a report's DON signatures, as the Verifier contract checks them.
type proof struct {
	digest common.Hash // reportContext[0]
	hash   common.Hash // keccak256(keccak256(blob) || reportContext): what the DON signs
	rs, ss []byte      // packed 32-byte words
	vs     [32]byte    // byte i is signature i's recovery id
}

// dynamic returns the dynamic field whose offset is head word i, holding
// elements of size elem.
func dynamic(data []byte, i int, elem uint64) ([]byte, error) {
	off := new(big.Int).SetBytes(data[i*32 : (i+1)*32])
	if !off.IsUint64() || off.Uint64() > uint64(len(data))-32 {
		return nil, fmt.Errorf("offset out of range: %s", off)
	}
	o := off.Uint64()
	n := new(big.Int).SetBytes(data[o : o+32])
	start := o + 32
	if !n.IsUint64() || n.Uint64() > (uint64(len(data))-start)/elem {
		return nil, fmt.Errorf("data out of range: start=%d len=%s total=%d", start, n, len(data))
	}
	return data[start : start+n.Uint64()*elem], nil
}

func newProof(data, blob []byte) (*proof, error) {
	rs, err := dynamic(data, 4, 32)
	if err != nil {
		return nil, fmt.Errorf("report rs: %w", err)
	}
	ss, err := dynamic(data, 5, 32)
	if err != nil {
		return nil, fmt.Errorf("report ss: %w", err)
	}
	p := &proof{digest: common.BytesToHash(data[:32]), rs: rs, ss: ss}
	copy(p.vs[:], data[192:224])
	p.hash = crypto.Keccak256Hash(crypto.Keccak256(blob), data[:96])
	return p, nil
}

// signers recovers the address behind each signature.
func (p *proof) signers() ([]common.Address, error) {
	if len(p.rs) != len(p.ss) {
		return nil, fmt.Errorf("%d r values, %d s values", len(p.rs)/32, len(p.ss)/32)
	}
	n := len(p.rs) / 32
	if n > len(p.vs) {
		return nil, fmt.Errorf("%d signatures, at most %d", n, len(p.vs))
	}
	out := make([]common.Address, n)
	for i := range n {
		if p.vs[i] > 1 {
			return nil, fmt.Errorf("signature %d: recovery id %d", i, p.vs[i])
		}
		sig := append(append(slices.Clone(p.rs[i*32:(i+1)*32]), p.ss[i*32:(i+1)*32]...), p.vs[i])
		pub, err := crypto.SigToPub(p.hash[:], sig)
		if err != nil {
			return nil, fmt.Errorf("signature %d: %w", i, err)
		}
		out[i] = crypto.PubkeyToAddress(*pub)
	}
	return out, nil
}

// checkDON applies the Verifier's rule: exactly f+1 signatures, by distinct
// signers of the config.
func checkDON(signers []common.Address, don DON) error {
	if len(signers) != don.F+1 {
		return fmt.Errorf("%d signatures, want f+1 = %d", len(signers), don.F+1)
	}
	seen := map[common.Address]bool{}
	for i, s := range signers {
		if seen[s] {
			return fmt.Errorf("signature %d: duplicate signer %s", i, s.Hex())
		}
		seen[s] = true
		if !don.Signers[s] {
			return fmt.Errorf("signature %d: %s is not a signer of the config", i, s.Hex())
		}
	}
	return nil
}

// errNoProof is a report without the signatures Decode parses.
var errNoProof = errors.New("report carries no DON signatures")

// Verify checks the DON signatures of every ok result against the DON of
// its config digest read from src at block. A result that fails, or whose
// DON cannot be read, becomes unverified (no report).
func Verify(ctx context.Context, results map[string]Result, src DONSource, block common.Hash) {
	type item struct {
		id      string
		signers []common.Address
	}
	fail := func(id string, err error) {
		results[id] = Result{Status: StatusUnverified, Detail: "DON signatures: " + err.Error()}
	}
	byDigest := map[common.Hash][]item{}
	for id, r := range results {
		if r.Status != StatusOK {
			continue
		}
		if r.Report.proof == nil {
			fail(id, errNoProof)
			continue
		}
		s, err := r.Report.proof.signers()
		if err != nil {
			fail(id, err)
			continue
		}
		byDigest[r.Report.proof.digest] = append(byDigest[r.Report.proof.digest], item{id, s})
	}
	digests := make([]common.Hash, 0, len(byDigest))
	for d := range byDigest {
		digests = append(digests, d)
	}
	slices.SortFunc(digests, func(a, b common.Hash) int { return bytes.Compare(a[:], b[:]) })
	for _, d := range digests {
		var addrs []common.Address
		for _, it := range byDigest[d] {
			for _, s := range it.signers {
				if !slices.Contains(addrs, s) {
					addrs = append(addrs, s)
				}
			}
		}
		slices.SortFunc(addrs, func(a, b common.Address) int { return bytes.Compare(a[:], b[:]) })
		don, err := src.DON(ctx, block, d, addrs)
		for _, it := range byDigest[d] {
			e := err
			if e == nil {
				e = checkDON(it.signers, don)
			}
			if e != nil {
				fail(it.id, fmt.Errorf("config %s: %w", d.Hex(), e))
			}
		}
	}
}
