// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tailscale.com/derp/derpserver"
	"tailscale.com/types/key"
)

func TestPolicySyncEndpoint(t *testing.T) {
	got, err := policySyncEndpoint("https://coord.example.com/coordinator/report")
	if err != nil || got != "https://coord.example.com/coordinator/policy" {
		t.Fatalf("endpoint=%q err=%v", got, err)
	}
	if _, err := policySyncEndpoint("https://coord.example.com/coordinator/reportx"); err == nil {
		t.Fatal("accepted non-report path")
	}
	if _, err := policySyncEndpoint("https://coord.example.com/other"); err == nil {
		t.Fatal("accepted unrelated path")
	}
	if _, err := policySyncEndpoint("https://coord.example.com"); err == nil {
		t.Fatal("accepted missing path")
	}
}

func TestPolicySyncSeed(t *testing.T) {
	t.Run("missing file seeds empty", func(t *testing.T) {
		s := derpserver.New(key.NewNode(), t.Logf)
		defer s.Close()
		c := &tailnetPolicySyncClient{server: s, nodeID: "node", path: filepath.Join(t.TempDir(), "missing.json")}
		if err := c.seedPolicy(); err != nil {
			t.Fatal(err)
		}
		if c.revision != 0 {
			t.Fatalf("revision=%d", c.revision)
		}
		if _, err := os.Stat(c.path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("seed created file")
		}
	})

	t.Run("file with revision", func(t *testing.T) {
		data := []byte(`{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":3}`)
		path := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		s := derpserver.New(key.NewNode(), t.Logf)
		defer s.Close()
		c := &tailnetPolicySyncClient{server: s, nodeID: "node", path: path}
		if err := c.seedPolicy(); err != nil {
			t.Fatal(err)
		}
		if c.revision != 3 {
			t.Fatalf("revision=%d", c.revision)
		}
		if c.sha != sha256.Sum256(data) {
			t.Fatal("sha mismatch")
		}
	})

	t.Run("invalid file seeds empty", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "policy.json")
		if err := os.WriteFile(path, []byte(`not json`), 0600); err != nil {
			t.Fatal(err)
		}
		s := derpserver.New(key.NewNode(), t.Logf)
		defer s.Close()
		c := &tailnetPolicySyncClient{server: s, nodeID: "node", path: path}
		if err := c.seedPolicy(); err != nil {
			t.Fatal(err)
		}
		if c.revision != 0 {
			t.Fatalf("revision=%d", c.revision)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatal("seed removed input file")
		}
	})
}

