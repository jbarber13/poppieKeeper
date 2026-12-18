package secrets

import (
	"context"
	"fmt"
	"os"
	"strings"

	"go.uber.org/fx"
)

// EnvModule provides a Provider backed by environment variables. Dev only.
var EnvModule = fx.Module("secrets-env",
	fx.Provide(func() Provider { return EnvProvider{} }),
)

// EnvProvider maps secret names to environment variables: the name is
// upper-cased and dashes become underscores (e.g. "poppie-rpc-url-ethereum"
// reads POPPIE_RPC_URL_ETHEREUM).
type EnvProvider struct{}

func (EnvProvider) GetSecret(_ context.Context, name string) (string, error) {
	key := strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	v := os.Getenv(key)
	if v == "" {
		return "", fmt.Errorf("secret %q: environment variable %s is not set", name, key)
	}
	return v, nil
}
