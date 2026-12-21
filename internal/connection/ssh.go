package connection

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// SSHOptions configures the SSH backend. The provider's Configure pass
// resolves env vars + provider attributes into this struct (see
// internal/provider/backend_select.go).
type SSHOptions struct {
	Host     string // required
	Port     int    // default 22
	Username string // required

	// Auth priority: PrivateKey (raw contents, wins over PrivateKeyPath)
	// beats PrivateKeyPath (read at Open time) beats Password (fallback).
	// Passphrase decrypts the key. All three use []byte so Close() can
	// zero the provider's copy; golang.org/x/crypto/ssh makes its own.
	PrivateKey     []byte
	PrivateKeyPath string
	Passphrase     []byte
	Password       []byte

	// KnownHostsPath is the file used for host key verification. Default:
	// ~/.ssh/known_hosts. Empty path falls back to the default. A missing
	// file is a hard error -- silently disabling host-key checking would be
	// a security regression.
	KnownHostsPath string

	// Timeout is the dial timeout. Default 30s.
	Timeout time.Duration

	// CommandTimeout bounds an individual RunScript call. Default
	// 5m. A wedged remote cmdlet surfaces as ErrTimeout instead of
	// blocking the whole apply. Set to 0 to disable.
	CommandTimeout time.Duration

	// KeepaliveInterval is how often the backend sends an SSH
	// keepalive request while the persistent client is open.
	// Default 30s. Prevents NAT/firewall mid-apply drops. Set to
	// 0 to disable.
	KeepaliveInterval time.Duration

	// PwshPath is the binary the remote shell invokes per call. Default:
	// "powershell.exe" -- universally available on Windows. Set to "pwsh"
	// or "pwsh.exe" to prefer PS 7+ if installed.
	PwshPath string

	// MaxConcurrentSessions caps in-flight RunScript calls against the
	// persistent ssh.Client. OpenSSH's per-connection MaxSessions limit
	// (default 10, often 4-6 on hardened Windows builds) rejects late
	// session opens once exceeded; the default of 4 stays under typical
	// caps. 0 uses the default; negative disables the cap (not recommended).
	MaxConcurrentSessions int
}

const (
	defaultSSHPort                  = 22
	defaultSSHTimeout               = 30 * time.Second
	defaultSSHCommandTimeout        = 5 * time.Minute
	defaultSSHKeepaliveInterval     = 30 * time.Second
	defaultSSHPwshPath              = "powershell.exe"
	defaultSSHMaxConcurrentSessions = 4
)

// sshBackend implements Connection over a single persistent ssh.Client. The
// client is established by Open and reused across RunScript calls --
// ssh.Client.NewSession is concurrency-safe, so resources can run scripts
// in parallel through one connection.
type sshBackend struct {
	opts   SSHOptions
	config *ssh.ClientConfig
	addr   string

	mu     sync.Mutex
	client *ssh.Client

	// keepaliveDone is closed by Close() to stop the keepalive loop.
	keepaliveDone chan struct{}

	// alive flips false on a failed keepalive; RunScript checks at
	// entry and lazy-reconnects. Atomic so the keepalive goroutine
	// can update without acquiring mu.
	alive atomic.Bool

	// sem caps in-flight RunScript calls so the SSH backend stays
	// under OpenSSH's per-connection MaxSessions limit. Acquired at
	// the top of RunScript, released on return -- bounds both the
	// SCP staging session and the main exec session within one slot.
	// nil means uncapped (MaxConcurrentSessions < 0).
	sem chan struct{}
}

// Compile-time assertion.
var _ Connection = (*sshBackend)(nil)

