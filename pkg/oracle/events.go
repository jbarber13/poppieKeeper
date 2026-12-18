package oracle

import (
	"context"
	"fmt"
	"log/slog"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/oku-trade/poppie/pkg/perrors"
)

// event topic0 hashes for the events we monitor (post-audit contract)
var (
	topicAdminTransferStarted = crypto.Keccak256Hash([]byte("AdminTransferStarted(address,address)"))
	topicAdminTransferred     = crypto.Keccak256Hash([]byte("AdminTransferred(address,address)"))
	topicKeeperUpdated        = crypto.Keccak256Hash([]byte("KeeperUpdated(address,address)"))
	topicMaxPriceAgeUpdated   = crypto.Keccak256Hash([]byte("MaxPriceAgeUpdated(uint256,uint256)"))
	topicAnchorWindowUpdated  = crypto.Keccak256Hash([]byte("AnchorWindowUpdated(uint256,uint256)"))
	topicAssetPaused          = crypto.Keccak256Hash([]byte("AssetPaused(address)"))
	topicAssetUnpaused        = crypto.Keccak256Hash([]byte("AssetUnpaused(address)"))
	topicAssetThresholds      = crypto.Keccak256Hash([]byte("AssetThresholdsUpdated(address,uint16,uint16)"))
	topicAdminPriceForced     = crypto.Keccak256Hash([]byte("AdminPriceForced(address,uint128)"))
	topicAnchorRotated        = crypto.Keccak256Hash([]byte("AnchorRotated(address,uint128,uint128,uint40)"))
)

var monitoredTopics = []common.Hash{
	topicAdminTransferStarted,
	topicAdminTransferred,
	topicKeeperUpdated,
	topicMaxPriceAgeUpdated,
	topicAnchorWindowUpdated,
	topicAssetPaused,
	topicAssetUnpaused,
	topicAssetThresholds,
	topicAdminPriceForced,
	topicAnchorRotated,
}

// OracleEvent is a decoded on-chain event from the oracle contract.
type OracleEvent struct {
	Name        string
	Block       uint64
	TxHash      common.Hash
	Severity    string // "critical", "warning", "info"
	Description string
}

const (
	// defaultLookback caps the first scan when no cursor exists yet.
	// BSC produces ~0.45s blocks (measured 2026-10), so this is roughly
	// a 30 minute window, matching the monitor's schedule.
	defaultLookback = 4000

	// chunkSize bounds one eth_getLogs range. A single unbounded request
	// over a multi-thousand-block gap is the slowest call the monitor
	// makes and was exceeding the run deadline; chunking keeps each
	// request cheap and lets the caller keep partial progress.
	chunkSize = 500

	// chunkTimeout bounds one eth_getLogs call. Without a per-call bound
	// every request shares the whole run deadline, so one slow endpoint
	// consumed the entire budget and the failure was reported against
	// whichever endpoint happened to be tried last.
	//
	// Kept small deliberately: a normal chunk answers in well under a
	// second, so this only trips on a genuinely stuck endpoint. The scan
	// also stops early once the caller's deadline is close (see below),
	// so worst-case chunk count cannot overrun the run budget.
	chunkTimeout = 4 * time.Second

	// deadlineHeadroom stops the scan while enough of the run budget
	// remains to persist the cursor and finish reporting. Without this a
	// long scan could consume the whole budget and lose its progress.
	deadlineHeadroom = 8 * time.Second
)

