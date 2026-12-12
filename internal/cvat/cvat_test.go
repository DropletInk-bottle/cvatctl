package cvat

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
)

// TestLocations checks local and SSH paths, including Windows drive letters.
func TestLocations(t *testing.T) {
	for _, tc := range []struct{ input, platform, host, dir string }{
		{"C:/backup", "windows", "", "C:/backup"},
		{"C:/backup", "linux", "C", "/backup"},
		{"ssh://C/backup%20dir", "windows", "C", "/backup dir"},
		{"vault:/var/archives/a b", "windows", "vault", "/var/archives/a b"},
		{"./backup", "linux", "", "backup"},
	} {
		got, err := parseLocation(tc.input, tc.platform)
		if err != nil || got.host != tc.host || filepath.ToSlash(got.dir) != tc.dir {
			t.Errorf("%s on %s: %+v, %v", tc.input, tc.platform, got, err)
		}
	}
	for _, bad := range []string{"", "vault:relative", "ssh://-option/tmp", "ssh://vault", "ssh://user:password@vault/path"} {
		if _, err := parseLocation(bad, "linux"); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

// fixture builds a stopped three-service deployment for discovery tests.
func fixture() []container.Summary {
	var items []container.Summary
	for _, v := range volumes {
		items = append(items, container.Summary{
			ID: v.service, ImageID: "image-" + v.service, State: "exited",
			Labels: map[string]string{label + "project": "example", label + "service": v.service, label + "project.working_dir": "/srv/cvat", label + "project.config_files": "/srv/cvat/base.yml,/srv/cvat/extra.yml"},
			Mounts: []container.MountPoint{{Type: "volume", Destination: v.mount, Name: "example_" + v.service}},
		})
	}
	return items
}

// TestProjectDiscovery covers selection, Compose overrides, and missing target volumes.
func TestProjectDiscovery(t *testing.T) {
	items := fixture()
	p, err := discover(items, Options{})
	if err != nil || p.dir != "/srv/cvat" || !slices.Equal(p.files, []string{"/srv/cvat/base.yml", "/srv/cvat/extra.yml"}) {
		t.Fatalf("discover: %+v, %v", p, err)
	}
	another := fixture()[1]
	another.Labels[label+"project"] = "second"
	items = append(items, another)
	if _, err := discover(items, Options{}); err == nil {
		t.Error("ambiguous project accepted")
	}
	delete(items[1].Labels, label+"project.config_files")
	if _, err := discover(items, Options{Project: "example"}); err == nil {
		t.Error("missing files accepted")
	}
	p, err = discover(items, Options{Project: "example", Directory: "/override", Files: []string{"second.yml", "first.yml"}})
	if err != nil || p.dir != "/override" || p.files[0] != "second.yml" {
		t.Fatalf("explicit overrides: %+v, %v", p, err)
	}
	items[2].Mounts = nil
	if _, err := discover(items, Options{Project: "example", Files: []string{"base.yml"}}); err == nil {
		t.Error("missing volume accepted")
	}
}

// TestOtherWriter checks that active writers prevent a transfer.
func TestOtherWriter(t *testing.T) {
	items := fixture()
	p, err := discover(items, Options{})
	if err != nil {
		t.Fatal(err)
	}
	writer := container.Summary{ID: "other", State: "running", Mounts: []container.MountPoint{{Name: items[0].Mounts[0].Name, RW: true}}}
	if err := p.stopped(append(items, writer)); err == nil {
		t.Error("ignored another writer")
	}
	writer.Mounts[0].RW = false
	if err := p.stopped(append(items, writer)); err != nil {
		t.Fatal(err)
	}
}

// TestRestartOrder checks that dependencies start first and stopped replicas stay offline.
func TestRestartOrder(t *testing.T) {
	items := fixture()
	p, err := discover(items, Options{})
	if err != nil {
		t.Fatal(err)
	}
	p.services = map[string]service{"cvat_server": {Depends: map[string]json.RawMessage{"cvat_db": nil}}}
	items[0].State = "running"
	items[1].State = "running"
	stoppedReplica := items[1]
	stoppedReplica.ID = "stopped-server"
	stoppedReplica.State = "exited"
	got := p.running(append(items, stoppedReplica))
	if !slices.Equal(got, []string{"cvat_db", "cvat_server"}) {
		t.Fatalf("restart order: %v", got)
	}
}

// TestPartialBackup checks staging, cleanup, publication, and refusal to overwrite a backup.
func TestPartialBackup(t *testing.T) {
	b := &storage{location: location{dir: filepath.Join(t.TempDir(), "backup")}}
	dir, err := b.stage()
	if err != nil {
		t.Fatal(err)
	}
	f, err := b.create(dir, volumes[0].file)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := os.Stat(b.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published early: %v", err)
	}
	if err := b.discard(dir); err != nil {
		t.Fatal(err)
	}
	dir, err = b.stage()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.publish(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := b.stage(); err == nil {
		t.Fatal("existing backup accepted")
	}
}