// NewSSH builds a Connection backed by ssh.Client. It resolves authentication
// methods and the known_hosts callback up-front so misconfiguration surfaces
// before Open dials. The client itself is established lazily by Open.
func NewSSH(opts SSHOptions) (Connection, error) {
	if opts.Host == "" {
		return nil, errors.New("ssh: host is required")
	}
	if opts.Username == "" {
		return nil, errors.New("ssh: username is required")
	}
	port := opts.Port
	if port == 0 {
		port = defaultSSHPort
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultSSHTimeout
	}
	commandTimeout := opts.CommandTimeout
	if commandTimeout == 0 {
		commandTimeout = defaultSSHCommandTimeout
	}
	keepalive := opts.KeepaliveInterval
	if keepalive == 0 {
		keepalive = defaultSSHKeepaliveInterval
	}

	auths, err := buildSSHAuthMethods(opts)
	if err != nil {
		return nil, err
	}
	if len(auths) == 0 {
		return nil, errors.New("ssh: no auth method configured -- " +
			"set private_key, private_key_path, or password")
	}

	hostKeyCallback, err := loadKnownHostsCallback(opts.KnownHostsPath)
	if err != nil {
		return nil, err
	}

	pwshPath := opts.PwshPath
	if pwshPath == "" {
		pwshPath = defaultSSHPwshPath
	}

	maxSessions := opts.MaxConcurrentSessions
	if maxSessions == 0 {
		maxSessions = defaultSSHMaxConcurrentSessions
	}
	var sem chan struct{}
	if maxSessions > 0 {
		sem = make(chan struct{}, maxSessions)
	}

	cfg := &ssh.ClientConfig{
		User:            opts.Username,
		Auth:            auths,
		HostKeyCallback: hostKeyCallback,
		Timeout:         timeout,
	}

	return &sshBackend{
		opts: SSHOptions{
			Host:                  opts.Host,
			Port:                  port,
			Username:              opts.Username,
			PwshPath:              pwshPath,
			Timeout:               timeout,
			CommandTimeout:        commandTimeout,
			KeepaliveInterval:     keepalive,
			MaxConcurrentSessions: maxSessions,
		},
		config: cfg,
		addr:   net.JoinHostPort(opts.Host, strconv.Itoa(port)),
		sem:    sem,
	}, nil
}

// Backend returns the lowercase identifier used for tflog field decoration.
func (b *sshBackend) Backend() string { return "ssh" }

// Open establishes the persistent ssh.Client. Idempotent -- subsequent
// calls return nil if the client is already up. Both phases honor ctx
// cancellation: net.Dialer.DialContext makes the TCP dial cancelable;
// ssh.NewClientConn doesn't accept a context, so we race it against
// ctx.Done() in a goroutine and close the underlying TCP conn to force
// the handshake to unblock if ctx fires (otherwise an operator Ctrl+C
// during `terraform apply`'s provider-configure phase would hang for
// many seconds while the OS-level read times out).
func (b *sshBackend) Open(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != nil {
		return nil
	}

	dialer := &net.Dialer{Timeout: b.config.Timeout}
	tcpConn, err := dialer.DialContext(ctx, "tcp", b.addr)
	if err != nil {
		return fmt.Errorf("ssh: dial %s: %w", b.addr, err)
	}

	type handshakeResult struct {
		sshConn ssh.Conn
		chans   <-chan ssh.NewChannel
		reqs    <-chan *ssh.Request
		err     error
	}
	done := make(chan handshakeResult, 1)
	go func() {
		c, ch, rq, err := ssh.NewClientConn(tcpConn, b.addr, b.config)
		done <- handshakeResult{c, ch, rq, err}
	}()

	select {
	case r := <-done:
		if r.err != nil {
			_ = tcpConn.Close()
			return fmt.Errorf("ssh: handshake with %s: %w", b.addr, r.err)
		}
		b.client = ssh.NewClient(r.sshConn, r.chans, r.reqs)
		b.alive.Store(true)
		// Locals here so a Close()+Open() cycle can't leak this loop onto the new client.
		if b.opts.KeepaliveInterval > 0 {
			b.keepaliveDone = make(chan struct{})
			go b.keepaliveLoop(b.client, b.keepaliveDone, b.opts.KeepaliveInterval)
		}
		return nil
	case <-ctx.Done():
		select {
		case r := <-done:
			// Handshake won the race; close ssh.Conn to send SSH_MSG_DISCONNECT, not just TCP.
			if r.err == nil && r.sshConn != nil {
				_ = r.sshConn.Close()
			} else {
				_ = tcpConn.Close()
			}
		default:
			_ = tcpConn.Close()
			<-done
		}
		return fmt.Errorf("ssh: handshake canceled: %w", ctx.Err())
	}
}

