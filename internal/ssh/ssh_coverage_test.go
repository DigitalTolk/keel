package ssh

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// writeKeyFile generates an ed25519 private key and writes it in PEM form.
func writeKeyFile(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDialWithKeyFile(t *testing.T) {
	addr, _ := startTestServer(t, echoHandler)
	tgt := dialTarget(t, addr, "bofh")
	key := writeKeyFile(t)

	client, err := Dial(tgt, DialOptions{KeyFiles: []string{key}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial with key: %v", err)
	}
	defer client.Close()
	if out, err := client.Exec("whoami", ""); err != nil || out != "ran: whoami" {
		t.Fatalf("Exec over key auth: out=%q err=%v", out, err)
	}
}

func TestDialNoUsableCredentials(t *testing.T) {
	addr, _ := startTestServer(t, echoHandler)
	tgt := dialTarget(t, addr, "bofh")
	// No password and only an unreadable key file -> no auth methods.
	_, err := Dial(tgt, DialOptions{KeyFiles: []string{"/nonexistent/key"}, Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("expected error when no usable credentials are available")
	}
}

// startForwardingServer accepts password auth and tunnels direct-tcpip channels
// to their requested address, so it can act as a jump host.
func startForwardingServer(t *testing.T) (string, gossh.PublicKey) {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := gossh.NewSignerFromSigner(priv)
	cfg := &gossh.ServerConfig{
		PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) {
			return &gossh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveForward(conn, cfg)
		}
	}()
	return ln.Addr().String(), signer.PublicKey()
}

func serveForward(conn net.Conn, cfg *gossh.ServerConfig) {
	sconn, chans, reqs, err := gossh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sconn.Close()
	go gossh.DiscardRequests(reqs)

	for newCh := range chans {
		if newCh.ChannelType() != "direct-tcpip" {
			_ = newCh.Reject(gossh.UnknownChannelType, "only direct-tcpip")
			continue
		}
		var payload struct {
			DestAddr string
			DestPort uint32
			SrcAddr  string
			SrcPort  uint32
		}
		if err := gossh.Unmarshal(newCh.ExtraData(), &payload); err != nil {
			_ = newCh.Reject(gossh.ConnectionFailed, "bad payload")
			continue
		}
		upstream, err := net.Dial("tcp", net.JoinHostPort(payload.DestAddr, strconv.Itoa(int(payload.DestPort))))
		if err != nil {
			_ = newCh.Reject(gossh.ConnectionFailed, err.Error())
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			upstream.Close()
			continue
		}
		go gossh.DiscardRequests(chReqs)
		go func() { _, _ = io.Copy(ch, upstream); ch.Close() }()
		go func() { _, _ = io.Copy(upstream, ch); upstream.Close() }()
	}
}

func TestDialThroughJumpHost(t *testing.T) {
	targetAddr, _ := startTestServer(t, echoHandler)
	jumpAddr, _ := startForwardingServer(t)

	jumpHost, jumpPortStr, _ := net.SplitHostPort(jumpAddr)
	jumpPort, _ := strconv.Atoi(jumpPortStr)
	target := dialTarget(t, targetAddr, "bofh")

	client, err := Dial(target, DialOptions{
		Password: "pw",
		JumpHost: "bofh@" + jumpHost + "#" + strconv.Itoa(jumpPort),
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("Dial through jump host: %v", err)
	}
	defer client.Close()

	out, err := client.Exec("hostname", "")
	if err != nil || out != "ran: hostname" {
		t.Fatalf("Exec via jump host: out=%q err=%v", out, err)
	}
}

func TestDialJumpHostBadSpec(t *testing.T) {
	targetAddr, _ := startTestServer(t, echoHandler)
	target := dialTarget(t, targetAddr, "bofh")
	// An empty-host jump spec must fail to parse.
	_, err := Dial(target, DialOptions{Password: "pw", JumpHost: "bofh@#22", Timeout: 2 * time.Second})
	if err == nil {
		t.Fatal("expected error for invalid jump host spec")
	}
}

func TestDialJumpHostUnreachable(t *testing.T) {
	targetAddr, _ := startTestServer(t, echoHandler)
	target := dialTarget(t, targetAddr, "bofh")
	// Jump host points at a closed port.
	_, err := Dial(target, DialOptions{Password: "pw", JumpHost: "bofh@127.0.0.1#1", Timeout: 1 * time.Second})
	if err == nil {
		t.Fatal("expected error dialing an unreachable jump host")
	}
}

func TestDialTunnelFailure(t *testing.T) {
	jumpAddr, _ := startForwardingServer(t)
	jh, jp, _ := net.SplitHostPort(jumpAddr)
	jpN, _ := strconv.Atoi(jp)
	// Target port is closed, so the tunnel through the jump host fails.
	target := Target{User: "bofh", Host: "127.0.0.1", Port: 1}
	_, err := Dial(target, DialOptions{
		Password: "pw",
		JumpHost: "bofh@" + jh + "#" + strconv.Itoa(jpN),
		Timeout:  2 * time.Second,
	})
	if err == nil {
		t.Fatal("expected tunnel failure to a closed target")
	}
}

func TestScanHostKeyConnectError(t *testing.T) {
	// Port 1 on localhost should refuse / time out quickly.
	if _, err := ScanHostKey("127.0.0.1", 1, 1*time.Second); err == nil {
		t.Fatal("expected connect error scanning an unreachable port")
	}
}

func TestDialUsesDefaultKeyFromHome(t *testing.T) {
	addr, _ := startTestServer(t, echoHandler)
	tgt := dialTarget(t, addr, "bofh")

	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, _ := gossh.MarshalPrivateKey(priv, "")
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}

	// No password and no explicit key files -> default key discovery.
	client, err := Dial(tgt, DialOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial with default key: %v", err)
	}
	defer client.Close()
	if _, err := client.Exec("id", ""); err != nil {
		t.Fatalf("Exec: %v", err)
	}
}

func TestDialConnectionRefused(t *testing.T) {
	tgt := Target{User: "bofh", Host: "127.0.0.1", Port: 1}
	if _, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 1 * time.Second}); err == nil {
		t.Fatal("expected dial error to an unreachable port")
	}
}

