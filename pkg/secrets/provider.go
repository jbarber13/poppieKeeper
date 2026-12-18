// Package secrets abstracts secret loading so production (GCP Secret
// Manager) and development (environment variables) wire the same interface.
package secrets

import "context"

// Provider resolves a named secret to its value.
type Provider interface {
	// GetSecret returns the current value of the named secret.
	GetSecret(ctx context.Context, name string) (string, error)
}