// GetRecentEvents fetches oracle contract events from fromBlock to head,
// scanning in bounded chunks.
//
// The returned block number is the highest block actually scanned, so a
// partial failure still lets the caller persist progress. On error it
// returns the events found so far together with that block number, which
// prevents a failed run from forcing the next run to rescan the same
// range (previously each failure grew the range and made the next
// failure more likely).
func (r *Reader) GetRecentEvents(ctx context.Context, fromBlock uint64) ([]OracleEvent, uint64, error) {
	headCtx, cancelHead := context.WithTimeout(ctx, chunkTimeout)
	head, err := r.client.HeaderByNumber(headCtx, nil)
	cancelHead()
	if err != nil {
		return nil, 0, perrors.New(perrors.KindRPC, true, fmt.Errorf("get head block: %w", err))
	}
	headNum := head.Number.Uint64()

	if fromBlock == 0 {
		if headNum > defaultLookback {
			fromBlock = headNum - defaultLookback
		}
	}
	if fromBlock > headNum {
		return nil, headNum, nil
	}

	r.log.DebugContext(ctx, "fetching oracle events",
		slog.String("op", "get_events"),
		slog.Uint64("from_block", fromBlock),
		slog.Uint64("to_block", headNum),
		slog.Uint64("chunk_size", chunkSize),
	)

	var events []OracleEvent
	// scanned is the highest block confirmed scanned. Start below
	// fromBlock so a failure on the very first chunk reports no progress.
	// Guard against underflow when fromBlock is 0 (chain shorter than the
	// default lookback, which happens in tests and on fresh devnets).
	var scanned uint64
	if fromBlock > 0 {
		scanned = fromBlock - 1
	}
	for start := fromBlock; start <= headNum; start += chunkSize {
		// Stop while there is still budget to save the cursor. Returning
		// partial progress without an error is correct: the blocks up to
		// `scanned` were fully scanned, and the next run resumes from
		// there instead of rescanning.
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < deadlineHeadroom {
			r.log.InfoContext(ctx, "stopping event scan early to preserve progress",
				slog.String("op", "get_events"),
				slog.Uint64("scanned_through", scanned),
				slog.Uint64("head_block", headNum),
			)
			return events, scanned, nil
		}

		end := start + chunkSize - 1
		if end > headNum {
			end = headNum
		}

		chunkCtx, cancel := context.WithTimeout(ctx, chunkTimeout)
		logs, err := r.client.FilterLogs(chunkCtx, ethereum.FilterQuery{
			FromBlock: new(big.Int).SetUint64(start),
			ToBlock:   new(big.Int).SetUint64(end),
			Addresses: []common.Address{r.oracle},
			Topics:    [][]common.Hash{monitoredTopics},
		})
		cancel()
		if err != nil {
			// Return partial progress so the cursor can advance past the
			// chunks that did succeed.
			return events, scanned, perrors.New(perrors.KindRPC, true,
				fmt.Errorf("filter logs [%d,%d]: %w", start, end, err))
		}

		for _, l := range logs {
			if len(l.Topics) == 0 {
				continue
			}
			if e := decodeEvent(l); e != nil {
				events = append(events, *e)
			}
		}
		scanned = end
	}

	r.log.DebugContext(ctx, "oracle events fetched",
		slog.String("op", "get_events"),
		slog.Int("events", len(events)),
		slog.Uint64("blocks_scanned", headNum-fromBlock),
	)
	return events, headNum, nil
}

func decodeEvent(l types.Log) *OracleEvent {
	topic := l.Topics[0]
	e := &OracleEvent{
		Block:  l.BlockNumber,
		TxHash: l.TxHash,
	}

	switch topic {
	case topicAdminTransferStarted:
		e.Name = "AdminTransferStarted"
		e.Severity = "critical"
		e.Description = fmt.Sprintf("admin transfer initiated: %s → %s", topicAddr(l, 1), topicAddr(l, 2))

	case topicAdminTransferred:
		e.Name = "AdminTransferred"
		e.Severity = "critical"
		e.Description = fmt.Sprintf("admin transferred: %s → %s", topicAddr(l, 1), topicAddr(l, 2))

	case topicKeeperUpdated:
		e.Name = "KeeperUpdated"
		e.Severity = "critical"
		e.Description = fmt.Sprintf("keeper changed: %s → %s — if unexpected, oracle may be compromised", topicAddr(l, 1), topicAddr(l, 2))

	case topicMaxPriceAgeUpdated:
		e.Name = "MaxPriceAgeUpdated"
		e.Severity = "warning"
		e.Description = "maxPriceAge changed"

	case topicAnchorWindowUpdated:
		e.Name = "AnchorWindowUpdated"
		e.Severity = "warning"
		e.Description = "anchorWindow changed"

	case topicAssetPaused:
		e.Name = "AssetPaused"
		e.Severity = "warning"
		e.Description = fmt.Sprintf("asset %s paused", topicAddr(l, 1))

	case topicAssetUnpaused:
		e.Name = "AssetUnpaused"
		e.Severity = "info"
		e.Description = fmt.Sprintf("asset %s unpaused", topicAddr(l, 1))

	case topicAssetThresholds:
		e.Name = "AssetThresholdsUpdated"
		e.Severity = "warning"
		e.Description = fmt.Sprintf("guard thresholds changed for %s", topicAddr(l, 1))

	case topicAdminPriceForced:
		e.Name = "AdminPriceForced"
		e.Severity = "warning"
		e.Description = fmt.Sprintf("admin force-pushed price for %s", topicAddr(l, 1))

	case topicAnchorRotated:
		e.Name = "AnchorRotated"
		e.Severity = "info"
		e.Description = fmt.Sprintf("anchor rotated for %s", topicAddr(l, 1))

	default:
		return nil
	}
	return e
}

func topicAddr(l types.Log, idx int) common.Address {
	if idx >= len(l.Topics) {
		return common.Address{}
	}
	return common.HexToAddress(l.Topics[idx].Hex())
}
