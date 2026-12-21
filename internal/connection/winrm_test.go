package connection

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/masterzen/winrm"
)

// TestNewWinRM_RequiresHost ensures NewWinRM rejects an empty host with a
// clear, attribute-anchored message, same as the SSH check.
func TestNewWinRM_RequiresHost(t *testing.T) {
	_, err := NewWinRM(WinRMOptions{
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err == nil || !strings.Contains(err.Error(), "host") {
		t.Fatalf("err = %v, want substring 'host'", err)
	}
}

// TestNewWinRM_RequiresUsername mirrors the SSH backend's requirement: WinRM
// needs a user identity for NTLM/Basic; even Kerberos uses one for the SPN
// rendering. Empty username is always misconfiguration.
func TestNewWinRM_RequiresUsername(t *testing.T) {
	_, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Password: []byte("x"),
	})
	if err == nil || !strings.Contains(err.Error(), "username") {
		t.Fatalf("err = %v, want substring 'username'", err)
	}
}

// TestNewWinRM_RequiresPasswordForNTLM verifies NTLM and Basic auth both
// require a password. Kerberos with a pre-cached TGT could in principle
// skip this, but Kerberos is rejected separately for now.
func TestNewWinRM_RequiresPasswordForNTLM(t *testing.T) {
	_, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Auth:     "ntlm",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("err = %v, want substring 'password'", err)
	}
}

// TestNewWinRM_RequiresPasswordForBasic same as NTLM -- Basic auth is
// password-based by definition.
func TestNewWinRM_RequiresPasswordForBasic(t *testing.T) {
	_, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Auth:     "basic",
	})
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("err = %v, want substring 'password'", err)
	}
}

