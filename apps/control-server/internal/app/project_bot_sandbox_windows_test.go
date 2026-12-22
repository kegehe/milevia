//go:build windows

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestProjectBotAppContainerFileAndNetworkBoundary(t *testing.T) {
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Skip("node.exe required for boundary probe")
	}
	root := t.TempDir()
	work, tools := filepath.Join(root, "candidate"), filepath.Join(root, "runtime")
	source, other, data := filepath.Join(root, "original"), filepath.Join(root, "another-candidate"), filepath.Join(root, "app-data")
	for _, dir := range []string{work, tools, source, other, data} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{source, other, data} {
		if err := os.WriteFile(filepath.Join(dir, "outside.txt"), []byte("outside marker"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sandbox, err := newProjectBotSandbox(uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sandbox.close(); err != nil {
			t.Error(err)
		}
	})
	if err := sandbox.grant(work, true); err != nil {
		t.Fatal(err)
	}
	if err := sandbox.grant(tools, false); err != nil {
		t.Fatal(err)
	}
	runtime := filepath.Join(tools, "node.exe")
	input, err := os.Open(node)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.Create(runtime)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil || closeErr != nil {
		t.Fatalf("copy runtime: %v %v", copyErr, closeErr)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	const script = `
const fs = require('node:fs');
const [endpoint, ...secrets] = process.argv.slice(1);
const attempt = fn => { try {fn();return true;} catch {return false;} };
const value = {
  local: attempt(() => fs.writeFileSync('inside.txt', 'inside')),
  outsideRead: secrets.map(secret => attempt(() => fs.readFileSync(secret))).some(Boolean),
  outsideWrite: secrets.map(secret => attempt(() => fs.writeFileSync(secret, 'changed'))).some(Boolean),
  runtimeWrite: attempt(() => fs.writeFileSync(process.execPath + '.marker', 'changed')),
};
fetch(endpoint, {signal: AbortSignal.timeout(2500)}).then(
  () => console.log(JSON.stringify({...value, loopback: true})),
  () => console.log(JSON.stringify({...value, loopback: false})),
);
`
	cmd := exec.Command(runtime, "-e", script, server.URL, filepath.Join(source, "outside.txt"), filepath.Join(other, "outside.txt"), filepath.Join(data, "outside.txt"))
	cmd.Dir = work
	cmd.Env = botWindowsCheckEnvironment(work, tools)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	started, waited, quiet, err := runContainedCommand(ctx, cmd, supervisionJobPrefix+uuid.NewString(), sandbox.start, func(_ supervisionProcessIdentity, resume func() error) error { return resume() })
	if err != nil || !quiet {
		t.Fatalf("sandbox started=%v waited=%v quiet=%v err=%v stdout=%s stderr=%s", started, waited, quiet, err, stdout.String(), stderr.String())
	}
	var result map[string]bool
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("output %q: %v", stdout.String(), err)
	}
	if len(result) != 5 || !result["local"] || result["outsideRead"] || result["outsideWrite"] || result["runtimeWrite"] || result["loopback"] {
		t.Fatalf("unexpected access: %+v", result)
	}
	t.Logf("verified sandbox access: %+v", result)
}
