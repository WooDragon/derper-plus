// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"errors"
	"log"
	"os"
	"os/signal"
	"syscall"

	"tailscale.com/derp/derpserver"
)

// Validate before starting listeners, loading keys, or creating background work.
// The legacy modes keep their original validation and semantics.
func validateTailnetRateMode(tailnet, user, legacy, url string, local, failOpen bool) error {
	if tailnet == "" {
		return nil
	}
	if user != "" || legacy != "" {
		return errors.New("--tailnet-rate-config, --user-rate-config and --rate-config are mutually exclusive")
	}
	if url == "" {
		return errors.New("--tailnet-rate-config requires --verify-client-url")
	}
	if local {
		return errors.New("--tailnet-rate-config requires --verify-clients=false")
	}
	if failOpen {
		return errors.New("--tailnet-rate-config requires --verify-client-url-fail-open=false")
	}
	return nil
}

func validateTailnetAccountMode(tailnet string, enabled bool) error {
	if enabled && tailnet == "" {
		return errors.New("--tailnet-account-identity requires --tailnet-rate-config")
	}
	return validateTailnetCoordinatorMode(*tailnetCoordinatorConfigPath, tailnet, enabled)
}

func validateTailnetPolicySyncMode(tailnet string, account bool, coordinator string, sync bool) error {
	if !sync {
		return nil
	}
	if tailnet == "" || !account || coordinator == "" {
		return errors.New("--tailnet-policy-sync requires --tailnet-rate-config, --tailnet-account-identity and --tailnet-coordinator-config")
	}
	return nil
}

func startTailnetRateWatchers(ctx context.Context, s *derpserver.Server, path string) error {
	if err := startTailnetCoordinator(ctx, s); err != nil {
		return err
	}
	go watchTailnetRateConfig(ctx, s, path)
	return nil
}

func watchTailnetRateConfig(ctx context.Context, s *derpserver.Server, path string) {
	sighup := make(chan os.Signal, 1)
	signal.Notify(sighup, syscall.SIGHUP)
	defer signal.Stop(sighup)
	for {
		select {
		case <-ctx.Done():
			return
		case <-sighup:
			if *tailnetPolicySync {
				log.Printf("derper: policy_sync SIGHUP ignored in policy sync mode")
				continue
			}
			if err := s.LoadAndApplyTailnetRateConfig(path); err != nil {
				log.Printf("derper: tailnet rate config reload failed: %v", err)
				continue
			}
			log.Printf("derper: tailnet rate config reloaded successfully")
		}
	}
}
