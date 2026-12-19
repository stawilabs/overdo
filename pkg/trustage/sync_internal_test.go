package trustage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"testing/fstest"

	"github.com/antinvestor/service-trustage/dsl"
	workflowv1 "github.com/antinvestor/service-trustage/gen/go/workflow/v1"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"
)

// fakeWorkflows stands in for Trustage and keeps what is registered.
type fakeWorkflows struct {
	docs      map[string][]byte
	tenancies []any
	down      bool
}

func (f *fakeWorkflows) ListWorkflows(
	context.Context, *workflowv1.ListWorkflowsRequest,
) (*workflowv1.ListWorkflowsResponse, error) {
	return &workflowv1.ListWorkflowsResponse{}, nil
}

func (f *fakeWorkflows) CreateWorkflow(
	ctx context.Context, req *workflowv1.CreateWorkflowRequest,
) (*workflowv1.CreateWorkflowResponse, error) {
	if f.down {
		return nil, errors.New("trustage is away")
	}
	raw, err := req.GetDsl().MarshalJSON()
	if err != nil {
		return nil, err
	}
	if f.docs == nil {
		f.docs = map[string][]byte{}
	}
	name := req.GetDsl().GetFields()["name"].GetStringValue()
	f.docs[name] = raw
	if tenancy := util.GetTenancy(ctx); tenancy != nil {
		f.tenancies = append(f.tenancies, tenancy)
	}
	return &workflowv1.CreateWorkflowResponse{Workflow: &workflowv1.WorkflowDefinition{Id: name, Name: name}}, nil
}

func (f *fakeWorkflows) ActivateWorkflow(
	_ context.Context, req *workflowv1.ActivateWorkflowRequest,
) (*workflowv1.ActivateWorkflowResponse, error) {
	return &workflowv1.ActivateWorkflowResponse{Workflow: &workflowv1.WorkflowDefinition{Id: req.GetId()}}, nil
}

func TestWorkflowsValidateAndSubstitute(t *testing.T) {
	trustage := &fakeWorkflows{}
	ctx := util.SetTenancy(t.Context(), &security.AuthenticationClaims{TenantID: "t", PartitionID: "p"})
	require.NoError(t, syncWorkflows(ctx, trustage,
		os.DirFS("../../apps/default/workflows"), "https://api.example.org/overdo"))
	require.Len(t, trustage.docs, 2)
	require.Empty(t, trustage.tenancies, "registered where this service's events are")

	calls := map[string]map[string]any{}
	for name, raw := range trustage.docs {
		spec, err := dsl.Parse(raw)
		require.NoError(t, err, name)
		result := dsl.Validate(spec)
		require.True(t, result.Valid(), "%s: %v", name, result.Errors)
		require.NotContains(t, string(raw), "${", name)
		for _, step := range dsl.CollectAllSteps(spec) {
			if step.Call != nil && step.Call.Action == "http.request" {
				calls[name] = step.Call.Input
			}
		}
	}
	service := map[string]any{"mode": "service"}
	require.Equal(t, map[string]map[string]any{
		"overdo_checkin": {
			"url": "https://api.example.org/overdo/internal/checkins/fire", "method": "POST", "auth": service,
			"body": map[string]any{"checkin_id": "{{ payload.checkin_id }}", "version": "{{ payload.version }}"},
		},
		"overdo_maintenance": {
			"url": "https://api.example.org/overdo/internal/jobs/maintenance", "method": "POST", "auth": service,
		},
	}, calls)

	var checkin struct {
		Triggers  []map[string]string `json:"triggers"`
		Schedules []map[string]string `json:"schedules"`
	}
	require.NoError(t, json.Unmarshal(trustage.docs["overdo_checkin"], &checkin))
	require.Equal(t, []map[string]string{{"event_type": "overdo.checkin.scheduled"}}, checkin.Triggers)
	require.NoError(t, json.Unmarshal(trustage.docs["overdo_maintenance"], &checkin))
	require.Equal(t, "17 * * * *", checkin.Schedules[0]["cron_expr"])
}

// Without its workflows no check-in ever fires, so setup must not pass.
func TestSyncFailsWithoutWorkflows(t *testing.T) {
	require.ErrorContains(t, syncWorkflows(t.Context(), &fakeWorkflows{}, fstest.MapFS{}, "https://x"), "no workflows")
	require.Error(t, syncWorkflows(t.Context(), &fakeWorkflows{}, os.DirFS("nowhere"), "https://x"))
	require.ErrorContains(t, syncWorkflows(t.Context(), &fakeWorkflows{down: true},
		os.DirFS("../../apps/default/workflows"), "https://x"), "trustage is away")
}
