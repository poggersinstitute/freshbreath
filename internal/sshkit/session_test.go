package sshkit

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// A manager holding one session for user 7, without live connections —
// enough to exercise lookup, ownership and the reopen path up to the dial.
func testManager(expiresAt time.Time) *SessionManager {
	m := NewSessionManager(NewAgentManager(), nil, time.Hour)
	m.sessions["s1"] = &Session{ID: "s1", UserID: 7, Host: "example.com", Port: 22, ExpiresAt: expiresAt}
	return m
}

func TestSessionGetAnswersOnlyItsOwner(t *testing.T) {
	m := testManager(time.Now().Add(time.Hour))
	if _, err := m.Get("s1", 7); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if _, err := m.Get("s1", 8); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("other user: err = %v, want ErrSessionNotFound", err)
	}
	if err := m.Close("s1", 8); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("other user close: err = %v, want ErrSessionNotFound", err)
	}
}

// Past its TTL with no agent key loaded, the reopen asks for a login and
// the id stays reopenable.
func TestExpiredSessionReopenNeedsAgentKey(t *testing.T) {
	m := testManager(time.Now().Add(-time.Minute))
	if _, err := m.Get("s1", 7); !errors.Is(err, ErrNoKey) {
		t.Fatalf("err = %v, want ErrNoKey", err)
	}
	if !m.sessions["s1"].closed {
		t.Fatal("expired session's connections were not shut")
	}
	if _, err := m.Get("s1", 7); !errors.Is(err, ErrNoKey) {
		t.Fatalf("second try: err = %v, want ErrNoKey (id should still be held)", err)
	}
}

func TestExpireSessionsForgetsAfterReopenWindow(t *testing.T) {
	m := testManager(time.Now().Add(-time.Minute))
	m.ExpireSessions()
	if _, ok := m.sessions["s1"]; !ok {
		t.Fatal("session forgotten inside its reopen window")
	}
	m.sessions["s1"].ExpiresAt = time.Now().Add(-reopenWindow - time.Minute)
	m.ExpireSessions()
	if _, err := m.Get("s1", 7); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("err = %v, want ErrSessionNotFound", err)
	}
}

// ── Command exec ──

// dialFakeSession connects a real client to the fake host and returns a
// Session riding that connection, the way SessionManager hands one out.
func dialFakeSession(t *testing.T, addr string, signer ssh.Signer) *Session {
	t.Helper()
	client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
		User:            "deploy",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("dial fake host: %v", err)
	}
	t.Cleanup(func() { client.Close() })
	return &Session{SSHClient: client}
}

// A command's own streams and exit status come back as a result — a
// nonzero exit is a completed command, not an error.
func TestRunCommandReturnsStreamsAndExitCode(t *testing.T) {
	_, userKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate user key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(userKey)
	if err != nil {
		t.Fatalf("user signer: %v", err)
	}
	script := func(cmd string) execReply {
		switch cmd {
		case "uptime":
			return execReply{stdout: "up 3 days\n"}
		case "deploy --dry-run":
			return execReply{stdout: "step 1\n", stderr: "warn: cache stale\n", code: 3}
		default:
			return execReply{stderr: "no such command\n", code: 127}
		}
	}
	addr := startFakeSSH(t, signer.PublicKey(), script)
	session := dialFakeSession(t, addr, signer)

	res, err := session.RunCommand(context.Background(), "uptime")
	if err != nil {
		t.Fatalf("uptime: %v", err)
	}
	if res.Stdout != "up 3 days\n" || res.Stderr != "" || res.ExitCode != 0 || res.Truncated {
		t.Fatalf("uptime result = %+v", res)
	}

	// Same session, second channel — a session runs many commands.
	res, err = session.RunCommand(context.Background(), "deploy --dry-run")
	if err != nil {
		t.Fatalf("nonzero exit should be a result, not an error: %v", err)
	}
	if res.ExitCode != 3 || res.Stdout != "step 1\n" || res.Stderr != "warn: cache stale\n" || res.Truncated {
		t.Fatalf("deploy result = %+v", res)
	}
}

// A stream past execOutMax is drained, not kept: the command still runs
// to its exit status, and the result says it was cut.
func TestRunCommandTruncatesRunawayOutput(t *testing.T) {
	_, userKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate user key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(userKey)
	if err != nil {
		t.Fatalf("user signer: %v", err)
	}
	script := func(cmd string) execReply {
		return execReply{stdout: strings.Repeat("a", execOutMax+5)}
	}
	addr := startFakeSSH(t, signer.PublicKey(), script)
	session := dialFakeSession(t, addr, signer)

	res, err := session.RunCommand(context.Background(), "gush")
	if err != nil {
		t.Fatalf("gush: %v", err)
	}
	if len(res.Stdout) != execOutMax || !res.Truncated {
		t.Fatalf("stdout len %d truncated %v, want %d and true", len(res.Stdout), res.Truncated, execOutMax)
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit code = %d, want 0 (the command finished)", res.ExitCode)
	}
}

// A command that never ends is cut off by its context: the channel
// closes, the wait unblocks, and the caller gets their ctx error back.
func TestRunCommandContextCancelsHangingCommand(t *testing.T) {
	_, userKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate user key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(userKey)
	if err != nil {
		t.Fatalf("user signer: %v", err)
	}
	script := func(cmd string) execReply {
		return execReply{noExit: true, hold: true}
	}
	addr := startFakeSSH(t, signer.PublicKey(), script)
	session := dialFakeSession(t, addr, signer)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	_, err = session.RunCommand(ctx, "hang")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want DeadlineExceeded", err)
	}
}

// A command that ends without reporting a status is an error, not a
// zero-exit success.
func TestRunCommandExitMissingIsError(t *testing.T) {
	_, userKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate user key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(userKey)
	if err != nil {
		t.Fatalf("user signer: %v", err)
	}
	script := func(cmd string) execReply {
		return execReply{noExit: true}
	}
	addr := startFakeSSH(t, signer.PublicKey(), script)
	session := dialFakeSession(t, addr, signer)

	_, err = session.RunCommand(context.Background(), "vanish")
	var missing *ssh.ExitMissingError
	if !errors.As(err, &missing) {
		t.Fatalf("err = %v, want *ssh.ExitMissingError", err)
	}
}