// startStderrServer answers exec requests by writing to the channel's stderr
// stream and exiting non-zero, so Exec's stderr-in-error branch is exercised.
func startStderrServer(t *testing.T) string {
	t.Helper()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	signer, _ := gossh.NewSignerFromSigner(priv)
	cfg := &gossh.ServerConfig{
		PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) {
			return &gossh.Permissions{}, nil
		},
	}
	cfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				sconn, chans, reqs, err := gossh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer sconn.Close()
				go gossh.DiscardRequests(reqs)
				for newCh := range chans {
					if newCh.ChannelType() != "session" {
						_ = newCh.Reject(gossh.UnknownChannelType, "")
						continue
					}
					ch, chReqs, _ := newCh.Accept()
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.WantReply {
								_ = req.Reply(req.Type == "exec", nil)
							}
							if req.Type == "exec" {
								_, _ = ch.Stderr().Write([]byte("boom on the server"))
								_, _ = ch.SendRequest("exit-status", false, gossh.Marshal(struct{ S uint32 }{2}))
								return
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().String()
}

func TestExecStderrIncludedInError(t *testing.T) {
	addr := startStderrServer(t)
	tgt := dialTarget(t, addr, "bofh")
	client, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	_, err = client.Exec("failing-cmd", "")
	if err == nil {
		t.Fatal("expected error for failing command")
	}
	if !strings.Contains(err.Error(), "boom on the server") {
		t.Errorf("error should include server stderr, got %q", err.Error())
	}
}

// TestExecErrorsOmitTheCommand verifies a failure never repeats the command: it
// can carry anything the caller put in it, and the caller's own wrapping says
// which step failed.
func TestExecErrorsOmitTheCommand(t *testing.T) {
	addr := startStderrServer(t)
	tgt := dialTarget(t, addr, "bofh")
	client, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	const cmd = "echo 'hunter2' | sudo -S true"
	if _, err := client.Exec(cmd, ""); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("Exec error should not repeat the command, got %v", err)
	}
	if err := client.ExecStream(cmd, "", io.Discard); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("ExecStream error should not repeat the command, got %v", err)
	}
}

func TestExecStreamWritesOutput(t *testing.T) {
	addr, _ := startTestServer(t, func(cmd, stdin string) (string, int) { return "out-line\n", 0 })
	tgt := dialTarget(t, addr, "bofh")
	client, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	var sb strings.Builder
	if err := client.ExecStream("ls", "", &sb); err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	if !strings.Contains(sb.String(), "out-line") {
		t.Errorf("ExecStream output = %q, want it to contain out-line", sb.String())
	}
}

func TestExecStreamWritesStdin(t *testing.T) {
	addr, _ := startTestServer(t, func(cmd, stdin string) (string, int) { return "read: " + stdin, 0 })
	tgt := dialTarget(t, addr, "bofh")
	client, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	var sb strings.Builder
	if err := client.ExecStream("sudo -S true", "s3cret\n", &sb); err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	if sb.String() != "read: s3cret\n" {
		t.Errorf("ExecStream output = %q, want the stdin echoed back", sb.String())
	}
}

