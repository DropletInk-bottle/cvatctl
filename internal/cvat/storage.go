package cvat

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Only allow host arguments, never OpenSSH options.
var aliasPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._@-]*$`)

type location struct{ host, dir string }

// parseLocation resolves local paths, SSH URLs, and host:/path shorthand for the controller platform.
func parseLocation(s, platform string) (location, error) {
	if s == "" {
		return location{}, errors.New("backup directory is required")
	}
	if strings.HasPrefix(s, "ssh://") {
		u, err := url.Parse(s)
		if err != nil || !aliasPattern.MatchString(u.Host) || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !path.IsAbs(u.Path) {
			return location{}, fmt.Errorf("invalid SSH location %q; use ssh://alias/absolute/path", s)
		}
		return location{u.Host, path.Clean(u.Path)}, nil
	}
	host, dir, hasColon := strings.Cut(s, ":")
	windowsDrive := platform == "windows" && len(host) == 1
	if hasColon && !windowsDrive && aliasPattern.MatchString(host) {
		if !path.IsAbs(dir) {
			return location{}, fmt.Errorf("remote path %q must be absolute", dir)
		}
		return location{host, path.Clean(dir)}, nil
	}
	return location{dir: filepath.Clean(s)}, nil
}

type storage struct {
	location
	client  *sftp.Client
	process *exec.Cmd
}

// openStorage opens a local directory or an SFTP session.
func openStorage(ctx context.Context, loc location, conn *ssh.Client, log io.Writer) (*storage, error) {
	b := &storage{location: loc}
	if loc.host == "" {
		return b, nil
	}
	if conn != nil {
		client, err := sftp.NewClient(conn, sftp.UseConcurrentWrites(true))
		if err != nil {
			return nil, fmt.Errorf("open SFTP session on %s: %w", loc.host, err)
		}
		b.client = client
		return b, nil
	}
	cmd := exec.CommandContext(ctx, "ssh", "-T", "-s", "--", loc.host, "sftp")
	cmd.Stderr = log
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return nil, err
	}
	b.client, err = sftp.NewClientPipe(out, in, sftp.UseConcurrentWrites(true))
	if err != nil {
		in.Close()
		cmd.Process.Kill()
		cmd.Wait()
		return nil, fmt.Errorf("open SFTP session on %s: %w", loc.host, err)
	}
	b.process = cmd
	return b, nil
}

// close closes the SFTP connection and waits for its SSH process to exit.
func (b *storage) close() {
	if b.client != nil {
		b.client.Close()
	}
	if b.process != nil {
		b.process.Wait()
	}
}

// open opens a file in the selected backup directory for reading.
func (b *storage) open(name string) (io.ReadCloser, error) {
	if b.client != nil {
		return b.client.Open(path.Join(b.dir, name))
	}
	return os.Open(filepath.Join(b.dir, name))
}

// create creates a new file in the private staging directory.
func (b *storage) create(dir, name string) (io.WriteCloser, error) {
	flags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	if b.client != nil {
		return b.client.OpenFile(path.Join(dir, name), flags)
	}
	return os.OpenFile(filepath.Join(dir, name), flags, 0600)
}

// available checks that the requested backup destination is unused.
func (b *storage) available() error {
	var err error
	if b.client != nil {
		_, err = b.client.Lstat(b.dir)
	} else {
		_, err = os.Lstat(b.dir)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("destination %q already exists", b.dir)
}

// stage creates a private temporary directory next to the final backup.
func (b *storage) stage() (string, error) {
	if err := b.available(); err != nil {
		return "", err
	}
	if b.client == nil {
		parent := filepath.Dir(b.dir)
		if err := os.MkdirAll(parent, 0700); err != nil {
			return "", err
		}
		return os.MkdirTemp(parent, ".cvatctl-")
	}
	parent := path.Dir(b.dir)
	if err := b.client.MkdirAll(parent); err != nil {
		return "", err
	}
	dir := path.Join(parent, ".cvatctl-"+rand.Text())
	if err := b.client.Mkdir(dir); err != nil {
		return "", err
	}
	if err := b.client.Chmod(dir, 0700); err != nil {
		b.client.RemoveDirectory(dir)
		return "", err
	}
	return dir, nil
}

// publish renames a completed staging directory to the requested destination.
func (b *storage) publish(dir string) error {
	if err := b.available(); err != nil {
		return err
	}
	if b.client != nil {
		return b.client.Rename(dir, b.dir)
	}
	return os.Rename(dir, b.dir)
}

// discard removes the operation’s private staging directory if it still exists.
func (b *storage) discard(dir string) error {
	if b.client == nil {
		return os.RemoveAll(dir)
	}
	err := b.client.RemoveAll(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
