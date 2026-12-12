package cvat

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/moby/moby/api/types/container"
)

const label = "com.docker.compose."

type volumeSpec struct{ file, service, mount string }

var volumes = []volumeSpec{
	{"cvat_db.tar.gz", "cvat_db", "/var/lib/postgresql/data"},
	{"cvat_data.tar.gz", "cvat_server", "/home/django/data"},
	{"cvat_events_db.tar.gz", "cvat_clickhouse", "/var/lib/clickhouse"},
}

type project struct {
	name, dir string
	files     []string
	targets   map[string]target
	services  map[string]service
}
type target struct{ volume, image string }

// service contains the Compose dependencies and mount declarations used by cvatctl.
type service struct {
	Depends map[string]json.RawMessage `json:"depends_on"`
	Volumes []struct {
		Source, Target, Type string
		Volume               struct{ Subpath string }
	} `json:"volumes"`
}

// discover selects a CVAT project and resolves its Compose paths and three Docker volumes.
func discover(items []container.Summary, o Options) (*project, error) {
	servers := make(map[string]container.Summary)
	for _, c := range items {
		name := c.Labels[label+"project"]
		if name != "" && c.Labels[label+"service"] == "cvat_server" && !oneOff(c) {
			servers[name] = c
		}
	}
	names := slices.Sorted(maps.Keys(servers))
	name := o.Project
	if name == "" && len(names) == 1 {
		name = names[0]
	}
	server, ok := servers[name]
	if !ok {
		return nil, fmt.Errorf("select a CVAT deployment with --project; discovered projects: %v", names)
	}

	p := &project{name: name, targets: make(map[string]target)}
	p.dir = cmp.Or(o.Directory, server.Labels[label+"project.working_dir"])
	if p.dir == "" {
		return nil, errors.New("missing project directory; specify --project-directory")
	}
	p.files = o.Files
	if len(p.files) == 0 {
		files := server.Labels[label+"project.config_files"]
		if files == "" {
			return nil, errors.New("missing Compose file labels; specify -f for each file in order")
		}
		p.files = strings.Split(files, ",")
	}

	used := make(map[string]bool)
	for _, v := range volumes {
		t, err := findTarget(items, name, v)
		if err != nil {
			return nil, err
		}
		if used[t.volume] {
			return nil, fmt.Errorf("multiple archives point to volume %s", t.volume)
		}
		used[t.volume] = true
		p.targets[v.file] = t
	}
	return p, nil
}

// findTarget reads a service's image and volume from its deployed containers.
func findTarget(items []container.Summary, project string, v volumeSpec) (target, error) {
	var found target
	for _, c := range items {
		if c.Labels[label+"project"] != project || c.Labels[label+"service"] != v.service || oneOff(c) {
			continue
		}
		for _, m := range c.Mounts {
			if m.Destination == v.mount && m.Type == "volume" && m.Name != "" {
				t := target{volume: m.Name, image: c.ImageID}
				if found.volume != "" && found != t {
					return target{}, fmt.Errorf("replicas of %s disagree on volume or image", v.service)
				}
				found = t
			}
		}
	}
	if found.volume == "" || found.image == "" {
		return target{}, fmt.Errorf("%s requires a named volume at %s and an image ID", v.service, v.mount)
	}
	return found, nil
}

// oneOff identifies containers created by docker compose run.
func oneOff(c container.Summary) bool {
	return strings.EqualFold(c.Labels[label+"oneoff"], "true")
}

// running returns running replica IDs in dependency order for --restart.
func (p *project) running(items []container.Summary) []string {
	byService := make(map[string][]string)
	for _, c := range items {
		if c.Labels[label+"project"] == p.name && c.State == "running" && !oneOff(c) {
			name := c.Labels[label+"service"]
			byService[name] = append(byService[name], c.ID)
		}
	}
	var ids []string
	visited := make(map[string]bool)
	var visit func(string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		visited[name] = true
		for dependency := range p.services[name].Depends {
			visit(dependency)
		}
		ids = append(ids, byService[name]...)
	}
	for name := range byService {
		visit(name)
	}
	return ids
}

// stopped checks that the project is offline and no other container writes its named volumes.
func (p *project) stopped(items []container.Summary) error {
	for _, c := range items {
		switch c.State {
		case "created", "exited", "dead":
			continue
		}
		if c.Labels[label+"project"] == p.name {
			return fmt.Errorf("project container %s is still %s", c.ID, c.State)
		}
		for _, m := range c.Mounts {
			for _, t := range p.targets {
				if m.RW && m.Name == t.volume {
					return fmt.Errorf("container %s has writable volume %s", c.ID, t.volume)
				}
			}
		}
	}
	return nil
}
