package cvat

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"

	"golang.org/x/crypto/ssh"
)

type Options struct {
	Location, Host, Project, Directory string
	Files                              []string
	Restart, Yes                       bool
	SSHPassword                        bool
}

// Run opens both endpoints, discovers the selected deployment, and runs one backup or restore.
func Run(ctx context.Context, opts Options, restore bool, in io.Reader, out, log io.Writer) (result error) {
	loc, err := parseLocation(opts.Location, runtime.GOOS)
	if err != nil {
		return err
	}
	if opts.Host != "" && !aliasPattern.MatchString(opts.Host) {
		return fmt.Errorf("invalid SSH alias %q", opts.Host)
	}
	clients := make(map[string]*ssh.Client)
	if opts.SSHPassword {
		for _, host := range []string{opts.Host, loc.host} {
			if host == "" || clients[host] != nil {
				continue
			}
			c, err := passwordClient(ctx, host, in, log)
			if err != nil {
				return fmt.Errorf("SSH login to %s: %w", host, err)
			}
			defer c.Close()
			clients[host] = c
		}
		if len(clients) == 0 {
			return errors.New("--ssh-password requires a remote CVAT host or backup directory")
		}
	}
	store, err := openStorage(ctx, loc, clients[loc.host], log)
	if err != nil {
		return err
	}
	defer store.close()
	docker, err := newEngine(opts.Host, clients[opts.Host], log)
	if err != nil {
		return err
	}
	defer docker.api.Close()
	items, err := docker.list(ctx)
	if err != nil {
		return fmt.Errorf("list containers on CVAT host: %w", err)
	}
	proj, err := discover(items, opts)
	if err != nil {
		return err
	}
	if err := docker.config(ctx, proj); err != nil {
		return err
	}
	op, err := docker.lock(ctx, proj)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, op.release()) }()

	if restore {
		return op.restore(ctx, store, proj, opts, in, out)
	}
	return op.createBackup(ctx, store, proj, opts.Restart, out)
}

// createBackup reserves a destination before shutdown and publishes it after all writes succeed.
func (s *session) createBackup(ctx context.Context, store *storage, proj *project, restart bool, out io.Writer) (result error) {
	dir, err := store.stage()
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, store.discard(dir)) }()
	running, err := s.stopProject(ctx, proj)
	if err != nil {
		return err
	}
	if err := s.writeArchives(ctx, store, proj, dir); err != nil {
		return fmt.Errorf("backup failed; project %s remains stopped: %w", proj.name, err)
	}
	if err := store.publish(dir); err != nil {
		return fmt.Errorf("publish backup; project %s remains stopped: %w", proj.name, err)
	}
	return s.complete(ctx, "backup", proj.name, running, restart, out)
}

// restore stages the backup before stopping CVAT and replacing its volume contents.
func (s *session) restore(ctx context.Context, store *storage, proj *project, opts Options, in io.Reader, out io.Writer) error {
	if err := s.prepareRestore(ctx, store, proj, opts, in); err != nil {
		return err
	}
	running, err := s.stopProject(ctx, proj)
	if err != nil {
		return err
	}
	if err := s.extract(ctx, proj); err != nil {
		return fmt.Errorf("restore failed; project %s remains stopped: %w", proj.name, err)
	}
	return s.complete(ctx, "restore", proj.name, running, opts.Restart, out)
}

// complete optionally resumes the original containers after a successful transfer.
func (s *session) complete(ctx context.Context, action, project string, running []string, restart bool, out io.Writer) error {
	if restart && len(running) > 0 {
		if err := s.resume(ctx, running); err != nil {
			return fmt.Errorf("%s completed: %w", action, err)
		}
		fmt.Fprintf(out, "%s completed; resumed %d containers in %s\n", action, len(running), project)
	} else {
		fmt.Fprintf(out, "%s completed; project %s remains stopped\n", action, project)
	}
	return nil
}

// prepareRestore confirms the target volumes and copies all archives to the CVAT host before downtime.
func (s *session) prepareRestore(ctx context.Context, store *storage, proj *project, opts Options, in io.Reader) error {
	m, err := readManifest(store, proj)
	if err != nil {
		return fmt.Errorf("read backup manifest: %w", err)
	}
	host := opts.Host
	if host == "" {
		host = "local"
	}
	fmt.Fprintf(s.log, "Restore %s to project %s on %s. Contents of these volumes will be replaced:\n", opts.Location, proj.name, host)
	for _, v := range volumes {
		fmt.Fprintln(s.log, " ", proj.targets[v.file].volume)
	}
	if !opts.Yes {
		fmt.Fprint(s.log, "Type yes to continue: ")
		if err := confirmRestore(ctx, in); err != nil {
			return err
		}
	}
	for _, v := range volumes {
		fmt.Fprintln(s.log, "Staging", v.file)
		if err := s.stageArchive(ctx, store, v.file, m.Archives[v.file]); err != nil {
			return fmt.Errorf("stage %s: %w", v.file, err)
		}
	}
	return nil
}