// TestNewWinRM_KerberosValidationErrors covers the three negative paths the
// Kerberos auth construction guards: realm-required, password-XOR-ccache
// (both set), password-XOR-ccache (neither set). Each surfaces as an
// inline NewWinRM error so misconfig lands at provider-Configure rather
// than as an opaque mid-plan SPNEGO failure.
func TestNewWinRM_KerberosValidationErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		opts WinRMOptions
		want string // substring of expected error
	}{
		{
			name: "empty realm",
			opts: WinRMOptions{
				Host:     "hv.example.com",
				Username: "Administrator",
				Password: []byte("x"),
				Auth:     "kerberos",
			},
			want: "realm",
		},
		{
			name: "both password and ccache",
			opts: WinRMOptions{
				Host:          "hv.example.com",
				Username:      "Administrator",
				Password:      []byte("x"),
				Auth:          "kerberos",
				KrbRealm:      "EXAMPLE.COM",
				KrbCCachePath: "/tmp/krb5cc",
			},
			want: "mutually exclusive",
		},
		{
			name: "neither password nor ccache",
			opts: WinRMOptions{
				Host:     "hv.example.com",
				Username: "Administrator",
				Auth:     "kerberos",
				KrbRealm: "EXAMPLE.COM",
			},
			want: "password or kerberos.ccache_path",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := NewWinRM(tc.opts)
			if err == nil {
				t.Fatalf("err = nil, want non-nil with substring %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

// TestNewWinRM_KerberosPasswordMode is the happy-path: realm + password,
// no ccache. Verifies fields land on the backend opts and SPN renders
// to HTTP/<host> when not explicitly set.
func TestNewWinRM_KerberosPasswordMode(t *testing.T) {
	t.Parallel()

	conn, err := NewWinRM(WinRMOptions{
		Host:     "hv-bench-01.hv.lab",
		Username: "Administrator",
		Password: []byte("secret"),
		Auth:     "kerberos",
		KrbRealm: "HV.LAB",
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.Auth != "kerberos" {
		t.Errorf("Auth = %q, want kerberos", b.opts.Auth)
	}
	if b.opts.KrbRealm != "HV.LAB" {
		t.Errorf("KrbRealm = %q, want HV.LAB", b.opts.KrbRealm)
	}
	if b.opts.KrbSpn != "HTTP/hv-bench-01.hv.lab" {
		t.Errorf("KrbSpn default = %q, want HTTP/hv-bench-01.hv.lab", b.opts.KrbSpn)
	}
}

// TestNewWinRM_KerberosCCacheMode is the alternate happy-path: realm +
// ccache, no password. Verifies the password-less invocation passes
// validation and the ccache path threads through.
func TestNewWinRM_KerberosCCacheMode(t *testing.T) {
	t.Parallel()

	conn, err := NewWinRM(WinRMOptions{
		Host:          "hv-bench-01.hv.lab",
		Username:      "ryan@HV.LAB",
		Auth:          "kerberos",
		KrbRealm:      "HV.LAB",
		KrbCCachePath: "/tmp/krb5cc_501",
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.KrbCCachePath != "/tmp/krb5cc_501" {
		t.Errorf("KrbCCachePath = %q, want /tmp/krb5cc_501", b.opts.KrbCCachePath)
	}
	if len(b.opts.Password) != 0 {
		t.Errorf("Password = %q, want empty (ccache mode does not require it)", b.opts.Password)
	}
}

// TestNewWinRM_KerberosExplicitSPN locks the override path: when KrbSpn
// is set explicitly, NewWinRM does NOT render the HTTP/<host> default.
// This matters for sites that registered a non-standard SPN (e.g. an
// instance-specific HTTP/hv-bench-01.hv.lab:5986).
func TestNewWinRM_KerberosExplicitSPN(t *testing.T) {
	t.Parallel()

	conn, err := NewWinRM(WinRMOptions{
		Host:     "hv-bench-01.hv.lab",
		Username: "Administrator",
		Password: []byte("x"),
		Auth:     "kerberos",
		KrbRealm: "HV.LAB",
		KrbSpn:   "HTTP/wsman.hv.lab",
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.KrbSpn != "HTTP/wsman.hv.lab" {
		t.Errorf("KrbSpn = %q, want HTTP/wsman.hv.lab (no default override)", b.opts.KrbSpn)
	}
}

// TestNewWinRM_KerberosKrb5ConfigFromEnv exercises the canonical-path
// detection: when KrbConfigPath is empty, defaultKrbConfigPath probes
// $KRB5_CONFIG first. The other priorities (~/.config/krb5.conf,
// /etc/krb5.conf) depend on filesystem state and aren't unit-testable
// hermetically; t.Setenv covers the most common operator-driven case.
func TestNewWinRM_KerberosKrb5ConfigFromEnv(t *testing.T) {
	t.Setenv("KRB5_CONFIG", "/custom/path/krb5.conf")

	conn, err := NewWinRM(WinRMOptions{
		Host:     "hv.example.com",
		Username: "Administrator",
		Password: []byte("x"),
		Auth:     "kerberos",
		KrbRealm: "EXAMPLE.COM",
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.KrbConfigPath != "/custom/path/krb5.conf" {
		t.Errorf("KrbConfigPath = %q, want /custom/path/krb5.conf (from KRB5_CONFIG)", b.opts.KrbConfigPath)
	}
}

// TestBuildWinRMParams_KerberosSetsTransportDecorator verifies the
// load-bearing handoff: when Auth=kerberos, the masterzen-library
// Parameters get a non-nil TransportDecorator that returns the
// Kerberos transport. Without this, the library's NewClient falls
// back to NTLM/Negotiate and the Kerberos config is silently
// ignored -- exactly the regression the spike doc warned about.
func TestBuildWinRMParams_KerberosSetsTransportDecorator(t *testing.T) {
	t.Parallel()

	params := buildWinRMParams(WinRMOptions{
		Host:          "hv.example.com",
		Port:          5986,
		Username:      "Administrator",
		Password:      []byte("x"),
		UseHTTPS:      true,
		Auth:          "kerberos",
		KrbRealm:      "EXAMPLE.COM",
		KrbSpn:        "HTTP/hv.example.com",
		KrbConfigPath: "/etc/krb5.conf",
	})
	if params.TransportDecorator == nil {
		t.Fatal("TransportDecorator = nil, want non-nil for kerberos auth")
	}
	transport := params.TransportDecorator()
	// A drift to a different transport here would silently bypass Kerberos at runtime.
	if _, ok := transport.(*winrm.ClientKerberos); !ok {
		t.Errorf("TransportDecorator returned %T, want *winrm.ClientKerberos", transport)
	}
}

// TestNewWinRM_RejectsUnknownAuth catches typos and silently-bad config.
// The provider-level schema validator already restricts to {basic, ntlm,
// kerberos}, but defense-in-depth at the backend keeps the contract honest
// for direct callers (acc-test factories, future SDK use).
func TestNewWinRM_RejectsUnknownAuth(t *testing.T) {
	_, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
		Auth:     "bogus",
	})
	if err == nil || !strings.Contains(err.Error(), "auth") {
		t.Fatalf("err = %v, want substring 'auth'", err)
	}
}

// TestNewWinRM_DefaultPortHTTPS pins 5986 as the default for HTTPS. This
// matches the WSMan default-listener port and the schema description.
func TestNewWinRM_DefaultPortHTTPS(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
		UseHTTPS: true,
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.Port != 5986 {
		t.Errorf("Port = %d, want 5986", b.opts.Port)
	}
}

// TestNewWinRM_DefaultPortHTTP pins 5985 for HTTP. Operators rarely use
// this in production -- NTLM creds without TLS are exposed -- but it's the
// WSMan default and useful for diagnosing TLS-only failures.
func TestNewWinRM_DefaultPortHTTP(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
		UseHTTPS: false,
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.Port != 5985 {
		t.Errorf("Port = %d, want 5985", b.opts.Port)
	}
}

// TestNewWinRM_PortOutOfRange catches operator misconfig (HYPERV_PORT=99999,
// negative attribute value) at Configure time rather than letting an opaque
// "invalid port" surface from net.Dial mid-plan. Mirrors the SSH backend's
// bounds check. Port 0 is treated as "unset, apply default" -- see the
// dedicated default-port tests above.
func TestNewWinRM_PortOutOfRange(t *testing.T) {
	for _, port := range []int{-1, 65536, 99999} {
		_, err := NewWinRM(WinRMOptions{
			Host:     "host",
			Username: "Administrator",
			Password: []byte("x"),
			Port:     port,
		})
		if err == nil || !strings.Contains(err.Error(), "port") {
			t.Errorf("port=%d: err = %v, want 'port' substring", port, err)
		}
	}
}

// TestNewWinRM_AuthDefaultsToNTLM pins NTLM as the default when Auth is
// unset. Most workgroup Hyper-V hosts run NTLM; making it explicit avoids
// surprising silent-Basic fallback.
func TestNewWinRM_AuthDefaultsToNTLM(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatalf("type = %T, want *winrmBackend", conn)
	}
	if b.opts.Auth != "ntlm" {
		t.Errorf("Auth = %q, want %q", b.opts.Auth, "ntlm")
	}
}

// TestWinRM_BackendIdentifier confirms the lowercase identifier used for
// tflog field decoration. The schema's `backend` attribute is the
// user-facing form; this is the internal one.
func TestWinRM_BackendIdentifier(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	if got := conn.Backend(); got != "winrm" {
		t.Errorf("Backend() = %q, want %q", got, "winrm")
	}
}

// TestNewWinRM_DefaultMaxShells verifies the semaphore is initialized with
// the default capacity (3) when MaxShells is left at zero.
func TestNewWinRM_DefaultMaxShells(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatal("NewWinRM returned unexpected type")
	}
	if cap(b.shellSem) != defaultWinRMMaxShells {
		t.Errorf("shellSem cap = %d, want %d", cap(b.shellSem), defaultWinRMMaxShells)
	}
}

// TestNewWinRM_ExplicitMaxShells verifies a caller-supplied MaxShells value
// is honoured as the semaphore capacity.
func TestNewWinRM_ExplicitMaxShells(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:      "host",
		Username:  "Administrator",
		Password:  []byte("x"),
		MaxShells: 7,
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	b, ok := conn.(*winrmBackend)
	if !ok {
		t.Fatal("NewWinRM returned unexpected type")
	}
	if cap(b.shellSem) != 7 {
		t.Errorf("shellSem cap = %d, want 7", cap(b.shellSem))
	}
}

// TestAcquireShell_Blocks verifies that acquireShell blocks when all slots are
// taken and unblocks when a slot is released.
func TestAcquireShell_Blocks(t *testing.T) {
	b := &winrmBackend{shellSem: make(chan struct{}, 1)}

	// Fill the only slot.
	if err := b.acquireShell(context.Background()); err != nil {
		t.Fatalf("first acquire: %v", err)
	}

	// A second acquire must block; release the slot from another goroutine.
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := b.acquireShell(context.Background()); err != nil {
			t.Errorf("second acquire: %v", err)
			return
		}
		b.releaseShell()
	}()

	// Ensure the goroutine is blocked before releasing.
	select {
	case <-done:
		t.Fatal("second acquire returned before slot was released")
	default:
	}

	b.releaseShell() // unblock the goroutine

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("second acquire did not unblock after release")
	}
}

// TestAcquireShell_ContextCancel verifies that acquireShell returns promptly
// when the context is canceled while waiting for a slot.
func TestAcquireShell_ContextCancel(t *testing.T) {
	b := &winrmBackend{shellSem: make(chan struct{}, 1)}

	// Fill the slot so the next acquire has to wait.
	if err := b.acquireShell(context.Background()); err != nil {
		t.Fatalf("fill slot: %v", err)
	}
	defer b.releaseShell()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	err := b.acquireShell(ctx)
	if err == nil {
		t.Fatal("expected error from canceled context, got nil")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("err = %v, want context canceled", err)
	}
}

// TestWinRM_CloseIdempotent guards against double-close panics. The backend
// has no persistent state to release, so Close is essentially a no-op, but
// the contract still requires idempotency.
func TestWinRM_CloseIdempotent(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("first Close: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// TestBuildWinRMParams_DoesNotMutateGlobal pins the bugfix that
// prevents per-backend params from aliasing winrm.DefaultParameters:
// since the upstream library declares it as a *Parameters, a naive
// assignment-then-mutate would corrupt the shared global across
// concurrent Opens (e.g. a Basic-auth Open clearing TransportDecorator
// persisting into a later NTLM Open). This test builds params for two
// differently-configured backends, mutates the first's result, and
// verifies both DefaultParameters and the second backend's params stay
// untouched.
func TestBuildWinRMParams_DoesNotMutateGlobal(t *testing.T) {
	originalTimeout := winrm.DefaultParameters.Timeout
	originalDecorator := winrm.DefaultParameters.TransportDecorator

	pBasic := buildWinRMParams(WinRMOptions{
		Auth:           "basic",
		CommandTimeout: time.Minute,
	})
	pNTLM := buildWinRMParams(WinRMOptions{
		Auth:           "ntlm",
		CommandTimeout: 5 * time.Second,
	})

	// If buildWinRMParams aliased the global, this write would corrupt subsequent calls.
	pBasic.Timeout = "PT99H"
	pBasic.EnvelopeSize = 999

	if winrm.DefaultParameters.Timeout != originalTimeout {
		t.Errorf("DefaultParameters.Timeout = %q, want unchanged %q",
			winrm.DefaultParameters.Timeout, originalTimeout)
	}
	if !sameDecoratorRef(winrm.DefaultParameters.TransportDecorator, originalDecorator) {
		t.Error("DefaultParameters.TransportDecorator was mutated")
	}
	if pNTLM.Timeout == "PT99H" {
		t.Error("second backend's Timeout aliased the first's")
	}
	if pNTLM.EnvelopeSize == 999 {
		t.Error("second backend's EnvelopeSize aliased the first's")
	}
	// auth=basic must clear TransportDecorator on its own copy without touching auth=ntlm's.
	if pBasic.TransportDecorator != nil {
		t.Error("auth=basic should clear TransportDecorator on its copy")
	}
	if pNTLM.TransportDecorator == nil && originalDecorator != nil {
		t.Error("auth=ntlm should preserve the default TransportDecorator")
	}
}

// sameDecoratorRef compares two function values by their underlying
// pointer. Go forbids `==` between func values directly; reflect.Value.
// Pointer is the canonical workaround for asking whether two references
// point at the same underlying function.
func sameDecoratorRef(a, b func() winrm.Transporter) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}

// TestWinRM_RunScriptBeforeOpen returns a clear "not open" error so a
// programmer mistake (forgetting Configure's Open) surfaces with a
// load-bearing message instead of a confusing nil-deref or auth-style
// failure mid-call.
func TestWinRM_RunScriptBeforeOpen(t *testing.T) {
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	_, err = conn.RunScript(context.Background(), `Write-Output ok`, nil)
	if err == nil || !strings.Contains(err.Error(), "not open") {
		t.Errorf("err = %v, want substring 'not open'", err)
	}
}

func TestWinRM_StreamFileBeforeOpen(t *testing.T) {
	t.Parallel()

	conn, err := NewWinRM(WinRMOptions{
		Host:     "host",
		Username: "Administrator",
		Password: []byte("x"),
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	err = conn.StreamFile(context.Background(), "/tmp/anywhere", "C:/anywhere")
	if err == nil || !strings.Contains(err.Error(), "not open") {
		t.Errorf("err = %v, want substring 'not open'", err)
	}
}

// TestBuildWinRMStreamFileScript pins the receiver script's structure
// without comparing the whole string verbatim, which would lock
// readers out of refactors: it verifies every load-bearing piece is
// present (stdin encoding override, OpenWrite + SetLength(0), the
// ReadLine loop, FromBase64String, the finally Dispose) and that path
// escaping doubles single quotes per PS single-string conventions.
func TestBuildWinRMStreamFileScript(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		path string
		want []string // substrings that must all appear
	}{
		{
			name: "plain windows path",
			path: `C:\hyperv\iso\foo.iso`,
			want: []string{
				`[Console]::InputEncoding = [Text.UTF8Encoding]::new($false)`,
				`[IO.File]::OpenWrite('C:\hyperv\iso\foo.iso')`,
				`$stream.SetLength(0)`,
				`while ($null -ne ($line = $reader.ReadLine()))`,
				`[Convert]::FromBase64String($line)`,
				`finally { $stream.Dispose() }`,
			},
		},
		{
			name: "forward slashes pass through",
			path: `C:/hyperv/iso/foo.iso`,
			want: []string{`[IO.File]::OpenWrite('C:/hyperv/iso/foo.iso')`},
		},
		{
			name: "single quote in path is doubled",
			path: `C:\weird's\path.iso`,
			want: []string{`[IO.File]::OpenWrite('C:\weird''s\path.iso')`},
		},
		{
			name: "U+2018 is doubled",
			path: "C:\\a\u2018b.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a\u2018\u2018b.iso')"},
		},
		{
			name: "U+2019 is doubled",
			path: "C:\\a\u2019b.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a\u2019\u2019b.iso')"},
		},
		{
			name: "U+201A is doubled",
			path: "C:\\a\u201ab.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a\u201a\u201ab.iso')"},
		},
		{
			name: "U+201B is doubled",
			path: "C:\\a\u201bb.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a\u201b\u201bb.iso')"},
		},
		{
			name: "adjacent quotes are each doubled",
			path: "C:\\a'\u2019b.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a''\u2019\u2019b.iso')"},
		},
		{
			name: "double quotes pass through",
			path: "C:\\a\u201cb\u201d.iso",
			want: []string{"[IO.File]::OpenWrite('C:\\a\u201cb\u201d.iso')"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := buildWinRMStreamFileScript(tc.path)
			for _, sub := range tc.want {
				if !strings.Contains(got, sub) {
					t.Errorf("script missing %q\nfull script: %s", sub, got)
				}
			}
		})
	}
}

// TestLineWrappedWriter_Behavior covers the wrap-and-flush logic with
// known inputs. The base64 over WinRM stream relies on these edge cases
// so the receiver's ReadLine loop sees correctly-bounded lines.
func TestLineWrappedWriter_Behavior(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		lineLen int
		writes  []string
		want    string
	}{
		{
			name:    "empty input writes nothing",
			lineLen: 4,
			writes:  []string{},
			want:    "",
		},
		{
			name:    "shorter than line emits no newline pre-Close",
			lineLen: 4,
			writes:  []string{"abc"},
			want:    "abc\n", // Close emits the trailing \n
		},
		{
			name:    "exact line emits trailing newline on Close",
			lineLen: 4,
			writes:  []string{"abcd"},
			want:    "abcd\n",
		},
		{
			name:    "two full lines split with newline",
			lineLen: 4,
			writes:  []string{"abcdefgh"},
			want:    "abcd\nefgh\n",
		},
		{
			name:    "writes spanning a boundary",
			lineLen: 4,
			writes:  []string{"abc", "defgh"},
			want:    "abcd\nefgh\n",
		},
		{
			name:    "many small writes still wrap correctly",
			lineLen: 3,
			writes:  []string{"a", "b", "c", "d", "e", "f", "g"},
			want:    "abc\ndef\ng\n",
		},
		{
			name:    "exact-multiple input ends with newline",
			lineLen: 2,
			writes:  []string{"abcdef"},
			want:    "ab\ncd\nef\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var buf bytes.Buffer
			lw := newLineWrappedWriter(&buf, tc.lineLen)
			for _, s := range tc.writes {
				if _, err := lw.Write([]byte(s)); err != nil {
					t.Fatalf("Write(%q): %v", s, err)
				}
			}
			if err := lw.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got := buf.String(); got != tc.want {
				t.Errorf("\n got: %q\nwant: %q", got, tc.want)
			}
		})
	}
}

// TestLineWrappedWriter_CloseIdempotent ensures a second Close is a
// no-op rather than emitting a stray newline. The streaming pipeline
// only calls Close once today, but a future caller that double-closes
// (defer + explicit) shouldn't corrupt the wire format.
func TestLineWrappedWriter_CloseIdempotent(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	lw := newLineWrappedWriter(&buf, 4)
	if _, err := lw.Write([]byte("ab")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := lw.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := lw.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got, want := buf.String(), "ab\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestWinRM_CloseZerosPasswordBytes pins the credential-zeroization
// contract: Close() must overwrite the password bytes the backend
// holds. The backend's opts.Password slice shares its underlying
// array with the slice the caller passed in, so the original slice
// also ends up zero-filled after Close() returns. Hygiene measure
// for our long-lived state; masterzen/winrm has already copied the
// value into its EndpointParams and that copy stays untouched.
func TestWinRM_CloseZerosPasswordBytes(t *testing.T) {
	t.Parallel()

	password := []byte("super-secret")
	original := password
	conn, err := NewWinRM(WinRMOptions{
		Host:     "host.example",
		Username: "Administrator",
		Password: password,
		Auth:     "ntlm",
	})
	if err != nil {
		t.Fatalf("NewWinRM: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for i, b := range original {
		if b != 0 {
			t.Errorf("original[%d] = %d, want 0 (Close should have zeroed all bytes)", i, b)
		}
	}
}

// identitySession is a test double for the NTLM session: Unwrap returns sealed
// unchanged so tests can control plaintext without real NTLM crypto.
type identitySession struct{}

func (identitySession) Unwrap(sealed, _ []byte) ([]byte, error) { return sealed, nil }

// buildEncryptedResponseBody constructs a WS-Management multipart/encrypted
// response body in the format Windows WinRM uses (tab-indented headers, no
// blank line before binary body). originalLen must equal len(payload) - 4 -
// sigLen (i.e. the sealed data length, which equals the plaintext length for
// NTLM RC4).
func buildEncryptedResponseBody(payload []byte, originalLen int) []byte {
	dashBoundary := "--" + winrmMIMEBoundary
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s\r\n\tContent-Type: %s\r\n\tOriginalContent: type=application/soap+xml;charset=UTF-8;Length=%d\r\n%s\r\n\tContent-Type: application/octet-stream\r\n",
		dashBoundary, winrmProtocolString, originalLen, dashBoundary)
	buf.Write(payload)
	fmt.Fprintf(&buf, "\r\n%s--\r\n", dashBoundary)
	return buf.Bytes()
}

// makePayload encodes sig + sealed into the wire format: 4-byte LE sigLen
// followed by the signature bytes followed by the sealed bytes.
func makePayload(sig, sealed []byte) []byte {
	buf := make([]byte, 4+len(sig)+len(sealed))
	binary.LittleEndian.PutUint32(buf, uint32(len(sig)))
	copy(buf[4:], sig)
	copy(buf[4+len(sig):], sealed)
	return buf
}

// TestBuildWinRMStreamFileScript_WritesQuotedPath runs the script in a local
// pwsh and verifies that it writes to the path given, with all five
// single-quote characters in the file name.
func TestBuildWinRMStreamFileScript_WritesQuotedPath(t *testing.T) {
	t.Parallel()
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("pwsh not on PATH")
	}
	path := filepath.Join(t.TempDir(), "a'\u2018\u2019\u201a\u201bb.bin")

	cmd := exec.CommandContext(t.Context(), pwsh, "-NoProfile", "-NonInteractive", "-EncodedCommand",
		encodePSScript(buildWinRMStreamFileScript(path)))
	cmd.Stdin = strings.NewReader(base64.StdEncoding.EncodeToString([]byte("payload")) + "\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("pwsh: %v\n%s", err, out)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "payload" {
		t.Errorf("content = %q, want %q", got, "payload")
	}
}

// TestDecryptWinRMEncryptedResponse_Normal verifies the happy path: a
// well-formed single-part response decrypts to the expected plaintext.
func TestDecryptWinRMEncryptedResponse_Normal(t *testing.T) {
	t.Parallel()
	plaintext := []byte("<s:Envelope>hello</s:Envelope>")
	sig := make([]byte, 16)
	payload := makePayload(sig, plaintext)
	body := buildEncryptedResponseBody(payload, len(plaintext))

	got, err := decryptWinRMEncryptedResponse(body, identitySession{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Errorf("got %q, want %q", got, plaintext)
	}
}

// TestDecryptWinRMEncryptedResponse_BoundaryInPayload is the core regression
// test. The binary payload contains the exact MIME boundary bytes. The old
// bytes.Split approach would produce phantom parts and fail; the new
// OriginalContent-length approach must return the correct plaintext.
func TestDecryptWinRMEncryptedResponse_BoundaryInPayload(t *testing.T) {
	t.Parallel()
	// Embed the boundary string in the middle of the plaintext.
	boundary := "--" + winrmMIMEBoundary + "\r\n"
	plaintext := append(append([]byte("prefix"), []byte(boundary)...), []byte("suffix")...)

	sig := make([]byte, 16)
	payload := makePayload(sig, plaintext)
	body := buildEncryptedResponseBody(payload, len(plaintext))

	got, err := decryptWinRMEncryptedResponse(body, identitySession{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Errorf("got %q, want %q", got, plaintext)
	}
}

// TestDecryptWinRMEncryptedResponse_WS2019TrailingCRLF verifies the WS2019
// variant: Windows Server 2019 appends \r\n after the binary payload before
// the closing boundary. The length-based extraction must ignore those bytes.
func TestDecryptWinRMEncryptedResponse_WS2019TrailingCRLF(t *testing.T) {
	t.Parallel()
	plaintext := []byte("<s:Envelope>ws2019</s:Envelope>")
	sig := make([]byte, 16)
	payload := makePayload(sig, plaintext)

	// Manually construct a body with an extra \r\n after the payload.
	dashBoundary := "--" + winrmMIMEBoundary
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s\r\n\tContent-Type: %s\r\n\tOriginalContent: type=application/soap+xml;charset=UTF-8;Length=%d\r\n%s\r\n\tContent-Type: application/octet-stream\r\n",
		dashBoundary, winrmProtocolString, len(plaintext), dashBoundary)
	buf.Write(payload)
	buf.WriteString("\r\n\r\n") // WS2019 adds extra CRLF here
	fmt.Fprintf(&buf, "%s--\r\n", dashBoundary)

	got, err := decryptWinRMEncryptedResponse(buf.Bytes(), identitySession{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Errorf("got %q, want %q", got, plaintext)
	}
}

// TestDecryptWinRMEncryptedResponse_MissingOriginalContent verifies that a
// response without an OriginalContent header is rejected with a clear error.
func TestDecryptWinRMEncryptedResponse_MissingOriginalContent(t *testing.T) {
	t.Parallel()
	dashBoundary := "--" + winrmMIMEBoundary
	var buf bytes.Buffer
	// Omit the OriginalContent header entirely.
	fmt.Fprintf(&buf, "%s\r\n\tContent-Type: %s\r\n%s\r\n\tContent-Type: application/octet-stream\r\n",
		dashBoundary, winrmProtocolString, dashBoundary)
	buf.Write([]byte{0, 0, 0, 0}) // minimal payload
	fmt.Fprintf(&buf, "\r\n%s--\r\n", dashBoundary)

	_, err := decryptWinRMEncryptedResponse(buf.Bytes(), identitySession{})
	if err == nil || !strings.Contains(err.Error(), "OriginalContent") {
		t.Fatalf("err = %v, want substring 'OriginalContent'", err)
	}
}

// TestDecryptWinRMEncryptedResponse_LengthBounds verifies that a signature or
// content length the payload can't satisfy returns an error, and that a
// content length equal to the remaining bytes is accepted.
func TestDecryptWinRMEncryptedResponse_LengthBounds(t *testing.T) {
	t.Parallel()
	const sealedLen = 8
	remaining := sealedLen + len("\r\n--"+winrmMIMEBoundary+"--\r\n")

	cases := []struct {
		name        string
		sigLen      uint32
		originalLen int
		wantErr     string // empty means success
	}{
		{"exact sealed length", 16, sealedLen, ""},
		{"all remaining bytes", 16, remaining, ""},
		{"one past remaining bytes", 16, remaining + 1, "truncated"},
		{"max int32 content", 16, math.MaxInt32, "truncated"},
		{"max int content", 16, math.MaxInt, "truncated"},
		{"max int less header and signature", 16, math.MaxInt - 20, "truncated"},
		{"negative content", 16, -1, "non-negative"},
		{"min int content", 16, math.MinInt, "non-negative"},
		{"empty signature", 0, sealedLen, "signature length"},
		{"short signature", 15, sealedLen, "signature length"},
		{"long signature", 17, sealedLen, "signature length"},
		{"max int32 signature", math.MaxInt32, sealedLen, "signature length"},
		{"min int32 bit pattern signature", 1 << 31, sealedLen, "signature length"},
		{"max uint32 signature", math.MaxUint32, sealedLen, "signature length"},
		{"max signature and max content", math.MaxUint32, math.MaxInt, "signature length"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload := makePayload(make([]byte, 16), make([]byte, sealedLen))
			binary.LittleEndian.PutUint32(payload, tc.sigLen)

			got, err := decryptWinRMEncryptedResponse(buildEncryptedResponseBody(payload, tc.originalLen), identitySession{})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(got) != tc.originalLen {
					t.Errorf("got %d bytes, want %d", len(got), tc.originalLen)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}

// TestDecryptWinRMEncryptedResponse_PayloadBounds verifies that a payload
// that ends inside the length prefix or the signature returns an error.
func TestDecryptWinRMEncryptedResponse_PayloadBounds(t *testing.T) {
	t.Parallel()
	full := makePayload(make([]byte, 16), nil)
	for _, n := range []int{0, 3, 4, 19} {
		body := buildEncryptedResponseBody(nil, 0)
		body = body[:bytes.LastIndex(body, []byte("\r\n--"))]
		body = append(body, full[:n]...)
		if _, err := decryptWinRMEncryptedResponse(body, identitySession{}); err == nil {
			t.Errorf("payload of %d bytes: got nil error", n)
		}
	}
}

// TestParseWinRMOriginalContentLength exercises the header field parser in
// isolation, including field-order independence and error cases.
func TestParseWinRMOriginalContentLength(t *testing.T) {
	t.Parallel()
	cases := []struct {
		line    string
		want    int
		wantErr bool
	}{
		{"type=application/soap+xml;charset=UTF-8;Length=1234", 1234, false},
		{"Length=0", 0, false},
		{"charset=UTF-8;Length=99;type=application/soap+xml", 99, false},
		{"type=application/soap+xml;charset=UTF-8", 0, true},            // missing Length
		{"type=application/soap+xml;charset=UTF-8;Length=abc", 0, true}, // non-numeric
		{"Length=-1", 0, true}, // negative length
		{"Length=" + strconv.Itoa(math.MaxInt), math.MaxInt, false},
		{"Length=9223372036854775808", 0, true}, // above the int range
		{"Length=", 0, true},                    // empty value
	}
	for _, c := range cases {
		got, err := parseWinRMOriginalContentLength(c.line)
		if c.wantErr {
			if err == nil {
				t.Errorf("line %q: got %d, want error", c.line, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("line %q: unexpected error %v", c.line, err)
			continue
		}
		if got != c.want {
			t.Errorf("line %q: got %d, want %d", c.line, got, c.want)
		}
	}
}

// chunkWriter limits each Write to chunkSz bytes, forwarding to dst. This
// exercises the partial-write retry path in streamFileWriteAll without
// triggering the zero-progress backoff (nw > 0 on every call, no sleep).
type chunkWriter struct {
	dst     *bytes.Buffer
	chunkSz int
}

func (w *chunkWriter) Write(p []byte) (int, error) {
	n := len(p)
	if n > w.chunkSz {
		n = w.chunkSz
	}
	return w.dst.Write(p[:n])
}

// zeroThenOKWriter returns (0, err) for the first fails calls, then
// forwards to dst, exercising zero-progress backoff and retry recovery.
type zeroThenOKWriter struct {
	dst   *bytes.Buffer
	fails int
	err   error
}

func (w *zeroThenOKWriter) Write(p []byte) (int, error) {
	if w.fails > 0 {
		w.fails--
		return 0, w.err
	}
	return w.dst.Write(p)
}

func TestStreamFileWriteAll(t *testing.T) {
	t.Parallel()

	t.Run("all at once", func(t *testing.T) {
		t.Parallel()
		data := []byte("hello, world")
		var buf bytes.Buffer
		if err := streamFileWriteAll(&buf, data); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(buf.Bytes(), data) {
			t.Errorf("got %q, want %q", buf.Bytes(), data)
		}
	})

	t.Run("partial chunk writer drains all data", func(t *testing.T) {
		t.Parallel()
		data := bytes.Repeat([]byte("ab"), 1000) // 2000 bytes
		var buf bytes.Buffer
		w := &chunkWriter{dst: &buf, chunkSz: 7} // odd chunk size crosses boundaries
		if err := streamFileWriteAll(w, data); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(buf.Bytes(), data) {
			t.Errorf("content mismatch after %d chunked writes", len(data)/7+1)
		}
	})

	t.Run("one zero-progress failure then recovery", func(t *testing.T) {
		// First Write returns (0, ErrShortWrite); a real 250ms sleep then retry succeeds.
		data := []byte("retry me")
		var buf bytes.Buffer
		w := &zeroThenOKWriter{dst: &buf, fails: 1, err: io.ErrShortWrite}
		if err := streamFileWriteAll(w, data); err != nil {
			t.Fatalf("unexpected error after recovery: %v", err)
		}
		if !bytes.Equal(buf.Bytes(), data) {
			t.Errorf("got %q, want %q after recovery", buf.Bytes(), data)
		}
	})

	t.Run("persistent zero-progress exhausts retries", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipped in -short mode: sleeps ~7.75 s exhausting backoff")
		}
		// One more failure than the retry limit; dst is never reached so nil is safe.
		w := &zeroThenOKWriter{fails: streamFileMaxSendRetries + 1, err: io.ErrShortWrite}
		err := streamFileWriteAll(w, []byte("stall"))
		if err == nil {
			t.Fatal("want error after exhausting retries, got nil")
		}
	})
}

// errorReader always returns (0, err) to simulate a failing read source.
type errorReader struct{ err error }

func (r *errorReader) Read(_ []byte) (int, error) { return 0, r.err }

func TestStreamFileStdin(t *testing.T) {
	t.Parallel()

	t.Run("empty reader writes nothing", func(t *testing.T) {
		t.Parallel()
		var buf bytes.Buffer
		if err := streamFileStdin(context.Background(), &buf, bytes.NewReader(nil)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if buf.Len() != 0 {
			t.Errorf("got %d bytes written, want 0", buf.Len())
		}
	})

	t.Run("all data forwarded correctly", func(t *testing.T) {
		t.Parallel()
		data := bytes.Repeat([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 512) // 2 KiB
		var buf bytes.Buffer
		if err := streamFileStdin(context.Background(), &buf, bytes.NewReader(data)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(buf.Bytes(), data) {
			t.Errorf("content mismatch: got %d bytes, want %d", buf.Len(), len(data))
		}
	})

	t.Run("multi-chunk crosses buffer boundaries", func(t *testing.T) {
		t.Parallel()
		// 3.5x streamFileBufSize: three full chunks plus a trailing partial.
		size := streamFileBufSize*3 + streamFileBufSize/2
		data := bytes.Repeat([]byte{0x5A}, size)
		var buf bytes.Buffer
		if err := streamFileStdin(context.Background(), &buf, bytes.NewReader(data)); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if buf.Len() != size {
			t.Errorf("got %d bytes, want %d", buf.Len(), size)
		}
	})

	t.Run("cancelled context returns error before first read", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var buf bytes.Buffer
		err := streamFileStdin(ctx, &buf, bytes.NewReader([]byte("data")))
		if !errors.Is(err, context.Canceled) {
			t.Errorf("want context.Canceled, got %v", err)
		}
	})

	t.Run("read error propagates", func(t *testing.T) {
		t.Parallel()
		sentinel := fmt.Errorf("read failed")
		var buf bytes.Buffer
		err := streamFileStdin(context.Background(), &buf, &errorReader{err: sentinel})
		if !errors.Is(err, sentinel) {
			t.Errorf("want sentinel error, got %v", err)
		}
	})
}

func TestProcessSoapResponse(t *testing.T) {
	t.Parallel()
	tr := &ntlmEncryptionTransporter{}

	t.Run("200 soap+xml passthrough", func(t *testing.T) {
		t.Parallel()
		body := []byte("<s:Envelope>ok</s:Envelope>")
		got, err := tr.processSoapResponse(http.StatusOK, "application/soap+xml;charset=UTF-8", body, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != string(body) {
			t.Errorf("got %q, want %q", got, body)
		}
	})

	t.Run("401 returns session-expired error", func(t *testing.T) {
		t.Parallel()
		_, err := tr.processSoapResponse(http.StatusUnauthorized, "text/html", []byte("unauth"), nil)
		if err == nil || !strings.Contains(err.Error(), "session expired") {
			t.Fatalf("err = %v, want 'session expired'", err)
		}
	})

	t.Run("non-200 non-401 returns error with body snippet", func(t *testing.T) {
		t.Parallel()
		_, err := tr.processSoapResponse(http.StatusInternalServerError, "text/plain", []byte("server exploded"), nil)
		if err == nil || !strings.Contains(err.Error(), "500") {
			t.Fatalf("err = %v, want status 500 in message", err)
		}
		if !strings.Contains(err.Error(), "server exploded") {
			t.Errorf("err = %v, want body snippet in message", err)
		}
	})

	t.Run("non-200 body snippet capped at 512 bytes", func(t *testing.T) {
		t.Parallel()
		long := bytes.Repeat([]byte("x"), 600)
		_, err := tr.processSoapResponse(http.StatusBadRequest, "text/plain", long, nil)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		// The error message should contain the 512-byte cap, not all 600 bytes.
		if strings.Contains(err.Error(), strings.Repeat("x", 513)) {
			t.Errorf("error message not capped: %v", err)
		}
	})

	t.Run("200 unexpected content type returns error", func(t *testing.T) {
		t.Parallel()
		_, err := tr.processSoapResponse(http.StatusOK, "text/html", []byte("<html>"), nil)
		if err == nil || !strings.Contains(err.Error(), "unexpected content type") {
			t.Fatalf("err = %v, want 'unexpected content type'", err)
		}
	})
}

func TestExtractNTLMChallenge(t *testing.T) {
	t.Parallel()

	t.Run("valid challenge decoded", func(t *testing.T) {
		t.Parallel()
		challenge := []byte("NTLM challenge bytes")
		encoded := base64.StdEncoding.EncodeToString(challenge)
		resp := &http.Response{
			Header: http.Header{"Www-Authenticate": []string{"Negotiate " + encoded}},
		}
		got, err := extractNTLMChallenge(resp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !bytes.Equal(got, challenge) {
			t.Errorf("got %q, want %q", got, challenge)
		}
	})

	t.Run("no WWW-Authenticate header returns error", func(t *testing.T) {
		t.Parallel()
		resp := &http.Response{Header: http.Header{}}
		_, err := extractNTLMChallenge(resp)
		if err == nil || !strings.Contains(err.Error(), "no NTLM challenge") {
			t.Fatalf("err = %v, want 'no NTLM challenge'", err)
		}
	})

	t.Run("header without Negotiate prefix returns error", func(t *testing.T) {
		t.Parallel()
		resp := &http.Response{
			Header: http.Header{"Www-Authenticate": []string{"Basic realm=WinRM"}},
		}
		_, err := extractNTLMChallenge(resp)
		if err == nil || !strings.Contains(err.Error(), "no NTLM challenge") {
			t.Fatalf("err = %v, want 'no NTLM challenge'", err)
		}
	})

	t.Run("invalid base64 returns error", func(t *testing.T) {
		t.Parallel()
		resp := &http.Response{
			Header: http.Header{"Www-Authenticate": []string{"Negotiate !!!not-base64!!!"}},
		}
		_, err := extractNTLMChallenge(resp)
		if err == nil || !strings.Contains(err.Error(), "decode NTLM challenge") {
			t.Fatalf("err = %v, want 'decode NTLM challenge'", err)
		}
	})
}
