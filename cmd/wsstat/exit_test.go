package main

import (
	"bytes"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runMainEnv makes the test binary act as the wsstat binary: TestMain runs main with the
// arguments that follow "--" on the command line, so a test can observe the real exit code
// and the real stdout/stderr split.
const runMainEnv = "WSSTAT_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		for i, arg := range os.Args {
			if arg == "--" {
				os.Args = append([]string{"wsstat"}, os.Args[i+1:]...)
				break
			}
		}
		main()
		os.Exit(0)
	}
	m.Run()
}

// runBinary runs main in a child process with args and returns its exit code, stdout, and
// stderr.
func runBinary(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"--"}, args...)...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		return exitErr.ExitCode(), out.String(), errOut.String()
	}
	require.NoError(t, err)
	return 0, out.String(), errOut.String()
}

// TestExitCodes pins the process exit-code contract on the real binary path: usage errors
// exit 2 with a single Error line and a help hint on stderr, runtime failures exit 1, a
// failing check exits 3, and requested help goes to stdout with exit 0.
func TestExitCodes(t *testing.T) {
	t.Parallel()
	echo := checkEchoServer(t, nil)
	failing := checkEchoServer(t, func(w http.ResponseWriter, _ *http.Request) {
		hijack101(t, w) // accepting version 99 fails negotiation.version-reject
	})

	cases := []struct {
		name   string
		args   []string
		code   int
		stderr string // exact stderr, when set
		stdout string // substring of stdout, when set
	}{
		{"no args", nil, exitUsage, "", ""},
		{"empty header name", []string{"-H", ":v", echo}, exitUsage,
			"Error: invalid value \":v\" for flag -H: header name must not be empty\n" +
				"Run 'wsstat measure -h' for usage.\n", ""},
		{"unknown flag", []string{"--once", echo}, exitUsage,
			"Error: flag provided but not defined: -once\n" +
				"Run 'wsstat measure -h' for usage.\n", ""},
		{"unknown flag under json", []string{"stream", "-o", "json", "--bogus", echo}, exitUsage,
			"Error: flag provided but not defined: -bogus\n" +
				"Run 'wsstat stream -h' for usage.\n", ""},
		{"bad resolve port", []string{"--resolve", "h:x:127.0.0.1", echo}, exitUsage,
			"Error: invalid value \"h:x:127.0.0.1\" for flag -resolve: invalid port \"x\"\n" +
				"Run 'wsstat measure -h' for usage.\n", ""},
		{"validation error", []string{"-c", "0", echo}, exitUsage,
			"Error: --count must be greater than zero\n", ""},
		{"validation error under json", []string{"-o", "json", "-c", "0", echo}, exitUsage,
			"Error: --count must be greater than zero\n", ""},
		{"bad output", []string{"-o", "yaml", echo}, exitUsage,
			"Error: --output must be text, json, or raw\n", ""},
		{"negative stream buffer", []string{"stream", "-b", "-1", "-t", "a", echo}, exitUsage,
			"Error: --buffer must be zero or greater\n", ""},
		{"bad body", []string{"--body", "bogus", echo}, exitUsage,
			"Error: --body must be auto or compact\n", ""},
		{"ping interval below floor", []string{"ping", "-i", "5ms", echo}, exitUsage,
			"Error: --interval must be at least 10ms\n", ""},
		{"negative ping deadline", []string{"ping", "-w", "-1s", echo}, exitUsage,
			"Error: --deadline must be zero or greater\n", ""},
		{"zero ping deadline", []string{"ping", "-c", "1", "-w", "0", "-q", echo}, 0, "", ""},
		{"zero ping interval", []string{"ping", "-c", "1", "-i", "0", "-q", echo}, 0, "", ""},
		{"header with empty value", []string{"-H", "X-A:", "-q", echo}, 0, "", ""},
		{"measure help", []string{"-h"}, 0, "", "wsstat measure"},
		{"ping help", []string{"ping", "-h"}, 0, "", "0 = default (1s)"},
		{"unreachable", []string{"--timeout", "500ms", "ws://127.0.0.1:1"}, exitRuntime, "", ""},
		{"check fail", []string{"check", "--timeout", "2s", failing}, exitCheckFailed, "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := runBinary(t, tc.args...)
			assert.Equal(t, tc.code, code, "stderr: %s", stderr)
			if code == exitUsage {
				assert.Empty(t, stdout, "usage errors stay off stdout")
			}
			if tc.stderr != "" {
				assert.Equal(t, tc.stderr, stderr)
			}
			if tc.stdout != "" {
				assert.Contains(t, stdout, tc.stdout)
				assert.Empty(t, stderr, "help goes to stdout only")
			}
		})
	}
}
