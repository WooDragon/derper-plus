// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package derphttp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"tailscale.com/derp"
	"tailscale.com/derp/derphttp"
	"tailscale.com/net/netmon"
	"tailscale.com/types/key"
)

// policySyncProbe is written by test/integration/policy-sync.mjs, which owns the
// Worker, coordinator bridge and derper binary. The probe only holds two admitted
// DERP clients and samples once per second whether a numbered packet still reaches
// the receiver while both connections keep answering ping.
type policySyncProbe struct {
	URL      string `json:"url"`
	Sender   string `json:"sender"`
	Receiver string `json:"receiver"`
	Seconds  int    `json:"seconds"`
	Ready    string `json:"ready"`
	Output   string `json:"output"`
}

type policySyncSample struct {
	At        int64 `json:"at"`
	Delivered bool  `json:"delivered"`
	Pinged    bool  `json:"pinged"`
}

// The warm-up is recorded for evidence but never asserted: it absorbs first-packet effects after admission.
type policySyncWarmup struct {
	Delivered bool  `json:"delivered"`
	ElapsedMs int64 `json:"elapsedMs"`
}

type policySyncOutput struct {
	Warmup  policySyncWarmup   `json:"warmup"`
	Samples []policySyncSample `json:"samples"`
}

type policySyncPacket struct {
	data []byte
	err  error
}

// Opt-in only: the probe is meaningful only under the Node driver.
func TestWorkerJointPolicySyncProbe(t *testing.T) {
	input := os.Getenv("DERP_POLICY_SYNC_PROBE")
	if input == "" {
		t.Skip("run npm test:integration in derp-admission-worker")
	}
	data, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	var probe policySyncProbe
	if err := json.Unmarshal(data, &probe); err != nil {
		t.Fatal(err)
	}
	sender := policySyncPrivate(t, probe.Sender)
	receiver := policySyncPrivate(t, probe.Receiver)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	senderClient, _ := policySyncConnect(t, ctx, probe.URL, sender)
	defer senderClient.Close()
	receiverClient, received := policySyncConnect(t, ctx, probe.URL, receiver)
	defer receiverClient.Close()
	warmPayload := []byte("policy-sync-warmup")
	warmStart := time.Now()
	if err := senderClient.Send(receiver.Public(), warmPayload); err != nil {
		t.Fatal(err)
	}
	warmup := policySyncWarmup{Delivered: policySyncAwait(received, warmPayload, 3*time.Second)}
	warmup.ElapsedMs = time.Since(warmStart).Milliseconds()
	if err := os.WriteFile(probe.Ready, []byte("ready\n"), 0600); err != nil {
		t.Fatal(err)
	}
	samples := make([]policySyncSample, 0, probe.Seconds)
	for seq := 1; seq <= probe.Seconds; seq++ {
		tick := time.Now()
		payload := []byte(fmt.Sprintf("policy-sync-%06d", seq))
		sample := policySyncSample{At: tick.UnixMilli()}
		if err := senderClient.Send(receiver.Public(), payload); err != nil {
			t.Fatal(err)
		}
		sample.Delivered = policySyncAwait(received, payload, 800*time.Millisecond)
		pingCtx, cancelPing := context.WithTimeout(context.Background(), time.Second)
		sample.Pinged = senderClient.Ping(pingCtx) == nil && receiverClient.Ping(pingCtx) == nil
		cancelPing()
		samples = append(samples, sample)
		if rest := time.Second - time.Since(tick); rest > 0 {
			time.Sleep(rest)
		}
	}
	out, err := json.Marshal(policySyncOutput{Warmup: warmup, Samples: samples})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(probe.Output, out, 0600); err != nil {
		t.Fatal(err)
	}
}

func policySyncPrivate(t *testing.T, text string) key.NodePrivate {
	t.Helper()
	var private key.NodePrivate
	if err := private.UnmarshalText([]byte(text)); err != nil {
		t.Fatal(err)
	}
	return private
}

func policySyncConnect(t *testing.T, ctx context.Context, url string, private key.NodePrivate) (*derphttp.Client, <-chan policySyncPacket) {
	t.Helper()
	client, err := derphttp.NewClient(private, url, t.Logf, netmon.NewStatic())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	packets := make(chan policySyncPacket, 32)
	go func() {
		for {
			msg, err := client.Recv()
			if err != nil {
				packets <- policySyncPacket{err: err}
				return
			}
			if packet, ok := msg.(derp.ReceivedPacket); ok {
				packets <- policySyncPacket{data: append([]byte(nil), packet.Data...)}
			}
		}
	}()
	return client, packets
}

// policySyncAwait drains stale packets until the current payload arrives or the window closes.
func policySyncAwait(packets <-chan policySyncPacket, payload []byte, wait time.Duration) bool {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		select {
		case packet := <-packets:
			if packet.err != nil {
				return false
			}
			if bytes.Equal(packet.data, payload) {
				return true
			}
		case <-deadline.C:
			return false
		}
	}
}
