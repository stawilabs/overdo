package conversation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"connectrpc.com/connect/v2"
	"github.com/pitabwire/frame/v3/config"
	"github.com/pitabwire/util"
	"github.com/stretchr/testify/require"

	appconfig "stawi.org/overdo/apps/default/config"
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

// savedTemplates keeps what is registered, by partition.
type savedTemplates struct {
	notificationv1connect.NotificationServiceClient

	saved map[string][]*notificationv1.TemplateSaveRequest
	down  string // the partition that cannot be written to
}

func (s *savedTemplates) TemplateSave(
	ctx context.Context, req *notificationv1.TemplateSaveRequest,
) (*notificationv1.TemplateSaveResponse, error) {
	in := util.GetTenancy(ctx)
	partition := in.GetTenantID() + "/" + in.GetPartitionID()
	if partition == s.down {
		return nil, connect.NewError(connect.CodePermissionDenied, "not here")
	}
	s.saved[partition] = append(s.saved[partition], req)
	return &notificationv1.TemplateSaveResponse{}, nil
}

func TestSyncTemplatesRegistersAllInEachPartition(t *testing.T) {
	notifier := &savedTemplates{saved: map[string][]*notificationv1.TemplateSaveRequest{}}
	partitions := []string{"t/one", "t/two", "u/three"}
	require.NoError(t, SyncTemplates(t.Context(), notifier, partitions))
	require.Len(t, notifier.saved, len(partitions), "nowhere else")
	for _, partition := range partitions {
		require.Len(t, notifier.saved[partition], len(checkinKinds), partition)
		for _, req := range notifier.saved[partition] {
			require.True(t, strings.HasPrefix(req.GetName(), "overdo_"))
			require.Equal(t, "en", req.GetLanguageCode())
			require.Contains(t, req.GetData().AsMap()["text"], "{{.goal}}")
		}
	}

	notifier = &savedTemplates{saved: map[string][]*notificationv1.TemplateSaveRequest{}, down: "t/one"}
	err := SyncTemplates(t.Context(), notifier, partitions)
	require.ErrorContains(t, err, "in t/one")
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	require.Len(t, notifier.saved["t/two"], len(checkinKinds), "the others are done")
	require.Len(t, notifier.saved["u/three"], len(checkinKinds))
}

// A message is sent in the person's partition, and its template is looked up in
// the one named by the same headers: the two have to agree.
func TestTemplateIsSavedWhereMessagesAreSent(t *testing.T) {
	var mu sync.Mutex
	seen := map[string][]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"a","token_type":"Bearer","expires_in":3600}`))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		call := path.Base(r.URL.Path)
		seen[call] = append(seen[call], r.Header.Get("X-Tenant-Id")+"/"+r.Header.Get("X-Partition-Id"))
		w.WriteHeader(http.StatusNotImplemented)
	}))
	defer server.Close()
	t.Setenv("OAUTH2_TOKEN_ENDPOINT_AUTH_METHOD", "client_secret_post")
	t.Setenv("OAUTH2_SERVICE_CLIENT_ID", "overdo")
	t.Setenv("OAUTH2_SERVICE_CLIENT_SECRET", "secret")
	t.Setenv("OAUTH2_AUDIENCE_BASE_URL", "https://api.example.org")
	cfg, err := config.FromEnv[appconfig.Config]()
	require.NoError(t, err)
	cfg.SetOIDCValue("token_endpoint", server.URL+"/token")
	notifier, err := NewNotificationClient(t.Context(), &cfg, server.URL, time.Second)
	require.NoError(t, err)

	require.Error(t, SyncTemplates(t.Context(), notifier, []string{"t/p"}))
	ctx := actAs(t.Context(), "alice", "t", "p")
	require.Error(t, NewMessenger(notifier, map[string]string{"chat": "route"}, "chat").
		SendTemplate(ctx, "alice", "chat", util.IDString(), "overdo_stalled", nil))
	require.Equal(t, []string{"t/p"}, seen["TemplateSave"])
	require.Equal(t, []string{"t/p"}, seen["Send"])
}
