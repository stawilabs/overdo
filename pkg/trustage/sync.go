package trustage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"time"

	"github.com/antinvestor/common/v3/servicecatalog"
	"github.com/antinvestor/service-trustage/client/workflows"
	"github.com/antinvestor/service-trustage/gen/go/workflow/v1/workflowv1connect"
	"github.com/pitabwire/util"

	"stawi.org/overdo/pkg/peer"
)

// endpointPlaceholder stands, in a workflow we ship, for the address Trustage
// reaches this service at.
const endpointPlaceholder = "${SERVICE_ENDPOINT}"

// SyncWorkflows registers the workflow files in dir with the Trustage at
// endpoint, which is to call this service back at callback. Repeating it changes
// nothing. It belongs in setup only; timeout bounds every call.
func SyncWorkflows(
	ctx context.Context,
	cfg peer.Config,
	endpoint string,
	timeout time.Duration,
	dir fs.FS,
	callback string,
) error {
	client, err := peer.NewClient(
		ctx, cfg, servicecatalog.ServiceTrustage, endpoint, timeout, workflowv1connect.NewWorkflowServiceClient)
	if err != nil {
		return fmt.Errorf("trustage workflow client: %w", err)
	}
	return syncWorkflows(ctx, client, dir, callback)
}

// syncWorkflows registers them in this service's own tenancy, as Trustage runs a
// workflow only for events of the tenancy it was registered in (see Ingest).
func syncWorkflows(ctx context.Context, client workflows.WorkflowClient, dir fs.FS, callback string) error {
	files, err := fs.Glob(dir, "*.json")
	if err == nil && len(files) == 0 {
		err = errors.New("no workflows found")
	}
	if err == nil {
		err = workflows.SyncFromFS(util.SetTenancy(ctx, nil), client, withEndpoint{dir, callback})
	}
	if err != nil {
		return fmt.Errorf("sync workflows: %w", err)
	}
	return nil
}

// withEndpoint is a directory of workflows in which endpointPlaceholder reads as
// the endpoint.
type withEndpoint struct {
	fs.FS

	endpoint string
}

// ReadFile implements fs.ReadFileFS.
func (w withEndpoint) ReadFile(name string) ([]byte, error) {
	raw, err := fs.ReadFile(w.FS, name)
	return bytes.ReplaceAll(raw, []byte(endpointPlaceholder), []byte(w.endpoint)), err
}
