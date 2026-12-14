package cvat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"golang.org/x/term"
)

// Resolve aliases through OpenSSH, but authenticate once for all channels.
func passwordClient(ctx context.Context, host string, in io.Reader, log io.Writer) (*ssh.Client, error) {
	tty, ok := in.(*os.File)
	if !ok || !term.IsTerminal(int(tty.Fd())) {
		return nil, errors.New("--ssh-password requires an interactive terminal")
	}
	cfg, err := exec.CommandContext(ctx, "ssh", "-G", "--", host).Output()
	if err != nil {
		return nil, fmt.Errorf("resolve SSH configuration: %w", err)
	}
	fields := make(map[string]string)
	for line := range strings.Lines(string(cfg)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		fields[key] = strings.TrimSpace(value)
	}
	for _, key := range []string{"proxyjump", "proxycommand", "hostkeyalias"} {
		if v := fields[key]; v != "" && v != "none" {
			return nil, fmt.Errorf("--ssh-password does not support %s", key)
		}
	}
	user, hostname, port := fields["user"], fields["hostname"], fields["port"]
	if user == "" || hostname == "" || port == "" {
		return nil, errors.New("missing user, hostname or port in ssh -G output")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	verify, err := knownhosts.New(filepath.Join(home, ".ssh", "known_hosts"))
	if err != nil {
		return nil, fmt.Errorf("load known_hosts (verify the server first with ssh %s): %w", host, err)
	}
	addr := net.JoinHostPort(hostname, port)
	return dialPassword(ctx, addr, user, verify, func() (string, error) {
		fmt.Fprintf(log, "SSH password for %s@%s: ", user, hostname)
		password, err := term.ReadPassword(int(tty.Fd()))
		fmt.Fprintln(log)
		defer clear(password)
		return string(password), err
	})
}

func dialPassword(ctx context.Context, addr, user string, verify ssh.HostKeyCallback, prompt func() (string, error)) (*ssh.Client, error) {
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	conn, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{
		User:            user,
		HostKeyCallback: verify,
		// Prefer the key commonly recorded on first login with OpenSSH.
		HostKeyAlgorithms: append([]string{ssh.KeyAlgoED25519}, ssh.SupportedAlgorithms().HostKeys...),
		Auth:              []ssh.AuthMethod{ssh.PasswordCallback(prompt)},
	})
	if err != nil {
		return nil, err
	}
	return ssh.NewClient(conn, chans, reqs), nil
}

// Each Docker HTTP connection owns one dial-stdio channel, independent of
// individual request contexts so the HTTP transport can reuse it.
func (e *engine) dialSSH() (net.Conn, error) {
	s, err := e.conn.NewSession()
	if err != nil {
		return nil, err
	}
	local, remote := net.Pipe()
	s.Stdin, s.Stdout, s.Stderr = remote, remote, e.log
	if err := s.Start(remoteCommand("", "system", "dial-stdio")); err != nil {
		s.Close()
		local.Close()
		remote.Close()
		return nil, err
	}
	go func() {
		s.Wait()
		remote.Close()
		s.Close()
	}()
	return local, nil
}
