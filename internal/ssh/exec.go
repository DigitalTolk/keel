package ssh

import (
	"bytes"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// DialOptions controls how Dial authenticates and connects.
//
// If Password is set, password authentication is used (replacing the sshpass
// dependency). Otherwise KeyFiles (or, if empty, the user's default key at
// ~/.ssh/id_ed25519 / id_rsa) are used; a leading ~ in a key file is expanded.
// JumpHost, when set, is dialed first and the final connection is tunneled
// through it (the -J equivalent).
type DialOptions struct {
	Password        string
	KeyFiles        []string
	JumpHost        string
	Timeout         time.Duration
	HostKeyCallback gossh.HostKeyCallback // defaults to insecure (matches StrictHostKeyChecking=no)
}

// Client is a connected SSH session factory.
type Client struct {
	conn *gossh.Client
	jump *gossh.Client // non-nil when tunneling through a jump host
}

func (o DialOptions) authMethods() ([]gossh.AuthMethod, error) {
	if o.Password != "" {
		return []gossh.AuthMethod{gossh.Password(o.Password)}, nil
	}

	// Key files the caller named must work, so every failure is reported. The
	// default keys are only tried: one that is not there is skipped silently.
	keyFiles := o.KeyFiles
	named := len(keyFiles) > 0
	if !named {
		home, err := os.UserHomeDir()
		if err == nil {
			for _, name := range []string{"id_ed25519", "id_rsa"} {
				keyFiles = append(keyFiles, home+"/.ssh/"+name)
			}
		}
	}

	var signers []gossh.Signer
	var failed []string
	for _, kf := range keyFiles {
		// A path from the guided form or --identity=~/key reaches us unexpanded.
		kf = ExpandHome(kf)
		data, err := os.ReadFile(kf)
		if err != nil {
			if named || !errors.Is(err, fs.ErrNotExist) {
				failed = append(failed, err.Error())
			}
			continue
		}
		signer, err := gossh.ParsePrivateKey(data)
		if err != nil {
			failed = append(failed, fmt.Sprintf("parse %s: %v", kf, err))
			continue
		}
		signers = append(signers, signer)
	}
	if len(signers) == 0 {
		if len(failed) > 0 {
			return nil, fmt.Errorf("no usable ssh identity: %s", strings.Join(failed, "; "))
		}
		return nil, errors.New("no usable ssh credentials (set a password or an identity)")
	}
	return []gossh.AuthMethod{gossh.PublicKeys(signers...)}, nil
}

// IsPrivateKey reports whether data holds a PEM-armored private key (OpenSSH,
// PKCS#1, PKCS#8 or EC, encrypted or not).
func IsPrivateKey(data []byte) bool {
	block, _ := pem.Decode(data)
	return block != nil && strings.HasSuffix(block.Type, "PRIVATE KEY")
}

func (o DialOptions) clientConfig(user string) (*gossh.ClientConfig, error) {
	auth, err := o.authMethods()
	if err != nil {
		return nil, err
	}
	hkcb := o.HostKeyCallback
	if hkcb == nil {
		hkcb = gossh.InsecureIgnoreHostKey()
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return &gossh.ClientConfig{
		User:            user,
		Auth:            auth,
		HostKeyCallback: hkcb,
		Timeout:         timeout,
	}, nil
}

// Dial connects to the target, optionally through a jump host.
func Dial(t Target, opts DialOptions) (*Client, error) {
	cfg, err := opts.clientConfig(t.User)
	if err != nil {
		return nil, err
	}

	if opts.JumpHost == "" {
		conn, err := gossh.Dial("tcp", t.Addr(), cfg)
		if err != nil {
			return nil, fmt.Errorf("dial %s: %w", t.Addr(), err)
		}
		return &Client{conn: conn}, nil
	}

	jt, err := ParseTarget(opts.JumpHost)
	if err != nil {
		return nil, fmt.Errorf("jump host: %w", err)
	}
	jumpCfg, err := opts.clientConfig(jt.User)
	if err != nil {
		return nil, err
	}
	jumpConn, err := gossh.Dial("tcp", jt.Addr(), jumpCfg)
	if err != nil {
		return nil, fmt.Errorf("dial jump host %s: %w", jt.Addr(), err)
	}
	netConn, err := jumpConn.Dial("tcp", t.Addr())
	if err != nil {
		jumpConn.Close()
		return nil, fmt.Errorf("tunnel to %s via jump host: %w", t.Addr(), err)
	}
	ncc, chans, reqs, err := gossh.NewClientConn(netConn, t.Addr(), cfg)
	if err != nil {
		jumpConn.Close()
		return nil, fmt.Errorf("handshake with %s via jump host: %w", t.Addr(), err)
	}
	return &Client{conn: gossh.NewClient(ncc, chans, reqs), jump: jumpConn}, nil
}

// Exec runs a single command with stdin as its standard input and returns its
// trimmed stdout. A non-zero exit status is returned as an error including any
// stderr output. Errors never repeat the command: it can carry anything the
// caller put in it, and the caller's own wrapping names the step that failed.
func (c *Client) Exec(cmd, stdin string) (string, error) {
	session, err := c.conn.NewSession()
	if err != nil {
		return "", fmt.Errorf("new session: %w", err)
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdin = strings.NewReader(stdin)
	session.Stdout = &stdout
	session.Stderr = &stderr

	if err := session.Run(cmd); err != nil {
		if msg := trimNL(stderr.String()); msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return trimNL(stdout.String()), nil
}

// ExecStream runs a single command with stdin as its standard input, streaming
// its combined stdout+stderr to w as it arrives (rather than buffering it). A
// non-zero exit status is returned as an error, which, as with Exec, leaves the
// command out. Used to surface live host output during provisioning.
func (c *Client) ExecStream(cmd, stdin string, w io.Writer) error {
	session, err := c.conn.NewSession()
	if err != nil {
		return fmt.Errorf("new session: %w", err)
	}
	defer session.Close()

	session.Stdin = strings.NewReader(stdin)
	session.Stdout = w
	session.Stderr = w
	return session.Run(cmd)
}

// Close releases the connection and any jump-host connection.
func (c *Client) Close() error {
	var err error
	if c.conn != nil {
		err = c.conn.Close()
	}
	if c.jump != nil {
		_ = c.jump.Close()
	}
	return err
}

func trimNL(s string) string {
	return string(bytes.TrimRight([]byte(s), "\r\n"))
}
