// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"tailscale.com/atomicfile"
	"tailscale.com/derp/derpserver"
)

const (
	policySyncInterval = 30 * time.Second
	policySyncMaxBody  = 1 << 20
	emptyTailnetPolicy = `{"tailnets":{}}`
)

type tailnetPolicySyncClient struct {
	server   *derpserver.Server
	endpoint string
	nodeID   string
	token    string
	path     string
	http     *http.Client

	revision uint64
	sha      [32]byte
	dirty    bool
	pending  []byte
}

func policySyncEndpoint(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Path != "/coordinator/report" {
		return "", errors.New("invalid coordinator endpoint")
	}
	parsed.Path = "/coordinator/policy"
	return parsed.String(), nil
}

func policySyncSHA(sum [32]byte) string {
	return hex.EncodeToString(sum[:])[:12]
}

func readPolicySyncFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, policySyncMaxBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > policySyncMaxBody {
		return nil, errors.New("policy file too large")
	}
	return data, nil
}

func (c *tailnetPolicySyncClient) seedPolicy() error {
	data, err := readPolicySyncFile(c.path)
	var revision uint64
	if err == nil {
		revision, err = c.server.ApplyTailnetRateConfig(data)
	}
	if err == nil {
		c.revision, c.sha = revision, sha256.Sum256(data)
		log.Printf("derper: policy_sync node=%s policy_revision=%d sha=%s result=seed_loaded", c.nodeID, c.revision, policySyncSHA(c.sha))
		return nil
	}
	if _, err := c.server.ApplyTailnetRateConfig([]byte(emptyTailnetPolicy)); err != nil {
		return err
	}
	c.revision, c.sha = 0, sha256.Sum256([]byte(emptyTailnetPolicy))
	log.Printf("derper: policy_sync node=%s policy_revision=0 sha=%s result=seed_empty", c.nodeID, policySyncSHA(c.sha))
	return nil
}

func newTailnetPolicySyncClient(server *derpserver.Server, coordinatorPath, policyPath string) (*tailnetPolicySyncClient, error) {
	coordinator, err := loadCoordinatorClient(coordinatorPath)
	if err != nil {
		return nil, err
	}
	endpoint, err := policySyncEndpoint(coordinator.config.Endpoint)
	if err != nil {
		return nil, err
	}
	client := &tailnetPolicySyncClient{
		server:   server,
		endpoint: endpoint,
		nodeID:   coordinator.config.NodeID,
		token:    coordinator.token,
		path:     policyPath,
		http:     coordinator.http,
	}
	if err := client.seedPolicy(); err != nil {
		return nil, err
	}
	return client, nil
}

func (c *tailnetPolicySyncClient) logResult(revision uint64, sum [32]byte, result string) {
	log.Printf("derper: policy_sync node=%s policy_revision=%d sha=%s result=%s", c.nodeID, revision, policySyncSHA(sum), result)
}

func (c *tailnetPolicySyncClient) persist(data []byte) error {
	if err := atomicfile.WriteFile(c.path, data, 0600); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(c.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return err
	}
	return nil
}

// retryPersist rewrites the pending document at the head of every cycle, so a
// failed write is retried on the next tick regardless of the fetch outcome.
func (c *tailnetPolicySyncClient) retryPersist() {
	if !c.dirty || len(c.pending) == 0 {
		return
	}
	if err := c.persist(c.pending); err != nil {
		c.logResult(c.revision, c.sha, "persist_failed")
		return
	}
	c.pending = nil
	c.dirty = false
	c.logResult(c.revision, c.sha, "persisted")
}

func (c *tailnetPolicySyncClient) sync(ctx context.Context) error {
	c.retryPersist()
	body, err := json.Marshal(struct {
		Version int    `json:"version"`
		NodeID  string `json:"nodeId"`
	}{1, c.nodeID})
	if err != nil {
		return errors.New("request_failed")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("request_failed")
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+c.token)
	response, err := c.http.Do(request)
	if err != nil {
		return errors.New("request_failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("http_status")
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, policySyncMaxBody+1))
	if err != nil || len(data) > policySyncMaxBody {
		return errors.New("response_body")
	}
	revision, err := derpserver.TailnetRatePolicyRevision(data)
	if err != nil || revision == 0 {
		return errors.New("policy_invalid")
	}
	sum := sha256.Sum256(data)
	if revision < c.revision || (revision == c.revision && sum != c.sha) {
		c.logResult(revision, sum, "conflict")
		return nil
	}
	if revision == c.revision {
		if c.dirty {
			// retryPersist already attempted the rewrite this cycle; its
			// failure has been logged and the bytes stay pending.
			return nil
		}
		c.logResult(revision, sum, "unchanged")
		return nil
	}
	if _, err := c.server.ApplyTailnetRateConfig(data); err != nil {
		return errors.New("apply_invalid")
	}
	c.revision, c.sha = revision, sum
	if err := c.persist(data); err != nil {
		c.dirty = true
		c.pending = data
		c.logResult(revision, sum, "persist_failed")
		return nil
	}
	c.pending = nil
	c.dirty = false
	c.logResult(revision, sum, "applied")
	return nil
}

// A single loop owns the HTTP request. Production uses a time.Ticker (which
// drops ticks while busy); tests inject ticks without a production flag.
func (c *tailnetPolicySyncClient) run(ctx context.Context, ticks <-chan time.Time) {
	var failures uint64
	attempt := func() {
		if err := c.sync(ctx); err != nil {
			failures++
			log.Printf("derper: policy_sync node=%s policy_revision=%d sha=%s result=failure code=%s failures=%d", c.nodeID, c.revision, policySyncSHA(c.sha), err, failures)
		}
	}
	attempt()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok || ctx.Err() != nil {
				return
			}
			attempt()
		}
	}
}

func startTailnetPolicySync(ctx context.Context, server *derpserver.Server, path string) error {
	client, err := newTailnetPolicySyncClient(server, *tailnetCoordinatorConfigPath, path)
	if err != nil {
		return err
	}
	go func() {
		ticker := time.NewTicker(policySyncInterval)
		defer ticker.Stop()
		client.run(ctx, ticker.C)
	}()
	return nil
}
