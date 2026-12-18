package chain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/gfx-labs/ghost/abi"
)

// oracleError is one custom error of the oracle ABI. With asset set, its
// first argument is the asset address; nums is the count of uint256
// arguments after it.
type oracleError struct {
	name  string
	asset bool
	nums  int
}

var oracleErrors = oracleErrorTable()

func oracleErrorTable() map[[4]byte]oracleError {
	out := map[[4]byte]oracleError{}
	for _, e := range []struct {
		oracleError
		args []abi.TypeName
	}{
		{oracleError{"ZeroAddress", false, 0}, nil},
		{oracleError{"LengthMismatch", false, 0}, nil},
		{oracleError{"InvalidConfig", false, 0}, nil},
		{oracleError{"InvalidPrice", false, 0}, nil},
		{oracleError{"PriceNotInitialized", false, 0}, nil},
		{oracleError{"StalePrice", false, 0}, nil},
		{oracleError{"OnlyAdmin", false, 0}, nil},
		{oracleError{"OnlyKeeper", false, 0}, nil},
		{oracleError{"OnlyKeeperOrAdmin", false, 0}, nil},
		{oracleError{"NoPendingAdmin", false, 0}, nil},
		{oracleError{"NotPendingAdmin", false, 0}, nil},
		{oracleError{"AssetNotConfigured", true, 0}, []abi.TypeName{abi.ADDRESS}},
		{oracleError{"AssetAlreadyConfigured", true, 0}, []abi.TypeName{abi.ADDRESS}},
		{oracleError{"AssetIsPaused", true, 0}, []abi.TypeName{abi.ADDRESS}},
		{oracleError{"AssetAlreadyPaused", true, 0}, []abi.TypeName{abi.ADDRESS}},
		{oracleError{"CircuitBreakerTriggered", true, 2}, []abi.TypeName{abi.ADDRESS, abi.UINT256, abi.UINT256}},
		{oracleError{"CumulativeDeviationExceeded", true, 2}, []abi.TypeName{abi.ADDRESS, abi.UINT256, abi.UINT256}},
	} {
		out[abi.SIG(e.name, e.args...).Selector()] = e.oracleError
	}
	return out
}

var (
	selErrorString = [4]byte{0x08, 0xc3, 0x79, 0xa0} // Error(string)
	selPanic       = [4]byte{0x4e, 0x48, 0x7b, 0x71} // Panic(uint256)
)

// RevertError is a call or gas estimate that reverted. Name is the decoded
// custom error ("" when the selector is unknown or there is no data); Asset
// is set when the error names one.
type RevertError struct {
	Name   string
	Asset  common.Address
	Args   []*big.Int
	Reason string // Error(string) message
	Data   []byte
}

func (e *RevertError) Error() string {
	switch {
	case e.Name == "" && len(e.Data) == 0:
		return "execution reverted"
	case e.Name == "":
		return "execution reverted: unknown error 0x" + hex.EncodeToString(e.Data[:min(4, len(e.Data))])
	case e.Reason != "":
		return fmt.Sprintf("execution reverted: %s(%q)", e.Name, e.Reason)
	}
	var args []string
	if e.Asset != (common.Address{}) {
		args = append(args, e.Asset.Hex())
	}
	for _, a := range e.Args {
		args = append(args, a.String())
	}
	return fmt.Sprintf("execution reverted: %s(%s)", e.Name, strings.Join(args, ", "))
}

// HasAsset reports whether the error names an asset.
func (e *RevertError) HasAsset() bool { return e.Asset != (common.Address{}) }

// DecodeRevert decodes revert data by 4-byte selector against the oracle ABI.
func DecodeRevert(data []byte) *RevertError {
	e := &RevertError{Data: data}
	if len(data) < 4 {
		return e
	}
	sel := [4]byte(data[:4])
	d := abi.NewDecoder(data[4:])
	switch sel {
	case selErrorString:
		if s, err := d.DString(); err == nil {
			e.Name, e.Reason = "Error", s
		}
		return e
	case selPanic:
		if v, err := d.BigInt(); err == nil {
			e.Name, e.Args = "Panic", []*big.Int{v}
		}
		return e
	}
	oe, ok := oracleErrors[sel]
	if !ok {
		return e
	}
	if oe.asset {
		a, err := d.Address()
		if err != nil {
			return e
		}
		e.Asset = a
	}
	for range oe.nums {
		v, err := d.Uint256()
		if err != nil {
			return &RevertError{Data: data}
		}
		e.Args = append(e.Args, v.ToBig())
	}
	e.Name = oe.name
	return e
}

// revertOf returns the RevertError in an RPC error, or nil when err is not a
// revert. Nodes report a revert as error code 3 with the data, or as an
// "execution reverted" message without it.
func revertOf(err error) *RevertError {
	var de rpc.DataError
	if errors.As(err, &de) {
		if s, ok := de.ErrorData().(string); ok {
			if b, derr := hexutil.Decode(s); derr == nil {
				return DecodeRevert(b)
			}
		}
	}
	var re rpc.Error
	if errors.As(err, &re) && (re.ErrorCode() == 3 || strings.HasPrefix(re.Error(), "execution reverted")) {
		return &RevertError{}
	}
	return nil
}
