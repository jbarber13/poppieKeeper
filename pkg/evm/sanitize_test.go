package evm

import (
	"errors"
	"testing"

	"github.com/ethereum/go-ethereum"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// go-ethereum puts the full endpoint URL in transport errors, and RPC
// URLs come from Secret Manager with the API key in the path. Those
// errors are logged and were forwarded to Discord verbatim, publishing
// live credentials.
func TestSanitizeErrStripsRPCKeys(t *testing.T) {
	// fake key with the shape of a provider key
	err := errors.New(`Post "https://rpc.ankr.com/bsc/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": context deadline exceeded`)

	got := sanitizeErr(err).Error()

	assert.NotContains(t, got, "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	assert.Contains(t, got, "rpc.ankr.com", "host identifies the failing endpoint and must survive")
	assert.Contains(t, got, "context deadline exceeded", "failure reason must survive")
}

func TestSanitizeErrAllProviders(t *testing.T) {
	for _, tc := range []struct{ name, url, secret string }{
		{"ankr", "https://rpc.ankr.com/bsc/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{"quiknode", "https://fake-example-domain.bsc.quiknode.pro/0123456789abcdef0123456789abcdef01234567/", "0123456789abcdef0123456789abcdef01234567"},
		{"alchemy", "https://bnb-mainnet.g.alchemy.com/v2/-FakeKey_0123456789Zz", "-FakeKey_0123456789Zz"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sanitizeErr(errors.New(`Post "` + tc.url + `": timeout`)).Error()
			assert.NotContains(t, got, tc.secret)
			assert.Contains(t, got, "<redacted>")
		})
	}
}

// Public endpoints have no credential and must pass through untouched,
// so operators still see exactly which host failed.
func TestSanitizeErrLeavesPublicEndpoints(t *testing.T) {
	err := errors.New(`Post "https://bsc-dataseed.binance.org": connection refused`)
	assert.Equal(t, err.Error(), sanitizeErr(err).Error())
}

func TestSanitizeErrNil(t *testing.T) {
	assert.NoError(t, sanitizeErr(nil))
}

// Quorum failures join several endpoint errors; every one must be clean.
func TestQuorumErrorsAreSanitized(t *testing.T) {
	boom := errors.New(`Post "https://rpc.ankr.com/bsc/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef": context deadline exceeded`)
	q := quorumOf(&stub{callErr: boom}, &stub{callErr: boom}, &stub{callErr: boom})

	_, err := q.CallContract(ctx, ethereum.CallMsg{}, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"credentials must not survive into the joined quorum error")
	assert.Contains(t, err.Error(), "rpc.ankr.com")
}
