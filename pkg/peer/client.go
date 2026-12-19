// Package peer builds clients for other services of the platform.
package peer

import (
	"context"
	"time"

	"github.com/antinvestor/common/v3"
	"github.com/antinvestor/common/v3/connection"
	"github.com/antinvestor/common/v3/connection/options"
	"github.com/antinvestor/common/v3/servicecatalog"
)

// Config is the configuration a client needs besides its address: the OAuth2
// client-credential settings that Frame's OIDC configuration carries.
type Config interface {
	common.OAuth2ClientConfig
	common.OAuth2AudienceBaseURLConfig
}

// NewClient builds the client of the service at endpoint. It authenticates with
// this service's OAuth2 client credentials, with a token for the other one's
// audience; timeout bounds every call and is set once, on the HTTP client.
func NewClient[T any](
	ctx context.Context,
	cfg Config,
	service servicecatalog.ServiceID,
	endpoint string,
	timeout time.Duration,
	factory connection.ConnectServiceClientFactory[T],
) (T, error) {
	target := common.ServiceTarget{Endpoint: endpoint, ServiceID: service}
	return connection.NewServiceClient(ctx, cfg, target, factory, httpTimeout(timeout))
}

// httpTimeout sets the timeout of the HTTP client the service client builds.
// Passing a ready-made Frame client instead would have it attach a second
// token, without the other service's audience, over the right one.
type httpTimeout time.Duration

func (h httpTimeout) Apply(o *common.DialSettings) {
	o.HTTPDialOpts = append(o.HTTPDialOpts, options.WithHTTPTimeout(time.Duration(h)))
}