// Close shuts down the persistent client and stops the keepalive
// goroutine. Idempotent. No credential bytes to zero here -- they're
// consumed once in NewSSH (via buildSSHAuthMethods) and never carried
// onto the backend; see NewSSH for the zero-after-use hygiene path.
func (b *sshBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client == nil {
		return nil
	}
	if b.keepaliveDone != nil {
		close(b.keepaliveDone)
		b.keepaliveDone = nil
	}
	err := b.client.Close()
	b.client = nil
	b.alive.Store(false)
	return err
}

// keepaliveLoop sends a keepalive on a ticker; first failure marks
// the backend not-alive (RunScript reconnects on the next call) and
// exits. wantReply=true turns the request into a round-trip so we
// notice dead connections.
func (b *sshBackend) keepaliveLoop(client *ssh.Client, done chan struct{}, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
				b.alive.Store(false)
				return
			}
		}
	}
}

// reconnect tears down and reopens the client. Only called between
// RunScript calls -- never mid-call, because New-VM / Add-VM* side
// effects aren't idempotent and a partial cmdlet must not be retried.
func (b *sshBackend) reconnect(ctx context.Context) error {
	_ = b.Close()
	return b.Open(ctx)
}

// newSessionWithRetry opens an ssh.Session with bounded retry on the
// transient "rejected: connect failed (open failed)" failure that
// OpenSSH returns when the per-connection MaxSessions cap is reached.
// The cap is concurrent, not cumulative, so a short backoff usually
// finds free capacity once peer sessions close. Backoff schedule
// 250ms, 500ms, 1s, 2s -- 5 attempts total cap at ~3.75s of waiting
// before the failure bubbles. NewSession itself is read-only on the
// remote (no cmdlet executes until Start/Run is called), so retry is
// safe regardless of script idempotency. ctx cancellation aborts the
// wait promptly.
func newSessionWithRetry(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	delays := []time.Duration{
		250 * time.Millisecond,
		500 * time.Millisecond,
		1 * time.Second,
		2 * time.Second,
	}
	var lastErr error
	for attempt := 0; attempt <= len(delays); attempt++ {
		s, err := client.NewSession()
		if err == nil {
			return s, nil
		}
		if !isSessionRejected(err) {
			return nil, err
		}
		lastErr = err
		if attempt == len(delays) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("ssh: wait for session capacity: %w", ctx.Err())
		case <-time.After(delays[attempt]):
		}
	}
	return nil, fmt.Errorf("ssh: open session after %d attempts: %w", len(delays)+1, lastErr)
}

// isSessionRejected reports whether err is OpenSSH's "rejected: connect
// failed (open failed)" error from NewSession hitting the server's
// MaxSessions cap. Matches on the error-string substring, not
// *ssh.OpenChannelError, since crypto/ssh has changed how it wraps this
// across releases but the "open failed" suffix stays stable.
func isSessionRejected(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "open failed")
}

// Healthcheck runs a trivial PowerShell round-trip to confirm the dial
// succeeded, the auth worked, and pwsh launches on the remote.
func (b *sshBackend) Healthcheck(ctx context.Context) error {
	res, err := b.RunScript(ctx, `'pong' | ConvertTo-Json -Compress`, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("ssh healthcheck non-zero exit %d: %s", res.ExitCode, string(res.Stderr))
	}
	if !bytes.Contains(res.Stdout, []byte(`"pong"`)) {
		return fmt.Errorf("ssh healthcheck unexpected stdout: %q", string(res.Stdout))
	}
	return nil
}