func TestPolicySyncLifecycle(t *testing.T) {
	var (
		mu       sync.Mutex
		status   int
		response string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	path := filepath.Join(t.TempDir(), "policy.json")
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		path:     path,
		http:     &http.Client{Timeout: 5 * time.Second},
	}

	// The initial file on disk is revision 1; every request below reports the
	// current mutable response.
	respond := func(code int, body string) {
		mu.Lock()
		defer mu.Unlock()
		status, response = code, body
	}
	respond(http.StatusOK, `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":1}`)
	if err := os.WriteFile(path, []byte(response), 0600); err != nil {
		t.Fatal(err)
	}

	// ① a higher revision replaces the file and installs the new policy.
	updated := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1},"net-b":{"upload_bytes_per_second":2,"download_bytes_per_second":2}},"policyRevision":2}`
	respond(http.StatusOK, updated)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != updated {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if c.sha != sha256.Sum256([]byte(updated)) {
		t.Fatal("sha mismatch after apply")
	}
	if c.dirty || c.pending != nil {
		t.Fatal("applied branch left pending state")
	}

	// ② the same revision and body is unchanged.
	respond(http.StatusOK, updated)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != updated {
		t.Fatalf("file=%q err=%v", got, err)
	}

	// ③ an older revision is ignored without touching the file.
	respond(http.StatusOK, `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":1}`)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != updated {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if c.sha != sha256.Sum256([]byte(updated)) {
		t.Fatal("sha changed after lower-revision conflict")
	}
	if c.dirty {
		t.Fatal("conflict marked the file dirty")
	}

	// ④ an equal revision with different content is also a conflict.
	respond(http.StatusOK, `{"tailnets":{"net-a":{"upload_bytes_per_second":3,"download_bytes_per_second":3}},"policyRevision":2}`)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != updated {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if c.sha != sha256.Sum256([]byte(updated)) {
		t.Fatal("sha changed after equal-revision conflict")
	}
	if c.dirty {
		t.Fatal("conflict marked the file dirty")
	}

	// ⑤ a non-200 response is an error.
	respond(http.StatusInternalServerError, `{}`)
	if err := c.sync(context.Background()); err == nil {
		t.Fatal("accepted HTTP 500")
	}

	// ⑥ a 200 with an invalid body is an error.
	respond(http.StatusOK, `{`)
	if err := c.sync(context.Background()); err == nil {
		t.Fatal("accepted invalid JSON")
	}

	// ⑦ an oversized response is an error.
	respond(http.StatusOK, `{"tailnets":{},"policyRevision":9}`+strings.Repeat(" ", policySyncMaxBody))
	if err := c.sync(context.Background()); err == nil {
		t.Fatal("accepted oversized response")
	}

	// ⑧ a further revision removes the network and rewrites the file.
	removed := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":3}`
	respond(http.StatusOK, removed)
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 3 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != removed {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if c.dirty || c.pending != nil {
		t.Fatal("applied branch left pending state")
	}
}

func TestPolicySyncRequestShape(t *testing.T) {
	var (
		mu     sync.Mutex
		method string
		auth   string
		body   string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		method, auth = r.Method, r.Header.Get("Authorization")
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		body = string(got)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"tailnets":{},"policyRevision":1}`)
	}))
	defer srv.Close()

	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		path:     filepath.Join(t.TempDir(), "policy.json"),
		http:     &http.Client{Timeout: 5 * time.Second},
	}
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if method != http.MethodPost {
		t.Fatalf("method=%q", method)
	}
	if auth != "Bearer token" {
		t.Fatalf("auth=%q", auth)
	}
	if body != `{"version":1,"nodeId":"node"}` {
		t.Fatalf("body=%s", body)
	}
}

func TestPolicySyncPersistFailure(t *testing.T) {
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	dir := t.TempDir()
	body := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":2}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		http:     &http.Client{Timeout: 5 * time.Second},
	}
	// A missing parent directory makes the first persist fail while the parsed
	// revision stays visible in memory.
	c.path = filepath.Join(dir, "missing", "policy.json")
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 || !c.dirty {
		t.Fatalf("revision=%d dirty=%v", c.revision, c.dirty)
	}
	if _, err := os.Stat(c.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("persist created file in missing directory")
	}
	if !strings.Contains(logs.String(), "result=persist_failed") {
		t.Fatalf("log missing persist_failed: %v", logs.String())
	}

	// Point the client at a writable directory; the same body now persists.
	c.path = filepath.Join(dir, "policy.json")
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.dirty || c.pending != nil {
		t.Fatal("persist state not cleared after successful write")
	}
	got, err := os.ReadFile(c.path)
	if err != nil || string(got) != body {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if !strings.Contains(logs.String(), "result=persisted") {
		t.Fatalf("log missing persisted: %v", logs.String())
	}
}

// A failed write must be retried on every later cycle, even when the fetch
// itself fails, and the run loop must keep reporting the failure line.
func TestPolicySyncPersistRetryWhenFetchFails(t *testing.T) {
	var (
		mu       sync.Mutex
		status   int
		response string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	dir := t.TempDir()
	rev2 := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1},"net-b":{"upload_bytes_per_second":2,"download_bytes_per_second":2}},"policyRevision":2}`
	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		http:     &http.Client{Timeout: 5 * time.Second},
	}
	// A nonexistent parent directory makes the first write fail.
	c.path = filepath.Join(dir, "missing", "policy.json")

	mu.Lock()
	status, response = http.StatusOK, rev2
	mu.Unlock()
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 || !c.dirty || string(c.pending) != rev2 {
		t.Fatalf("revision=%d dirty=%v pending=%q", c.revision, c.dirty, c.pending)
	}
	if _, err := os.Stat(c.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed write created file in missing directory")
	}
	if !strings.Contains(logs.String(), "result=persist_failed") {
		t.Fatalf("log missing persist_failed: %v", logs.String())
	}

	// A failing fetch still retries the pending write before reporting.
	mu.Lock()
	status, response = http.StatusServiceUnavailable, `{}`
	mu.Unlock()
	c.path = filepath.Join(dir, "policy.json")
	if err := c.sync(context.Background()); err == nil {
		t.Fatal("accepted HTTP 503")
	}
	if c.dirty {
		t.Fatal("dirty remains true after retried write succeeded")
	}
	if c.pending != nil {
		t.Fatal("pending bytes retained after successful write")
	}
	got, err := os.ReadFile(c.path)
	if err != nil || string(got) != rev2 {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if !strings.Contains(logs.String(), "result=persisted") {
		t.Fatalf("log missing persisted: %v", logs.String())
	}

	// The run loop keeps emitting its failure line after the retry hook.
	ticks := make(chan time.Time)
	close(ticks)
	c.run(context.Background(), ticks)
	if !strings.Contains(logs.String(), "result=failure code=http_status failures=1") {
		t.Fatalf("log missing failure line: %v", logs.String())
	}
}

// A 200 response without policyRevision is not a usable policy document.
func TestPolicySyncRejectsResponseWithoutRevision(t *testing.T) {
	var (
		mu       sync.Mutex
		response string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	baseline := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":2}`
	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		path:     path,
		http:     &http.Client{Timeout: 5 * time.Second},
	}

	mu.Lock()
	response = baseline
	mu.Unlock()
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}

	// A valid policy document that omits policyRevision is rejected and leaves
	// the installed state untouched.
	mu.Lock()
	response = `{"tailnets":{"net-a":{"upload_bytes_per_second":9,"download_bytes_per_second":9}}}`
	mu.Unlock()
	if err := c.sync(context.Background()); err == nil {
		t.Fatal("accepted response without policyRevision")
	}
	if c.revision != 2 {
		t.Fatalf("revision=%d", c.revision)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != baseline {
		t.Fatalf("file=%q err=%v", got, err)
	}
}

// While the file is unwritable, a higher revision replaces the in-memory
// policy and stays pending; a later cycle with the same revision rewrites it.
func TestPolicySyncHigherRevisionWhileDirty(t *testing.T) {
	var (
		mu       sync.Mutex
		response string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	dir := t.TempDir()
	rev2 := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1},"net-b":{"upload_bytes_per_second":2,"download_bytes_per_second":2}},"policyRevision":2}`
	rev3 := `{"tailnets":{"net-a":{"upload_bytes_per_second":3,"download_bytes_per_second":3}},"policyRevision":3}`
	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:   s,
		endpoint: srv.URL + "/coordinator/policy",
		nodeID:   "node",
		token:    "token",
		http:     &http.Client{Timeout: 5 * time.Second},
	}
	c.path = filepath.Join(dir, "missing", "policy.json")

	mu.Lock()
	response = rev2
	mu.Unlock()
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 2 || !c.dirty || string(c.pending) != rev2 {
		t.Fatalf("revision=%d dirty=%v pending=%q", c.revision, c.dirty, c.pending)
	}

	// A higher revision applies in memory and queues its own bytes; the
	// unwritable path keeps the write pending.
	mu.Lock()
	response = rev3
	mu.Unlock()
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.revision != 3 || !c.dirty || string(c.pending) != rev3 {
		t.Fatalf("revision=%d dirty=%v pending=%q", c.revision, c.dirty, c.pending)
	}
	if _, err := os.Stat(c.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("failed write created file in missing directory")
	}

	// Point the client at a writable directory; the pending rev3 bytes land and
	// the next identical fetch reports unchanged.
	c.path = filepath.Join(dir, "policy.json")
	if err := c.sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.dirty || c.pending != nil {
		t.Fatalf("dirty=%v pending=%q", c.dirty, c.pending)
	}
	got, err := os.ReadFile(c.path)
	if err != nil || string(got) != rev3 {
		t.Fatalf("file=%q err=%v", got, err)
	}

	// A clean client leaves the document untouched on a later retry.
	c.retryPersist()
	got, err = os.ReadFile(c.path)
	if err != nil || string(got) != rev3 {
		t.Fatalf("retry rewrote the file: %q err=%v", got, err)
	}
	if c.dirty || c.pending != nil {
		t.Fatal("retry mutated clean state")
	}
}

// A dirty client without pending bytes must not clobber the file with an
// empty write; the guard leaves the on-disk document untouched.
func TestPolicySyncRetryPersistWithoutPending(t *testing.T) {
	var logs strings.Builder
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	original := `{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1}},"policyRevision":2}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	s := derpserver.New(key.NewNode(), t.Logf)
	defer s.Close()
	c := &tailnetPolicySyncClient{
		server:  s,
		nodeID:  "node",
		token:   "token",
		path:    path,
		http:    &http.Client{Timeout: 5 * time.Second},
		dirty:   true,
		pending: nil,
	}
	c.retryPersist()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != original {
		t.Fatalf("file=%q err=%v", got, err)
	}
	if !c.dirty || c.pending != nil {
		t.Fatal("guard cleared pending state without writing")
	}
	if strings.Contains(logs.String(), "result=persisted") {
		t.Fatal("empty retry wrote the file")
	}
}

