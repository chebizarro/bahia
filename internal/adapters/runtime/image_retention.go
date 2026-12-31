package runtime

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/errdefs"
)

// ImageRetainer is implemented by a runtime that pulls a service's images
// onto a host and can remove the ones the service no longer needs.
//
// Every deploy pulls a new image and nothing else removes the old ones, so a
// host that is deployed to often fills with them. Docker's own prune does not
// help: an image pulled by digest keeps that reference and is never
// "dangling".
type ImageRetainer interface {
	// RetainImages removes the images of repo that no container uses, except
	// the keep most recently created of them, which stay as the way back to
	// an earlier release without a registry. It never removes an image that a
	// container uses, running or stopped, nor one that also carries a
	// reference outside repo.
	RetainImages(ctx context.Context, repo string, keep int) (ImageRetention, error)
}

// ImageRetention reports what one RetainImages call did.
type ImageRetention struct {
	// Removed counts the images removed.
	Removed int
	// Refused lists the references the host would not remove, with its reason.
	Refused []string
}

// hostImage is the part of an image on a host that retention decides by.
type hostImage struct {
	ID         string
	Created    int64
	References []string
}

// referencesToRemove returns, for each image of repo to remove, its
// references. An image is of repo when it has references and every one of
// them is a tag or a digest of exactly that repository. Of those, the ones in
// inUse stay, the keep newest of the rest stay, and the others go.
func referencesToRemove(images []hostImage, inUse map[string]struct{}, repo string, keep int) [][]string {
	repo = strings.TrimSpace(repo)
	if repo == "" || keep < 0 {
		return nil
	}
	var unused []hostImage
	for _, img := range images {
		if _, used := inUse[img.ID]; used || !allReferencesIn(img.References, repo) {
			continue
		}
		unused = append(unused, img)
	}
	sort.SliceStable(unused, func(i, j int) bool {
		if unused[i].Created != unused[j].Created {
			return unused[i].Created > unused[j].Created
		}
		return unused[i].ID < unused[j].ID
	})
	if len(unused) <= keep {
		return nil
	}
	remove := make([][]string, 0, len(unused)-keep)
	for _, img := range unused[keep:] {
		remove = append(remove, img.References)
	}
	return remove
}

func allReferencesIn(references []string, repo string) bool {
	if len(references) == 0 {
		return false
	}
	for _, ref := range references {
		if !strings.HasPrefix(ref, repo+"@") && !isTagOf(ref, repo) {
			return false
		}
	}
	return true
}

// isTagOf reports whether ref is repo:tag. A longer repository that starts
// with repo ("…/bahia-web" for "…/bahia") or a registry port is not.
func isTagOf(ref, repo string) bool {
	tag, ok := strings.CutPrefix(ref, repo+":")
	return ok && tag != "" && !strings.ContainsAny(tag, "/@")
}

// RetainImages implements ImageRetainer on the host this runtime deploys to.
func (r *ComposeRuntime) RetainImages(ctx context.Context, repo string, keep int) (ImageRetention, error) {
	var done ImageRetention
	docker, err := r.getDockerClient()
	if err != nil {
		return done, fmt.Errorf("image retention: docker client: %w", err)
	}
	listed, err := docker.ImageList(ctx, image.ListOptions{})
	if err != nil {
		return done, fmt.Errorf("image retention: list images: %w", err)
	}
	containers, err := docker.ContainerList(ctx, container.ListOptions{All: true})
	if err != nil {
		return done, fmt.Errorf("image retention: list containers: %w", err)
	}
	inUse := make(map[string]struct{}, len(containers))
	for _, c := range containers {
		inUse[c.ImageID] = struct{}{}
	}
	images := make([]hostImage, 0, len(listed))
	for _, img := range listed {
		references := append(append([]string(nil), img.RepoTags...), img.RepoDigests...)
		images = append(images, hostImage{ID: img.ID, Created: img.Created, References: references})
	}
	for _, references := range referencesToRemove(images, inUse, repo, keep) {
		removed := true
		for _, ref := range references {
			// Not forced: an image a container began to use since the
			// listing is refused by the host, and stays.
			// A reference that is gone already is done: removing an
			// image's last tag can take its digest reference with it.
			if _, err := docker.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true}); err != nil && !errdefs.IsNotFound(err) {
				done.Refused = append(done.Refused, fmt.Sprintf("%s: %v", ref, err))
				removed = false
			}
		}
		if removed {
			done.Removed++
		}
	}
	return done, nil
}

var _ ImageRetainer = (*ComposeRuntime)(nil)