// RunScript executes a PowerShell script on the remote host, staged as
// a temp file via SCP and run with `powershell.exe -File`, leaving
// stdin free for input JSON. This sidesteps a command-line length
// cliff hit on Windows OpenSSH (~1.3 KB observed, well below cmd.exe's
// 8191 limit): both raw -EncodedCommand and a gzip+base64 bootstrap
// variant exceeded it.
func (b *sshBackend) RunScript(ctx context.Context, script string, stdinJSON []byte) (Result, error) {
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return Result{}, errors.New("ssh: backend not open -- call Open first")
	}

	// One slot covers SCP staging + exec + cleanup, sequential within one call.
	if b.sem != nil {
		select {
		case b.sem <- struct{}{}:
			defer func() { <-b.sem }()
		case <-ctx.Done():
			return Result{}, fmt.Errorf("ssh: wait for session slot: %w", ctx.Err())
		}
	}

	// Lazy reconnect if keepalive marked the client dead; never retry mid-call (see reconnect's doc).
	if !b.alive.Load() {
		if err := b.reconnect(ctx); err != nil {
			return Result{}, fmt.Errorf("ssh: reconnect after keepalive failure: %w", err)
		}
		b.mu.Lock()
		client = b.client
		b.mu.Unlock()
	}

	// Ends the operator's wait, not the remote process, which keeps running until vmms unblocks.
	if b.opts.CommandTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, b.opts.CommandTimeout)
		defer cancel()
	}

	remotePath, cleanup, err := stageScript(ctx, client, script)
	if err != nil {
		return Result{}, fmt.Errorf("ssh: stage script: %w", err)
	}
	defer cleanup()

	session, err := newSessionWithRetry(ctx, client)
	if err != nil {
		return Result{}, fmt.Errorf("ssh: open session: %w", err)
	}
	defer func() { _ = session.Close() }()

	cmd := fmt.Sprintf("%s -NoProfile -NonInteractive -ExecutionPolicy Bypass -File %s",
		b.opts.PwshPath, remotePath)

	if len(stdinJSON) > 0 {
		session.Stdin = bytes.NewReader(stdinJSON)
	}
	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	start := time.Now()
	runErr := runSessionWithCtx(ctx, session, cmd)
	duration := time.Since(start)

	if runErr != nil {
		if ctx.Err() != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrTimeout, ctx.Err())
		}
		var exitErr *ssh.ExitError
		if errors.As(runErr, &exitErr) {
			return Result{
				Stdout:   stdout.Bytes(),
				Stderr:   stripCLIXML(stderr.Bytes()),
				ExitCode: exitErr.ExitStatus(),
				Duration: duration,
			}, nil
		}
		// ExitMissingError: channel closed with no exit status; mark dead for a faster reconnect than the keepalive ticker.
		var exitMissing *ssh.ExitMissingError
		if errors.As(runErr, &exitMissing) {
			b.alive.Store(false)
			return Result{}, fmt.Errorf("ssh: run script: %w: %v", ErrSessionDropped, runErr)
		}
		return Result{}, fmt.Errorf("ssh: run script: %w", runErr)
	}

	return Result{
		Stdout:   stdout.Bytes(),
		Stderr:   stripCLIXML(stderr.Bytes()),
		ExitCode: 0,
		Duration: duration,
	}, nil
}

