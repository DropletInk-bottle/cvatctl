package cvat

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Exercise password authentication and multiple channels without a system sshd.
func TestPasswordSSH(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, p []byte) (*ssh.Permissions, error) {
		if c.User() != "tester" || string(p) != "test-password" {
			return nil, errors.New("bad login")
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			raw.SetDeadline(time.Now().Add(10 * time.Second))
			server, channels, requests, err := ssh.NewServerConn(raw, cfg)
			if err != nil {
				continue
			}
			defer server.Close()
			go ssh.DiscardRequests(requests)
			for channel := range channels {
				ch, reqs, err := channel.Accept()
				if err != nil {
					return
				}
				go serveTestChannel(ch, reqs)
			}
			return
		}
	}()
	prompts := 0
	prompt := func() (string, error) { prompts++; return "test-password", nil }
	reject := func(string, net.Addr, ssh.PublicKey) error { return errors.New("untrusted") }
	addr := listener.Addr().String()
	if _, err := dialPassword(t.Context(), addr, "tester", reject, prompt); err == nil || prompts != 0 {
		t.Fatal("expected host verification before prompt")
	}
	client, err := dialPassword(t.Context(), addr, "tester", ssh.FixedHostKey(signer.PublicKey()), prompt)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	store, err := openStorage(t.Context(), location{host: "test"}, client, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	e := engine{conn: client, host: "test", log: io.Discard}
	stream, err := e.dialSSH()
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var reply [4]byte
	if _, err := io.ReadFull(stream, reply[:]); err != nil || string(reply[:]) != "ping" {
		t.Fatalf("dial-stdio: %q %v", reply, err)
	}
	data := []byte{0, 255, 10, 13}
	var buf bytes.Buffer
	if err := e.run(t.Context(), "", bytes.NewReader(data), &buf, "run", "-i"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), data) || prompts != 1 {
		t.Fatalf("output %x, prompts %d", buf.Bytes(), prompts)
	}
}

func serveTestChannel(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	r := <-reqs
	if r == nil {
		return
	}
	var req struct{ Command string }
	if ssh.Unmarshal(r.Payload, &req) != nil {
		return
	}
	if r.Type == "subsystem" && req.Command == "sftp" {
		r.Reply(true, nil)
		server := sftp.NewRequestServer(ch, sftp.InMemHandler())
		defer server.Close()
		server.Serve()
		return
	}
	if r.Type != "exec" || (req.Command != "exec docker system dial-stdio" && req.Command != "exec docker run -i") {
		r.Reply(false, nil)
		return
	}
	r.Reply(true, nil)
	io.Copy(ch, ch)
	ch.SendRequest("exit-status", false, make([]byte, 4))
}
