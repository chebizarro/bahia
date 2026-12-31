package runtime

import (
	"reflect"
	"testing"
)

// A mount declared in the long form (Compose `type: bind`, `docker run
// --mount`) is in Mounts but not in HostConfig.Binds. Adoption must keep it:
// a service redeployed without one of its mounts starts without its file.
func TestDiscoveredVolumesKeepMountsDeclaredInTheLongForm(t *testing.T) {
	binds := []string{"/srv/data:/data", "/etc/app/conf.yml:/etc/app/conf.yml:ro"}
	mounts := []dockerContainerMount{
		{Type: "bind", Source: "/srv/data", Destination: "/data", Mode: "rw", RW: true},
		{Type: "bind", Source: "/etc/app/conf.yml", Destination: "/etc/app/conf.yml", Mode: "ro"},
		{Type: "bind", Source: "/home/agent/.config/app/token", Destination: "/run/secrets/token"},
		{Type: "volume", Name: "cache", Source: "/var/lib/docker/volumes/cache/_data", Destination: "/cache", RW: true},
	}
	got := normalizeDiscoveredVolumes(binds, mounts)
	want := []string{
		"/srv/data:/data",
		"/etc/app/conf.yml:/etc/app/conf.yml:ro",
		"/home/agent/.config/app/token:/run/secrets/token:ro",
		"cache:/cache",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("volumes = %q, want %q", got, want)
	}
	if got := normalizeDiscoveredVolumes(nil, nil); got != nil {
		t.Fatalf("no mounts gave %q", got)
	}
}
