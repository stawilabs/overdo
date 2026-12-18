package conversation

import (
	"context"
	"strings"
	"testing"

	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"connectrpc.com/connect/v2"
	"github.com/pitabwire/frame/v3/security"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	"stawi.org/overdo/apps/default/service/models"
)

var checkinKinds = []string{
	models.CheckinBlockStart, models.CheckinBlockFollowup, models.CheckinReviewDue,
	models.CheckinStalled, models.CheckinResumeGoal,
}

func TestTemplatesCoverCheckinKinds(t *testing.T) {
	all, err := checkinTemplates()
	require.NoError(t, err)
	names := map[string]bool{}
	for _, tpl := range all {
		names[tpl.Name] = true
		require.Equal(t, "en", tpl.Language)
	}
	require.Len(t, all, len(checkinKinds))
	for _, kind := range checkinKinds {
		name := templateOf(kind)
		require.True(t, names[name], name)
		for _, step := range []string{"", "put your shoes on"} {
			text, renderErr := renderTemplate(name, map[string]string{varGoal: "Run", varStep: step})
			require.NoError(t, renderErr)
			require.Contains(t, text, "“Run”")
			require.NotContains(t, text, "no value")
			require.NotContains(t, text, "!", "calm")
			if step != "" && kind != models.CheckinReviewDue {
				require.Contains(t, text, step)
			}
			t.Logf("%s:\n%s", name, text)
		}
	}
	_, err = renderTemplate("overdo_unknown", nil)
	require.Error(t, err)
}

func TestShorten(t *testing.T) {
	for _, tt := range []struct {
		s    string
		n    int
		want string
	}{
		{"Run a marathon", 14, "Run a marathon"},
		{"Run a marathon", 13, "Run a…"},
		{"Run a marathon", 6, "Run a…"},
		{"Run, then rest", 8, "Run…"},
		{"Marathon", 5, "Mara…"},
		{"Écrire un roman", 10, "Écrire un…"},
		{"", 5, ""},
	} {
		got := shorten(tt.s, tt.n)
		require.Equal(t, tt.want, got)
		require.LessOrEqual(t, len([]rune(got)), tt.n)
	}
}

// savedTemplates keeps what is registered.
type savedTemplates struct {
	notificationv1connect.NotificationServiceClient

	saved   []*notificationv1.TemplateSaveRequest
	foreign bool
	down    bool
}

func (s *savedTemplates) TemplateSave(
	ctx context.Context, req *notificationv1.TemplateSaveRequest,
) (*notificationv1.TemplateSaveResponse, error) {
	if s.down {
		return nil, connect.NewError(connect.CodeUnavailable, "away")
	}
	s.foreign = s.foreign || util.GetTenancy(ctx) != nil
	s.saved = append(s.saved, req)
	return &notificationv1.TemplateSaveResponse{}, nil
}

func TestSyncTemplatesRegistersAll(t *testing.T) {
	notifier := &savedTemplates{}
	ctx := util.SetTenancy(t.Context(), &security.AuthenticationClaims{TenantID: "t", PartitionID: "p"})
	require.NoError(t, SyncTemplates(ctx, notifier))
	require.Len(t, notifier.saved, len(checkinKinds))
	require.False(t, notifier.foreign, "in this service's own partition, which all others fall back to")
	for _, req := range notifier.saved {
		require.True(t, strings.HasPrefix(req.GetName(), "overdo_"))
		require.Equal(t, "en", req.GetLanguageCode())
		require.Contains(t, req.GetData().AsMap()["text"], "{{.goal}}")
	}
	require.ErrorContains(t, SyncTemplates(t.Context(), &savedTemplates{down: true}), "overdo_")
}
