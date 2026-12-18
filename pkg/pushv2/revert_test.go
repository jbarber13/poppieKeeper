package pushv2

import (
	"errors"
	"fmt"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/oku-trade/poppie/pkg/perrors"
)

type dataErr struct{ data string }

func (e dataErr) Error() string          { return "execution reverted" }
func (e dataErr) ErrorData() interface{} { return e.data }

func TestExtractRevertAddress(t *testing.T) {
	want := common.HexToAddress("0x943bf64d566c32a2bcd41ac92fb63c111cc9de8f")
	word := "000000000000000000000000943bf64d566c32a2bcd41ac92fb63c111cc9de8f"
	cases := map[string]error{
		"anvil text":     errors.New("circuit_breaker: execution reverted: custom error 0x249ffe6a: " + word + "0000000000000000000000000000000000000000000000000000000000000064"),
		"geth hex text":  errors.New("execution reverted: 0x249ffe6a" + word),
		"rpc error data": perrors.New(perrors.KindCircuitBreaker, false, fmt.Errorf("estimate: %w", dataErr{"0x249ffe6a" + word})),
	}
	for name, err := range cases {
		require.Equal(t, want, extractRevertAddress(err), name)
	}
	require.Equal(t, common.Address{}, extractRevertAddress(errors.New("execution reverted")))
	require.True(t, isGuardRevert(perrors.New(perrors.KindCircuitBreaker, false, errors.New("x"))))
	require.False(t, isGuardRevert(perrors.New(perrors.KindRPC, true, errors.New("x"))))
}