func TestValidateTailnetPolicySyncMode(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		tailnet, coordinator string
		account, sync        bool
		wantErr              bool
	}{
		{name: "sync disabled", account: true, coordinator: "https://coord.example.com"},
		{name: "sync disabled without other flags"},
		{name: "missing tailnet", account: true, coordinator: "https://coord.example.com", sync: true, wantErr: true},
		{name: "missing account identity", tailnet: "net", coordinator: "https://coord.example.com", sync: true, wantErr: true},
		{name: "missing coordinator config", tailnet: "net", account: true, sync: true, wantErr: true},
		{name: "all set", tailnet: "net", account: true, coordinator: "https://coord.example.com", sync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTailnetPolicySyncMode(tc.tailnet, tc.account, tc.coordinator, tc.sync)
			if (err != nil) != tc.wantErr {
				t.Fatalf("sync=%t account=%t coordinator=%q tailnet=%q err=%v", tc.sync, tc.account, tc.coordinator, tc.tailnet, err)
			}
		})
	}
}

func TestTailnetPolicySyncStartupValidation(t *testing.T) {
	config := filepath.Join(t.TempDir(), "must-not-create.key")
	args := []string{
		"-test.run=^TestTailnetStartupHelperProcess$",
		"-tailnet-rate-config=unused",
		"-verify-client-url=http://127.0.0.1/verify",
		"-verify-client-url-fail-open=false",
		"-tailnet-account-identity=true",
		"-tailnet-policy-sync=true",
		"-c=" + config,
	}
	command := exec.Command(os.Args[0], args...)
	command.Env = append(os.Environ(), "DERPER_TAILNET_STARTUP_HELPER=1")
	output, err := command.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), "requires --tailnet-rate-config, --tailnet-account-identity and --tailnet-coordinator-config") {
		t.Fatalf("exit=%v output=%s", err, output)
	}
	if _, err := os.Stat(config); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("startup touched server key")
	}
}
