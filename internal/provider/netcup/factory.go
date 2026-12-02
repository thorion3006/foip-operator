package netcup

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thorion3006/foip-operator/internal/provider"
)

// Factory builds one Client per credentials Secret and rebuilds it when the Secret changes.
type Factory struct {
	// Reader reads Secrets in Namespace.
	Reader    client.Reader
	Namespace string
	// BaseURL and TokenURL override the production endpoints (used by e2e tests).
	BaseURL  string
	TokenURL string

	mu      sync.Mutex
	clients map[string]cached
}

type cached struct {
	version string
	client  *Client
}

// FactoryFromEnv returns a Factory with endpoint overrides from NETCUP_API_BASE_URL and NETCUP_TOKEN_URL.
func FactoryFromEnv(reader client.Reader, namespace string) *Factory {
	f := &Factory{Reader: reader, Namespace: namespace}
	if base := strings.TrimRight(os.Getenv("NETCUP_API_BASE_URL"), "/"); base != "" {
		f.BaseURL = base
		f.TokenURL = os.Getenv("NETCUP_TOKEN_URL")
		if f.TokenURL == "" {
			f.TokenURL = base + "/token"
		}
	}
	return f
}

// For returns the provider for the named credentials Secret.
func (f *Factory) For(ctx context.Context, secretName string) (provider.Provider, error) {
	var s corev1.Secret
	if err := f.Reader.Get(ctx, types.NamespacedName{Namespace: f.Namespace, Name: secretName}, &s); err != nil {
		return nil, &provider.Error{Class: provider.ClassAuth, Message: fmt.Sprintf("reading credentials Secret %s/%s: %v", f.Namespace, secretName, err)}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clients == nil {
		f.clients = map[string]cached{}
	}
	if c, ok := f.clients[secretName]; ok && c.version == s.ResourceVersion {
		return c.client, nil
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(string(s.Data["userId"])), 10, 64)
	if err != nil || userID <= 0 {
		return nil, &provider.Error{Class: provider.ClassAuth, Message: fmt.Sprintf("Secret %s/%s: userId is missing or not a number", f.Namespace, secretName)}
	}
	token := strings.TrimSpace(string(s.Data["refreshToken"]))
	if token == "" {
		return nil, &provider.Error{Class: provider.ClassAuth, Message: fmt.Sprintf("Secret %s/%s: refreshToken is missing", f.Namespace, secretName)}
	}
	c := New(Config{UserID: userID, RefreshToken: token, BaseURL: f.BaseURL, TokenURL: f.TokenURL, SecretName: secretName})
	f.clients[secretName] = cached{version: s.ResourceVersion, client: c}
	return c, nil
}
