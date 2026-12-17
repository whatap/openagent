//go:build unix

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// `openagent health-events-dryrun` must reach its own handler before the
// banner, and the boot logger (started at package init unless the command is
// a bare info command) must not write to stdout: the dry run's stdout is the
// JSON array alone. The AWS Health API is a local stub.
func TestHealthEventsDryRunPrintsOnlyJSONOnStdout(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Leaves time for a stray boot logger to open its file and print.
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		io.WriteString(w, `{"events":[]}`)
	}))
	defer stub.Close()

	home := t.TempDir()
	args := "health-events-dryrun -region us-east-1 -lookback 1h"
	cmd := exec.Command(os.Args[0], strings.Fields(args)...)
	cmd.Dir = home
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"WHATAP_HOME=" + home,
		"WHATAP_OPEN_HOME=" + home,
		helperArgsEnv + "=" + args,
		"AWS_ENDPOINT_URL=" + stub.URL,
		"AWS_ACCESS_KEY_ID=AKIDTEST",
		"AWS_SECRET_ACCESS_KEY=test-secret",
		"AWS_EC2_METADATA_DISABLED=true",
		"AWS_CONFIG_FILE=" + filepath.Join(home, "aws-config"),
		"AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(home, "aws-credentials"),
	}
	var stdout, stderr lockedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("dry run exited with %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
		}
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("dry run still running after 30s\nstdout:\n%s\nstderr:\n%s", stdout.String(), stderr.String())
	}
	if got := stdout.String(); got != "[]\n" {
		t.Fatalf("stdout = %q, want only the JSON array\nstderr:\n%s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "endpoint us-east-1 (config): window") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}
	if logs, _ := filepath.Glob(filepath.Join(home, "logs", "*")); len(logs) != 0 {
		t.Fatalf("the boot logger ran: %v", logs)
	}
}
