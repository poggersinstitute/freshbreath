package sshkit

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"testing"

	"golang.org/x/crypto/ssh"
)

// execReply is what the fake SSH host does with one command: emit stdout
// and stderr, report code as the exit status (unless noExit), and hold
// the channel open instead of closing it (a command that never ends).
type execReply struct {
	stdout, stderr string
	code           uint32
	noExit, hold   bool
}

// startFakeSSH runs a real in-process SSH server: a full protocol
// handshake, public-key auth against authorized, and scripted exec
// replies. The caller dials it with InsecureIgnoreHostKey — TOFU is
// SessionManager's business, not the command runner's.
func startFakeSSH(t *testing.T, authorized ssh.PublicKey, script func(cmd string) execReply) string {
	t.Helper()

	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, fmt.Errorf("unknown key")
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFakeConn(conn, cfg, script)
		}
	}()
	return ln.Addr().String()
}

func serveFakeConn(conn net.Conn, cfg *ssh.ServerConfig, script func(cmd string) execReply) {
	sconn, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		conn.Close()
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)
	for newChan := range chans {
		if newChan.ChannelType() != "session" {
			newChan.Reject(ssh.Prohibited, "no such channel")
			continue
		}
		ch, creqs, err := newChan.Accept()
		if err != nil {
			continue
		}
		go serveFakeSession(ch, creqs, script)
	}
}

func serveFakeSession(ch ssh.Channel, creqs <-chan *ssh.Request, script func(cmd string) execReply) {
	for req := range creqs {
		if req.Type != "exec" {
			req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			req.Reply(false, nil)
			continue
		}
		req.Reply(true, nil)

		reply := script(payload.Command)
		if reply.stdout != "" {
			ch.Write([]byte(reply.stdout))
		}
		if reply.stderr != "" {
			ch.Stderr().Write([]byte(reply.stderr))
		}
		if !reply.noExit {
			ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{reply.code}))
		}
		if !reply.hold {
			ch.Close()
			return
		}
	}
}