func TestExecStreamNonZeroIsError(t *testing.T) {
	addr, _ := startTestServer(t, func(cmd, stdin string) (string, int) { return "x", 2 })
	tgt := dialTarget(t, addr, "bofh")
	client, err := Dial(tgt, DialOptions{Password: "pw", Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	if err := client.ExecStream("boom", "", io.Discard); err == nil {
		t.Fatal("ExecStream: want error on non-zero exit, got nil")
	}
}

func TestUpsertKnownHostsLineWhitespaceFirstField(t *testing.T) {
	// A line whose first field is empty exercises firstField's empty branch.
	out := UpsertKnownHostsLine([]byte("real.host ssh-rsa KEEP\n"), "   ")
	if len(out) == 0 {
		t.Fatal("expected non-empty output")
	}
}

// writeKeyAt generates an ed25519 private key and writes it in PEM form to path.
func writeKeyAt(t *testing.T, path string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A key file typed into the guided form arrives as "~/.ssh/name": no shell has
// expanded it, so Dial has to.
func TestDialExpandsTildeInKeyFile(t *testing.T) {
	addr, _ := startTestServer(t, echoHandler)
	tgt := dialTarget(t, addr, "bofh")

	home := t.TempDir()
	t.Setenv("HOME", home)
	writeKeyAt(t, filepath.Join(home, ".ssh", "cicd"))

	client, err := Dial(tgt, DialOptions{KeyFiles: []string{"~/.ssh/cicd"}, Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("Dial with ~/ key file: %v", err)
	}
	defer client.Close()
	if out, err := client.Exec("whoami", ""); err != nil || out != "ran: whoami" {
		t.Fatalf("Exec over key auth: out=%q err=%v", out, err)
	}
}

func TestDialReportsMissingKeyFile(t *testing.T) {
	tgt := Target{User: "bofh", Host: "127.0.0.1", Port: 1}
	missing := filepath.Join(t.TempDir(), "nope")

	_, err := Dial(tgt, DialOptions{KeyFiles: []string{missing}, Timeout: time.Second})
	if err == nil {
		t.Fatal("expected an error for a missing key file")
	}
	if !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "no such file") {
		t.Errorf("error must name the key file and why it failed, got: %v", err)
	}
}

func TestDialReportsUnparsableKeyFile(t *testing.T) {
	tgt := Target{User: "bofh", Host: "127.0.0.1", Port: 1}
	bad := filepath.Join(t.TempDir(), "bad")
	if err := os.WriteFile(bad, []byte("not a private key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "nope")

	_, err := Dial(tgt, DialOptions{KeyFiles: []string{bad, missing}, Timeout: time.Second})
	if err == nil {
		t.Fatal("expected an error for an unparsable key file")
	}
	if !strings.Contains(err.Error(), "parse "+bad) {
		t.Errorf("error must name the unparsable key file, got: %v", err)
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error must name every key file that failed, got: %v", err)
	}
}

// With no key files given, the default keys are only tried: one that is not
// there is not worth reporting.
func TestDialNoDefaultKeys(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	tgt := Target{User: "bofh", Host: "127.0.0.1", Port: 1}

	_, err := Dial(tgt, DialOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("expected an error with no password and no keys")
	}
	if !strings.Contains(err.Error(), "set a password or an identity") {
		t.Errorf("error should say how to supply credentials, got: %v", err)
	}
	if strings.Contains(err.Error(), "id_ed25519") {
		t.Errorf("an absent default key should not be reported, got: %v", err)
	}
}

// A default key that is there but cannot be used is the reason auth fails.
func TestDialReportsUnusableDefaultKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	def := filepath.Join(home, ".ssh", "id_ed25519")
	if err := os.MkdirAll(filepath.Dir(def), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(def, []byte("not a private key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tgt := Target{User: "bofh", Host: "127.0.0.1", Port: 1}

	_, err := Dial(tgt, DialOptions{Timeout: time.Second})
	if err == nil {
		t.Fatal("expected an error for an unusable default key")
	}
	if !strings.Contains(err.Error(), "parse "+def) {
		t.Errorf("error must name the unusable default key, got: %v", err)
	}
}

func TestIsPrivateKey(t *testing.T) {
	real, err := os.ReadFile(writeKeyFile(t))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"openssh private key", real, true},
		{"encrypted pkcs8", pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte("x")}), true},
		{"pem public key", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")}), false},
		{"authorized_keys line", []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5 a@b\n"), false},
		{"empty", nil, false},
	}
	for _, c := range cases {
		if got := IsPrivateKey(c.data); got != c.want {
			t.Errorf("IsPrivateKey(%s) = %v, want %v", c.name, got, c.want)
		}
	}
}
