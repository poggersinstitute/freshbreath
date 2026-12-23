package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"poggers.institute/freshbreath/internal/db"
	"poggers.institute/freshbreath/internal/sshkit"
)

// The exec route end to end: a real in-process SSH host, a real session
// opened through SessionManager (which also opens SFTP on it), and the
// same authWrap + ssh-service gate the other session routes sit behind.

// fakeReply is what the fake host does with one command.
type fakeReply struct {
	stdout, stderr string
	code           uint32
	hold           bool // never report an exit status, never close (a hung command)
}

// startFakeSSHHost is sshkit's fake SSH server plus the SFTP handshake
// SessionManager.dial performs on connect: the subsystem request is
// accepted and the client's INIT packet answered with a VERSION one.
func startFakeSSHHost(t *testing.T, authorized ssh.PublicKey, script func(cmd string) fakeReply) (host string, port int) {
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
			go serveFakeHostConn(conn, cfg, script)
		}
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split addr: %v", err)
	}
	port, _ = strconv.Atoi(portStr)
	return host, port
}

func serveFakeHostConn(conn net.Conn, cfg *ssh.ServerConfig, script func(cmd string) fakeReply) {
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
		go serveFakeHostSession(ch, creqs, script)
	}
}

func serveFakeHostSession(ch ssh.Channel, creqs <-chan *ssh.Request, script func(cmd string) fakeReply) {
	for req := range creqs {
		switch req.Type {
		case "subsystem":
			var payload struct{ Name string }
			if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.Name != "sftp" {
				req.Reply(false, nil)
				continue
			}
			req.Reply(true, nil)
			// Drain the client's INIT packet and answer with a bare
			// VERSION packet (type 2, version 3) — enough for
			// sftp.NewClient to come up.
			hdr := make([]byte, 4)
			if _, err := io.ReadFull(ch, hdr); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, ch, int64(binary.BigEndian.Uint32(hdr))); err != nil {
				return
			}
			ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3})
			// Hold the channel: keep draining until the client closes its
			// stdin, then close — a real sftp server exits on stdin EOF, and
			// the client's recv loop needs the channel EOF to finish its
			// own Close.
			io.Copy(io.Discard, ch)
			ch.Close()
			return

		case "exec":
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
			if !reply.hold {
				ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{reply.code}))
				ch.Close()
			}
			return

		default:
			req.Reply(false, nil)
		}
	}
}

// execTestServer is a test server with a session manager, an app with
// the ssh service linked, and one user's key loaded in the agent.
type execTestServer struct {
	srv   *Server
	user  *db.User
	rec   *db.AuthRecord
	token string
	nonce string
}

func newExecTestServer(t *testing.T, keyInfo *sshkit.SSHKeyInfo, keyPassphrase string) *execTestServer {
	t.Helper()
	srv := newTestServer(t)
	srv.sessionMgr = sshkit.NewSessionManager(srv.agentMgr, srv.store, time.Hour)
	t.Cleanup(srv.sessionMgr.Stop)

	user, err := srv.store.CreateUser("Exec User", "exec@example.com", "Admin", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	// The app and its ssh-service link go up while the server is still in
	// setup mode; configuring admin_auth_service turns real token checks on.
	svcID, err := srv.store.EnsureSSHService()
	if err != nil {
		t.Fatalf("ssh service: %v", err)
	}
	nonce := createApp(t, srv, "exec-test")
	if err := srv.store.SetAppServiceAllowed(nonce, svcID, true); err != nil {
		t.Fatalf("link ssh service: %v", err)
	}

	rec := newAuthRecord(t, srv, "exec-test-auth", db.AuthOIDC,
		db.AuthDescriptor{Issuer: "https://exec-test.example", Provider: "exec-test"})
	if err := srv.store.SetSetting("admin_auth_service", strconv.FormatInt(rec.ID, 10)); err != nil {
		t.Fatalf("set admin_auth_service: %v", err)
	}
	token, err := srv.mintFreshbreathToken(subjectForUser(user), user.Email, "Admin", user.Name, rec.ID, rec.ID, nil, nil, true)
	if err != nil {
		t.Fatalf("mint token: %v", err)
	}
	if err := srv.agentMgr.AddKey(user.ID, keyInfo, keyPassphrase, time.Hour); err != nil {
		t.Fatalf("load agent key: %v", err)
	}

	return &execTestServer{srv: srv, user: user, rec: rec, token: token, nonce: nonce}
}

func (e *execTestServer) headers() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + e.token,
		"X-App-Nonce":   e.nonce,
	}
}

// openSession opens an SSH session to the fake host through the API.
func (e *execTestServer) openSession(t *testing.T, host string, port int) string {
	t.Helper()
	body := fmt.Sprintf(`{"host": %q, "port": %d, "username": "deploy"}`, host, port)
	rr := testRequest(t, e.srv, "POST", "/api/ssh/sessions", strings.NewReader(body), e.headers())
	if rr.Code != 200 {
		t.Fatalf("open session: %d %s", rr.Code, rr.Body.String())
	}
	var opened map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &opened); err != nil {
		t.Fatalf("open session body: %v", err)
	}
	sid, _ := opened["sessionId"].(string)
	if sid == "" {
		t.Fatalf("no sessionId in %s", rr.Body.String())
	}
	return sid
}