// stageScript writes `script` to a remote temp file via SCP-over-SSH
// and returns the path plus a cleanup func that deletes it; the path
// is the right argument for `powershell.exe -File`, leaving stdin free
// for input JSON. SCP beats -EncodedCommand because Windows OpenSSH's
// exec channel silently truncates commands past ~1.3 KB (no error,
// garbled args, empty stdout) on the test host; staging as a file
// removes that wire-size ceiling. The body is prefixed with a UTF-8
// BOM so PS 5.1's -File reader doesn't fall back to the system
// codepage and corrupt non-ASCII content.
func stageScript(ctx context.Context, client *ssh.Client, script string) (string, func(), error) {
	// crypto/rand avoids UnixNano()'s same-nanosecond collision risk under concurrent applies.
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", nil, fmt.Errorf("ssh: generate temp filename: %w", err)
	}
	name := "hyperv-" + hex.EncodeToString(suffix[:]) + ".ps1"
	remotePath := `C:/Windows/Temp/` + name

	body := append([]byte{0xEF, 0xBB, 0xBF}, script...)
	if err := scpSink(ctx, client, "C:/Windows/Temp", name, int64(len(body)), bytes.NewReader(body)); err != nil {
		return "", nil, err
	}

	cleanup := func() {
		s, err := client.NewSession()
		if err != nil {
			return
		}
		defer func() { _ = s.Close() }()
		_ = s.Run(`cmd /c del "` + strings.ReplaceAll(remotePath, "/", `\`) + `"`)
	}
	return remotePath, cleanup, nil
}

// scpSink writes `size` bytes from `body` to `remoteDir/remoteName` via
// the SCP-sink protocol (`scp -t <dir>` on the server); size is
// required up front since the protocol carries a length prefix, so an
// unsized caller must buffer or stat first. stageScript and StreamFile
// both use it, keeping memory proportional to one pipe-buffer
// regardless of payload size. ctx is honored on session.Wait, so a
// canceled apply unblocks promptly even against a slow remote disk;
// mid-copy cancellation is a Read away, fine for the multi-MB to
// multi-GB files this serves.
func scpSink(ctx context.Context, client *ssh.Client, remoteDir, remoteName string, size int64, body io.Reader) error {
	session, err := newSessionWithRetry(ctx, client)
	if err != nil {
		return fmt.Errorf("ssh: open scp session: %w", err)
	}
	defer func() { _ = session.Close() }()

	// *Pipe accessors avoid session.Wait, sidestepping a Windows-OpenSSH bug where SSH_MSG_CHANNEL_EOF sometimes never arrives.
	stdinPipe, err := session.StdinPipe()
	if err != nil {
		return fmt.Errorf("ssh: scp stdin pipe: %w", err)
	}
	stdoutPipe, err := session.StdoutPipe()
	if err != nil {
		return fmt.Errorf("ssh: scp stdout pipe: %w", err)
	}
	// Side effect only: suppresses the library's own io.Copy(io.Discard, ...) goroutine, which would hang on the same EOF bug.
	if _, err := session.StderrPipe(); err != nil {
		return fmt.Errorf("ssh: scp stderr pipe: %w", err)
	}

	if err := session.Start(scpStartCmd(remoteDir)); err != nil {
		return fmt.Errorf("ssh: scp start: %w", err)
	}

	// scp -t ACK bytes: 0x00 OK, 0x01 warning, 0x02 fatal, the latter two followed by a message until \n.
	readAck := func(stage string) error {
		var b [1]byte
		ackErr := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(stdoutPipe, b[:])
			ackErr <- err
		}()
		select {
		case err := <-ackErr:
			if err != nil {
				return fmt.Errorf("ssh: scp %s ack read: %w", stage, err)
			}
		case <-ctx.Done():
			_ = session.Close()
			return fmt.Errorf("ssh: scp %s canceled: %w", stage, ctx.Err())
		}
		if b[0] == 0 {
			return nil
		}
		// Bounded so a misbehaving server can't stream gigabytes of message into memory.
		const maxMsg = 4096
		msg := make([]byte, 0, 64)
		for len(msg) < maxMsg {
			var c [1]byte
			if _, err := io.ReadFull(stdoutPipe, c[:]); err != nil {
				break
			}
			if c[0] == '\n' {
				break
			}
			msg = append(msg, c[0])
		}
		return fmt.Errorf("ssh: scp %s ack=0x%02x msg=%q", stage, b[0], string(msg))
	}

	if err := readAck("initial"); err != nil {
		return err
	}

	// SCP sink protocol: `Cmmmm <size> <name>\n` then bytes then `\0`.
	if _, err := fmt.Fprintf(stdinPipe, "C0644 %d %s\n", size, remoteName); err != nil {
		return fmt.Errorf("ssh: scp header: %w", err)
	}
	if err := readAck("header"); err != nil {
		return err
	}
	if _, err := io.Copy(stdinPipe, body); err != nil {
		return fmt.Errorf("ssh: scp body: %w", err)
	}
	if _, err := stdinPipe.Write([]byte{0}); err != nil {
		return fmt.Errorf("ssh: scp eof: %w", err)
	}
	if err := readAck("body"); err != nil {
		return err
	}
	_ = stdinPipe.Close()
	return nil
}