// confirmRestore waits for an explicit yes or an interrupt at the restore prompt.
func confirmRestore(ctx context.Context, in io.Reader) error {
	reply := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(in).ReadString('\n')
		reply <- (err == nil || errors.Is(err, io.EOF)) && strings.TrimSpace(line) == "yes"
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case confirmed := <-reply:
		if !confirmed {
			return errors.New("restore cancelled before shutdown")
		}
	}
	return nil
}

// stopProject records the running containers, stops Compose, and checks the target volumes for writers.
func (docker *engine) stopProject(ctx context.Context, proj *project) ([]string, error) {
	items, err := docker.list(ctx)
	if err != nil {
		return nil, err
	}
	running := proj.running(items)
	fmt.Fprintln(docker.log, "Stopping Compose project", proj.name)
	if err := docker.compose(ctx, proj, docker.log, "stop"); err != nil {
		return nil, fmt.Errorf("shutdown incomplete; inspect project %s: %w", proj.name, err)
	}
	items, err = docker.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("verify shutdown: %w", err)
	}
	if err := proj.stopped(items); err != nil {
		return nil, err
	}
	return running, nil
}

type byteCount int64

// Write counts the compressed bytes passing through a transfer.
func (n *byteCount) Write(data []byte) (int, error) {
	*n += byteCount(len(data))
	return len(data), nil
}

// writeArchives writes the three compressed volumes and their manifest into a staging directory.
func (s *session) writeArchives(ctx context.Context, store *storage, proj *project, dir string) error {
	m := manifest{Version: 1, Project: proj.name, Archives: map[string]archive{}}
	for _, v := range volumes {
		fmt.Fprintln(s.log, "Archiving", v.file)
		t := proj.targets[v.file]
		f, err := store.create(dir, v.file)
		if err != nil {
			return err
		}
		hash := sha256.New()
		var size byteCount
		// Batch writes for high-latency SFTP links.
		buffer := bufio.NewWriterSize(f, 1<<20)
		dst := io.MultiWriter(buffer, hash, &size)
		err = s.helper(ctx, nil, dst, volumeMount(t.volume, true), "ro", "tar", "--numeric-owner", "-czf", "-", "-C", "/data", ".")
		if err == nil {
			err = buffer.Flush()
		}
		if err = errors.Join(err, f.Close()); err != nil {
			return fmt.Errorf("archive %s: %w", v.file, err)
		}
		m.Archives[v.file] = archive{t.image, int64(size), hex.EncodeToString(hash.Sum(nil))}
	}
	f, err := store.create(dir, manifestFile)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(m), f.Close())
}

// stageArchive streams one archive into Docker staging and checks its size and digest.
func (s *session) stageArchive(ctx context.Context, store *storage, name string, a archive) error {
	f, err := store.open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	var size byteCount
	src := io.TeeReader(bufio.NewReaderSize(f, 1<<20), io.MultiWriter(hash, &size))
	if err := s.helper(ctx, src, io.Discard, "", "rw", "sh", "-ec", `umask 077; cat > "/stage/$1"`, "stage", name); err != nil {
		return err
	}
	if int64(size) != a.Size || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), a.SHA256) {
		return errors.New("transferred bytes do not match the backup manifest")
	}
	return nil
}

// extract clears each target volume and extracts its staged archive with numeric ownership.
func (s *session) extract(ctx context.Context, proj *project) error {
	for _, v := range volumes {
		name := proj.targets[v.file].volume
		fmt.Fprintln(s.log, "Restoring", v.file, "to", name)
		err := s.helper(ctx, nil, io.Discard, volumeMount(name, false), "ro", "sh", "-ec",
			`cd /data && find . -xdev -mindepth 1 -delete && tar --numeric-owner --same-owner --same-permissions -xzf "/stage/$1"`, "restore", v.file)
		if err != nil {
			return fmt.Errorf("volume %s may be partially restored; rerun the entire restore before starting CVAT: %w", name, err)
		}
	}
	return nil
}
