package conversation

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"text/template"

	"buf.build/gen/go/antinvestor/notification/connectrpc/go/v2/notification/v1/notificationv1connect"
	notificationv1 "buf.build/gen/go/antinvestor/notification/protocolbuffers/go/notification/v1"
	"github.com/pitabwire/util"
)

//go:embed templates/*.json
var templateFiles embed.FS

// Variables of the check-in templates. Each template gets both; step is empty
// when the goal has no open one.
const (
	varGoal = "goal"
	varStep = "step"
)

// How much of a title or a step fits a message, in characters. They may be far
// longer.
const (
	maxTemplateGoal = 80
	maxTemplateStep = 160
)

// checkinTemplate is a message Overdo starts, as the notification service keeps
// it: the text for each channel, "text" being that of any channel without its own.
type checkinTemplate struct {
	Name     string            `json:"name"`
	Language string            `json:"language"`
	Data     map[string]string `json:"data"`
}

// checkinTemplates reads the templates that are part of the service.
func checkinTemplates() ([]checkinTemplate, error) {
	files, err := fs.Glob(templateFiles, "templates/*.json")
	if err != nil {
		return nil, fmt.Errorf("list templates: %w", err)
	}
	all := make([]checkinTemplate, 0, len(files))
	for _, file := range files {
		raw, readErr := templateFiles.ReadFile(file)
		if readErr != nil {
			return nil, fmt.Errorf("read template: %w", readErr)
		}
		var t checkinTemplate
		if err = json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("template %s: %w", file, err)
		}
		all = append(all, t)
	}
	return all, nil
}

// renderTemplate returns the text the notification service makes of a template,
// for the conversation to remember.
func renderTemplate(name string, vars map[string]string) (string, error) {
	all, err := checkinTemplates()
	if err != nil {
		return "", err
	}
	for _, t := range all {
		if t.Name != name {
			continue
		}
		parsed, parseErr := template.New(name).Parse(t.Data["text"])
		if parseErr != nil {
			return "", fmt.Errorf("template %s: %w", name, parseErr)
		}
		var text strings.Builder
		if err = parsed.Execute(&text, vars); err != nil {
			return "", fmt.Errorf("template %s: %w", name, err)
		}
		return text.String(), nil
	}
	return "", fmt.Errorf("no template %q", name)
}

// SyncTemplates registers the check-in templates with the notification service.
// Repeating it updates them. They go to this service's own partition, the
// platform's root: a template that the partition of a message does not have is
// taken from there.
func SyncTemplates(ctx context.Context, notifier notificationv1connect.NotificationServiceClient) error {
	all, err := checkinTemplates()
	if err != nil {
		return err
	}
	ctx = util.SetTenancy(ctx, nil)
	for _, t := range all {
		req := &notificationv1.TemplateSaveRequest{Name: t.Name, LanguageCode: t.Language, Data: textStruct(t.Data)}
		if _, err = notifier.TemplateSave(ctx, req); err != nil {
			return fmt.Errorf("register template %s: %w", t.Name, err)
		}
	}
	return nil
}