// StreamFile copies localPath to remotePath via the SCP-sink primitive.
// The remote parent directory must already exist; SCP errors if the
// destination directory is missing, so resources that need parent-dir
// creation should issue a one-line `New-Item -ItemType Directory -Force`
// via RunScript before calling this. No wall-clock cap is applied --
// transfers run as long as the payload requires, bounded only by SSH
// keepalive (alive=false on a stalled session) and ctx cancellation.
func (b *sshBackend) StreamFile(ctx context.Context, localPath, remotePath string) error {
	b.mu.Lock()
	client := b.client
	b.mu.Unlock()
	if client == nil {
		return errors.New("ssh: backend not open -- call Open first")
	}

	remoteDir, remoteName := splitRemotePath(remotePath)
	if err := validateSCPTarget(remoteDir, remoteName); err != nil {
		return err
	}

	// Lazy reconnect on dead client, mirroring RunScript's policy.
	if !b.alive.Load() {
		if err := b.reconnect(ctx); err != nil {
			return fmt.Errorf("ssh: reconnect after keepalive failure: %w", err)
		}
		b.mu.Lock()
		client = b.client
		b.mu.Unlock()
	}

	src, err := os.Open(localPath) // #nosec G304 -- localPath is operator-supplied via resource config
	if err != nil {
		return fmt.Errorf("ssh: open local %s: %w", localPath, err)
	}
	defer func() { _ = src.Close() }()

	info, err := src.Stat()
	if err != nil {
		return fmt.Errorf("ssh: stat local %s: %w", localPath, err)
	}

	if err := scpSink(ctx, client, remoteDir, remoteName, info.Size(), src); err != nil {
		return err
	}
	return nil
}

// validateSCPTarget returns an error unless the remote shell reads dir as
// literal text inside double quotes and name fits on one SCP header line.
// It accepts `$` only at the end of a path component, as in the admin share
// `//host/c$`, and at most one `%`, because cmd.exe expands `%NAME%`.
func validateSCPTarget(dir, name string) error {
	if strings.ContainsFunc(dir+name, unicode.IsControl) {
		return fmt.Errorf("ssh: remote path %q contains a control character", dir+"/"+name)
	}
	if strings.ContainsAny(dir, "\"`\u201c\u201d\u201e") {
		return fmt.Errorf("ssh: remote directory %q contains a double quote or a backtick", dir)
	}
	for component := range strings.SplitSeq(dir, "/") {
		if strings.Contains(strings.TrimSuffix(component, "$"), "$") {
			return fmt.Errorf("ssh: remote directory %q contains \"$\" before the end of a path component", dir)
		}
	}
	if strings.Count(dir, "%") > 1 {
		return fmt.Errorf("ssh: remote directory %q contains more than one \"%%\"", dir)
	}
	return nil
}

// scpStartCmd formats the `scp -t <dir>` command line with `<dir>`
// double-quoted so the remote shell (cmd.exe on Windows OpenSSH,
// /bin/sh on Linux) treats it as a single argument even when the
// path contains spaces. remoteDir MUST pass validateSCPTarget first.
func scpStartCmd(remoteDir string) string {
	return `scp -t "` + remoteDir + `"`
}

// splitRemotePath separates an absolute Windows path (forward or back
// slashes) into a directory and a leaf filename for SCP-sink mode. SCP
// addresses the directory in `scp -t <dir>` and names the file in the
// `Cmmmm <size> <name>` header, so the two pieces ride separately on
// the wire.
func splitRemotePath(p string) (dir, name string) {
	norm := strings.ReplaceAll(p, "\\", "/")
	idx := strings.LastIndex(norm, "/")
	if idx < 0 {
		return ".", norm
	}
	return norm[:idx], norm[idx+1:]
}

