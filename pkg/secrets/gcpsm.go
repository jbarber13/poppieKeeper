package secrets

import (
	"context"
	"fmt"

	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"go.uber.org/fx"

	"github.com/oku-trade/poppie/pkg/config"
)

// GCPModule provides a Provider backed by GCP Secret Manager.
var GCPModule = fx.Module("secrets-gcp",
	fx.Provide(NewGCPProvider),
)

// GCPProvider reads secrets from GCP Secret Manager, resolving short names
// to projects/<project>/secrets/<name>/versions/latest.
type GCPProvider struct {
	client  *secretmanager.Client
	project string
}

// NewGCPProvider constructs the provider and closes the underlying client
// on shutdown.
func NewGCPProvider(lc fx.Lifecycle, cfg *config.Config) (Provider, error) {
	if cfg.GCPProject == "" {
		return nil, fmt.Errorf("POPPIE_GCP_PROJECT is required for GCP Secret Manager")
	}
	client, err := secretmanager.NewClient(context.Background())
	if err != nil {
		return nil, fmt.Errorf("secret manager client: %w", err)
	}
	lc.Append(fx.StopHook(client.Close))
	return &GCPProvider{client: client, project: cfg.GCPProject}, nil
}

func (p *GCPProvider) GetSecret(ctx context.Context, name string) (string, error) {
	res, err := p.client.AccessSecretVersion(ctx, &secretmanagerpb.AccessSecretVersionRequest{
		Name: fmt.Sprintf("projects/%s/secrets/%s/versions/latest", p.project, name),
	})
	if err != nil {
		return "", fmt.Errorf("access secret %q: %w", name, err)
	}
	return string(res.GetPayload().GetData()), nil
}