func TestSSHExecRunsCommandOverSession(t *testing.T) {
	script := func(cmd string) fakeReply {
		switch cmd {
		case "uptime":
			return fakeReply{stdout: "up 3 days\n"}
		case "deploy --dry-run":
			return fakeReply{stdout: "step 1\n", stderr: "warn: cache stale\n", code: 3}
		default:
			return fakeReply{stderr: "no such command\n", code: 127}
		}
	}

	keyInfo, err := sshkit.GenerateSSHKey("hunter2")
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(keyInfo.PublicKey))
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	host, port := startFakeSSHHost(t, pubKey, script)
	e := newExecTestServer(t, keyInfo, "hunter2")
	sessionID := e.openSession(t, host, port)

	// A zero-exit command: its streams come back in a 200.
	rr := testRequest(t, e.srv, "POST", "/api/ssh/sessions/"+sessionID+"/exec",
		strings.NewReader(`{"command":"uptime"}`), e.headers())
	if rr.Code != 200 {
		t.Fatalf("exec uptime: %d %s", rr.Code, rr.Body.String())
	}
	var res map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("uptime body: %v", err)
	}
	if res["stdout"] != "up 3 days\n" || res["stderr"] != "" || res["exitCode"].(float64) != 0 || res["truncated"] != false {
		t.Fatalf("uptime result = %v", res)
	}

	// A failing command is still a completed command: exit code 3 in a 200.
	rr = testRequest(t, e.srv, "POST", "/api/ssh/sessions/"+sessionID+"/exec",
		strings.NewReader(`{"command":"deploy --dry-run"}`), e.headers())
	if rr.Code != 200 {
		t.Fatalf("exec deploy: %d %s", rr.Code, rr.Body.String())
	}
	json.Unmarshal(rr.Body.Bytes(), &res)
	if res["exitCode"].(float64) != 3 || res["stdout"] != "step 1\n" || res["stderr"] != "warn: cache stale\n" {
		t.Fatalf("deploy result = %v", res)
	}

	// Both runs are audited, with the command in the target.
	targets := auditTargets(t, e.srv, e.token, "ssh_exec")
	if len(targets) != 2 {
		t.Fatalf("ssh_exec audit entries = %v, want two", targets)
	}
	joined := strings.Join(targets, "|")
	if !strings.Contains(joined, "uptime") || !strings.Contains(joined, "deploy --dry-run") {
		t.Fatalf("ssh_exec audit targets = %v", targets)
	}
}

func TestSSHExecRouteErrors(t *testing.T) {
	script := func(cmd string) fakeReply {
		return fakeReply{stdout: "ok\n"}
	}
	keyInfo, err := sshkit.GenerateSSHKey("hunter2")
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pubKey, _, _, _, err := ssh.ParseAuthorizedKey([]byte(keyInfo.PublicKey))
	if err != nil {
		t.Fatalf("parse public key: %v", err)
	}
	host, port := startFakeSSHHost(t, pubKey, script)
	e := newExecTestServer(t, keyInfo, "hunter2")
	sessionID := e.openSession(t, host, port)

	// Unknown session id → the machine-readable session_not_found.
	rr := testRequest(t, e.srv, "POST", "/api/ssh/sessions/no-such-session/exec",
		strings.NewReader(`{"command":"uptime"}`), e.headers())
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "session_not_found") {
		t.Fatalf("unknown session: %d %s, want 404 session_not_found", rr.Code, rr.Body.String())
	}

	// Missing command → 400.
	rr = testRequest(t, e.srv, "POST", "/api/ssh/sessions/"+sessionID+"/exec",
		strings.NewReader(`{}`), e.headers())
	if rr.Code != 400 {
		t.Fatalf("missing command: %d, want 400", rr.Code)
	}

	// Not POST → 405.
	rr = testRequest(t, e.srv, "GET", "/api/ssh/sessions/"+sessionID+"/exec", nil, e.headers())
	if rr.Code != 405 {
		t.Fatalf("GET exec: %d, want 405", rr.Code)
	}

	// No nonce → 401 before anything else runs.
	rr = testRequest(t, e.srv, "POST", "/api/ssh/sessions/"+sessionID+"/exec",
		strings.NewReader(`{"command":"uptime"}`), map[string]string{"Authorization": "Bearer " + e.token})
	if rr.Code != 401 {
		t.Fatalf("no nonce: %d, want 401", rr.Code)
	}

	// A session answers only to the user who opened it.
	other, err := e.srv.store.CreateUser("Other User", "other@example.com", "Admin", "Active")
	if err != nil {
		t.Fatalf("create other user: %v", err)
	}
	otherToken, err := e.srv.mintFreshbreathToken(subjectForUser(other), other.Email, "Admin", other.Name, e.rec.ID, e.rec.ID, nil, nil, true)
	if err != nil {
		t.Fatalf("mint other token: %v", err)
	}
	rr = testRequest(t, e.srv, "POST", "/api/ssh/sessions/"+sessionID+"/exec",
		strings.NewReader(`{"command":"uptime"}`),
		map[string]string{"Authorization": "Bearer " + otherToken, "X-App-Nonce": e.nonce})
	if rr.Code != 404 || !strings.Contains(rr.Body.String(), "session_not_found") {
		t.Fatalf("other user's session: %d %s, want 404 session_not_found", rr.Code, rr.Body.String())
	}
}

// auditTargets returns the audit log's target strings for one action.
func auditTargets(t *testing.T, srv *Server, token, action string) []string {
	t.Helper()
	rr := testRequest(t, srv, "GET", "/api/audit", nil,
		map[string]string{"Authorization": "Bearer " + token})
	if rr.Code != 200 {
		t.Fatalf("audit: %d %s", rr.Code, rr.Body.String())
	}
	var res struct {
		Entries []struct {
			Action string `json:"action"`
			Target string `json:"target"`
		} `json:"audit"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatalf("audit body: %v", err)
	}
	var out []string
	for _, e := range res.Entries {
		if e.Action == action {
			out = append(out, e.Target)
		}
	}
	return out
}