// runSessionWithCtx runs cmd, returning ctx.Err() if ctx is canceled first.
func runSessionWithCtx(ctx context.Context, session *ssh.Session, cmd string) error {
	done := make(chan error, 1)
	go func() { done <- session.Run(cmd) }()
	return waitForDone(ctx, done, func() { _ = session.Close() })
}

// waitForDone drains done in the background on cancel instead of blocking on
// it -- closeFn can't force an unblock over a wedged transport.
func waitForDone(ctx context.Context, done <-chan error, closeFn func()) error {
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// select can pick this even when done is also ready; prefer the real result.
		select {
		case err := <-done:
			return err
		default:
		}
		closeFn()
		// Leaks until reconnect on a truly dead transport; closing the shared client here would abort other in-flight calls.
		go func() {
			err := <-done
			_ = err // The caller already returned ctx.Err(); this receive only frees the sender.
		}()
		return ctx.Err()
	}
}

// buildSSHAuthMethods resolves the auth-method precedence: raw key bytes >
// key file path > password. Returns an empty slice if nothing is set;
// the caller turns that into a configuration error. Credential hygiene:
// opts.PrivateKey, opts.Passphrase, opts.Password, and the locally-read
// keyBytes are zeroed before this function returns -- golang.org/x/crypto/ssh
// has already copied the values into its auth-method closures by then,
// and while the library's copies stay live for the connection's
// lifetime, our own input slices (which the caller still holds via the
// shared underlying array) are scrubbed.
func buildSSHAuthMethods(opts SSHOptions) ([]ssh.AuthMethod, error) {
	defer zeroBytes(opts.PrivateKey)
	defer zeroBytes(opts.Passphrase)
	defer zeroBytes(opts.Password)

	var auths []ssh.AuthMethod

	if len(opts.PrivateKey) > 0 {
		signer, err := parsePrivateKey(opts.PrivateKey, opts.Passphrase)
		if err != nil {
			return nil, fmt.Errorf("ssh: parse private_key: %w", err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	} else if opts.PrivateKeyPath != "" {
		// #nosec G304 -- operator-supplied path (ssh.private_key_path or HYPERV_SSH_PRIVATE_KEY_PATH), not untrusted input.
		keyBytes, err := os.ReadFile(opts.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("ssh: read private_key_path %s: %w", opts.PrivateKeyPath, err)
		}
		defer zeroBytes(keyBytes)
		signer, err := parsePrivateKey(keyBytes, opts.Passphrase)
		if err != nil {
			return nil, fmt.Errorf("ssh: parse %s: %w", opts.PrivateKeyPath, err)
		}
		auths = append(auths, ssh.PublicKeys(signer))
	}

	if len(opts.Password) > 0 {
		// ssh.Password copies into its own closure; our []byte is zeroed above, the library's copy isn't reachable.
		auths = append(auths, ssh.Password(string(opts.Password)))
	}

	return auths, nil
}

// parsePrivateKey decodes an OpenSSH/PEM-encoded private key, optionally
// decrypting it with a passphrase.
func parsePrivateKey(keyBytes, passphrase []byte) (ssh.Signer, error) {
	if len(passphrase) > 0 {
		return ssh.ParsePrivateKeyWithPassphrase(keyBytes, passphrase)
	}
	return ssh.ParsePrivateKey(keyBytes)
}

// loadKnownHostsCallback returns a HostKeyCallback that verifies remote
// keys against the user's known_hosts file. An empty path resolves to
// ~/.ssh/known_hosts. Missing file is a fatal error -- silently
// disabling verification would be a security regression.
func loadKnownHostsCallback(path string) (ssh.HostKeyCallback, error) {
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("ssh: resolve home dir for known_hosts default: %w", err)
		}
		path = filepath.Join(home, ".ssh", "known_hosts")
	}
	cb, err := knownhosts.New(path)
	if err != nil {
		return nil, fmt.Errorf("ssh: load known_hosts %s: %w "+
			"(run `ssh-keyscan` first or set ssh.known_hosts_path)", path, err)
	}
	return cb, nil
}
