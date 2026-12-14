package cvat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/docker/cli/cli/connhelper/commandconn"
	"github.com/kballard/go-shellquote"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"golang.org/x/crypto/ssh"
)

type engine struct {
	conn *ssh.Client
	host string
	api  *client.Client
	log  io.Writer
}

// command builds the Docker invocation on the local machine or the selected SSH host.
func (e *engine) command(dir string, args ...string) (string, []string) {
	if e.host == "" {
		return "docker", args
	}
	return "ssh", []string{"-T", "--", e.host, remoteCommand(dir, args...)}
}

func remoteCommand(dir string, args ...string) string {
	command := "exec " + shellquote.Join(append([]string{"docker"}, args...)...)
	if dir != "" {
		command = "cd " + shellquote.Join(dir) + " && " + command
	}
	return command
}

// newEngine connects the Moby client through the same Docker context used by Compose.
func newEngine(host string, conn *ssh.Client, log io.Writer) (*engine, error) {
	e := &engine{host: host, log: log, conn: conn}
	cmd, args := e.command("", "system", "dial-stdio")
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		if conn != nil {
			return e.dialSSH()
		}
		return commandconn.New(ctx, cmd, args...)
	}
	api, err := client.New(client.WithHost("tcp://docker.invalid:2375"), client.WithDialContext(dial))
	e.api = api
	return e, err
}

// run runs Docker on the CVAT host, keeping command output separate from diagnostics.
func (e *engine) run(ctx context.Context, dir string, in io.Reader, out io.Writer, args ...string) error {
	if e.conn != nil {
		s, err := e.conn.NewSession()
		if err != nil {
			return err
		}
		defer s.Close()
		stop := context.AfterFunc(ctx, func() { s.Close() })
		defer stop()
		s.Stdin, s.Stdout, s.Stderr = in, out, e.log
		if err := s.Run(remoteCommand(dir, args...)); err != nil {
			return fmt.Errorf("docker %s: %w", args[0], err)
		}
		return nil
	}
	cmdName, argv := e.command(dir, args...)
	cmd := exec.CommandContext(ctx, cmdName, argv...)
	if e.host == "" {
		cmd.Dir = dir
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, e.log
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", args[0], err)
	}
	return nil
}

// list lists containers in every state so a stopped deployment can also be restored.
func (e *engine) list(ctx context.Context) ([]container.Summary, error) {
	list, err := e.api.ContainerList(ctx, client.ContainerListOptions{All: true})
	return list.Items, err
}

// compose runs Compose in the discovered directory using the original file order.
func (e *engine) compose(ctx context.Context, p *project, out io.Writer, args ...string) error {
	isAbs := filepath.IsAbs
	if e.host != "" {
		isAbs = path.IsAbs
	}
	if !isAbs(p.dir) {
		return fmt.Errorf("supply an absolute --project-directory on the CVAT host; got %q", p.dir)
	}
	command := []string{"compose", "--project-directory", p.dir, "--project-name", p.name, "--profile", "*"}
	for _, f := range p.files {
		command = append(command, "-f", f)
	}
	return e.run(ctx, p.dir, nil, out, append(command, args...)...)
}

// config loads service dependencies and checks the three declared mounts against Docker.
func (e *engine) config(ctx context.Context, p *project) error {
	var buf bytes.Buffer
	if err := e.compose(ctx, p, &buf, "config", "--format", "json"); err != nil {
		return fmt.Errorf("resolve Compose configuration (check --project-directory and -f): %w", err)
	}
	var cfg struct {
		Services map[string]service
		Volumes  map[string]struct{ Name string }
	}
	if err := json.Unmarshal(buf.Bytes(), &cfg); err != nil {
		return fmt.Errorf("decode Compose config: %w", err)
	}
	for _, v := range volumes {
		mounted := false
		for _, m := range cfg.Services[v.service].Volumes {
			if m.Target == v.mount && m.Type == "volume" && m.Volume.Subpath == "" {
				mounted = cfg.Volumes[m.Source].Name == p.targets[v.file].volume
			}
		}
		if !mounted {
			return fmt.Errorf("expected a whole named volume at %s:%s; check -f overrides", v.service, v.mount)
		}
	}
	p.services = cfg.Services
	return nil
}

// resume starts the previously running container IDs in the supplied order.
func (e *engine) resume(ctx context.Context, ids []string) error {
	for i, id := range ids {
		if _, err := e.api.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
			return fmt.Errorf("restart failed; check remaining containers %s: %w", strings.Join(ids[i:], ", "), err)
		}
	}
	return nil
}

const helperImage = "ubuntu:24.04"

type session struct {
	*engine
	lockID string
}

// lock reserves the project name and a temporary staging volume for this operation.
func (e *engine) lock(ctx context.Context, p *project) (*session, error) {
	name := "cvatctl-lock-" + p.name
	var id bytes.Buffer
	if err := e.run(ctx, "", nil, &id, "create", "--name", name, "--label", "cvatctl.project="+p.name, "--volume", "/stage", helperImage, "true"); err != nil {
		return nil, fmt.Errorf("create operation lock %s (check for another operation or an unavailable helper image): %w", name, err)
	}
	return &session{engine: e, lockID: strings.TrimSpace(id.String())}, nil
}

// release removes the lock container and its anonymous staging volume.
func (s *session) release() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return s.run(ctx, "", nil, io.Discard, "rm", "-v", s.lockID)
}

// helper runs a disposable Ubuntu container with access to staging and the requested data mount.
func (s *session) helper(ctx context.Context, in io.Reader, out io.Writer, mount, mode string, command ...string) error {
	name := "cvatctl-job-" + s.lockID
	args := []string{"run", "--rm", "--name", name, "--network", "none", "--read-only", "--volumes-from", s.lockID + ":" + mode}
	if in != nil {
		args = append(args, "-i")
	}
	if mount != "" {
		args = append(args, "--mount", mount)
	}
	args = append(args, helperImage)
	err := s.run(ctx, "", in, out, append(args, command...)...)
	if err != nil {
		// A lost SSH connection may leave the helper alive on the CVAT host.
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, removeErr := s.api.ContainerRemove(cleanup, name, client.ContainerRemoveOptions{Force: true})
		if removeErr != nil && !errdefs.IsNotFound(removeErr) {
			return errors.Join(err, fmt.Errorf("clean up helper %s: %w", name, removeErr))
		}
	}
	return err
}

// volumeMount mounts a named volume at /data without populating it from the helper image.
func volumeMount(name string, readOnly bool) string {
	mount := "type=volume,source=" + name + ",target=/data,volume-nocopy"
	if readOnly {
		mount += ",readonly"
	}
	return mount
}
