package soulfactory

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"fiatjaf.com/nostr"
	"github.com/openagentsinc/bahia/internal/domain"
	"gopkg.in/yaml.v3"
)

//go:embed templates/fleet-worker/*.md
var fleetRoleTemplates embed.FS

// PublishFleetRoleTemplates seeds the regular kind 31950 catalogue. The
// operator supplies the skill checkout; no skill content is fetched remotely.
func (c *NostrClient) PublishFleetRoleTemplates(ctx context.Context, skills fs.FS) ([]string, error) {
	events, err := fleetRoleTemplateEvents(skills)
	if err != nil {
		return nil, err
	}
	var refs []string
	for _, event := range events {
		if err := signGoNostrEvent(ctx, c.signer, event); err != nil {
			return refs, err
		}
		n, err := c.transport.Publish(ctx, *event)
		if n == 0 {
			if err == nil {
				err = fmt.Errorf("no relay accepted fleet role template")
			}
			return refs, err
		}
		refs = append(refs, parameterizedCoordinate(domain.KindSoulTemplate, event.PubKey.Hex(), tagValue(event.Tags, "d")))
	}
	return refs, nil
}

func fleetRoleTemplateEvents(skills fs.FS) ([]*nostr.Event, error) {
	paths, err := fs.Glob(fleetRoleTemplates, "templates/fleet-worker/*.md")
	if err != nil {
		return nil, err
	}
	events := make([]*nostr.Event, 0, len(paths))
	for _, path := range paths {
		data, err := fleetRoleTemplates.ReadFile(path)
		if err != nil {
			return nil, err
		}
		_, rest, ok := strings.Cut(string(data), "---\n")
		front, body, end := strings.Cut(rest, "\n---\n")
		var spec struct {
			Name, Description, Model string
			Tools                    []string
		}
		if !ok || !end || yaml.Unmarshal([]byte(front), &spec) != nil ||
			spec.Name+".md" != filepath.Base(path) || spec.Description == "" || spec.Model == "" || len(spec.Tools) == 0 {
			return nil, fmt.Errorf("invalid fleet role template %s", path)
		}
		skillPath := strings.TrimSpace(body)
		if skillPath != "roles/"+spec.Name+"/SKILL.md" {
			return nil, fmt.Errorf("invalid skill pointer for role %s", spec.Name)
		}
		skill, err := fs.ReadFile(skills, skillPath)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(skill)) == "" {
			return nil, fmt.Errorf("empty skill for role %s", spec.Name)
		}
		tags := nostr.Tags{
			{"d", "fleet-worker-" + spec.Name}, {"name", spec.Name}, {"description", spec.Description},
			{"runtime", "fleet-worker"}, {"board-role", spec.Name}, {"model", spec.Model},
		}
		tags = append(tags, append(nostr.Tag{"tool", "thete"}, spec.Tools...))
		events = append(events, &nostr.Event{Kind: nostr.Kind(domain.KindSoulTemplate), CreatedAt: nostr.Now(), Tags: tags, Content: string(skill)})
	}
	return events, nil
}
