// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package derpserver

import (
	"testing"

	"tailscale.com/types/key"
)

func TestTailnetPolicyRevisionParsing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		rev    uint64
		wantOK bool
	}{
		{name: "absent revision", input: `{"tailnets":{}}`, rev: 0, wantOK: true},
		{name: "explicit revision", input: `{"tailnets":{},"policyRevision":1}`, rev: 1, wantOK: true},
		{name: "max safe revision", input: `{"tailnets":{},"policyRevision":9007199254740991}`, rev: 9007199254740991, wantOK: true},
		{name: "policies and revision", input: `{"default":{"upload_bytes_per_second":0,"download_bytes_per_second":0},"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":2}},"policyRevision":7}`, rev: 7, wantOK: true},
		{name: "zero revision", input: `{"tailnets":{},"policyRevision":0}`},
		{name: "negative revision", input: `{"tailnets":{},"policyRevision":-1}`},
		{name: "fractional revision", input: `{"tailnets":{},"policyRevision":1.5}`},
		{name: "trailing decimal", input: `{"tailnets":{},"policyRevision":1.0}`},
		{name: "quoted revision", input: `{"tailnets":{},"policyRevision":"1"}`},
		{name: "above safe integer", input: `{"tailnets":{},"policyRevision":9007199254740992}`},
		{name: "duplicate revision field", input: `{"tailnets":{},"policyRevision":1,"policyRevision":2}`},
		{name: "unknown top-level field", input: `{"tailnets":{},"bogus":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := TailnetRatePolicyRevision([]byte(tc.input))
			if (err == nil) != tc.wantOK {
				t.Fatalf("valid=%v err=%v", tc.wantOK, err)
			}
			if err == nil && got != tc.rev {
				t.Fatalf("revision=%d want=%d", got, tc.rev)
			}
		})
	}
}

func TestApplyTailnetRateConfigBytes(t *testing.T) {
	s := New(key.NewNode(), t.Logf)
	defer s.Close()
	rev, err := s.ApplyTailnetRateConfig([]byte(`{"tailnets":{"net-a":{"upload_bytes_per_second":0,"download_bytes_per_second":0}},"policyRevision":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if rev != 5 {
		t.Fatalf("revision=%d", rev)
	}
	if s.tailnetRate == nil {
		t.Fatal("registry not created")
	}
	if !s.tailnetRate.admit("net-a") {
		t.Fatal("net-a denied")
	}
	if s.tailnetRate.admit("net-b") {
		t.Fatal("net-b accepted without policy")
	}
	rev, err = s.ApplyTailnetRateConfig([]byte(`{"tailnets":{"net-a":{"upload_bytes_per_second":1,"download_bytes_per_second":1},"net-b":{"upload_bytes_per_second":2,"download_bytes_per_second":2}},"policyRevision":6}`))
	if err != nil {
		t.Fatal(err)
	}
	if rev != 6 {
		t.Fatalf("revision=%d", rev)
	}
	if !s.tailnetRate.admit("net-b") {
		t.Fatal("net-b denied after reload")
	}
	if !s.tailnetRate.admit("net-a") {
		t.Fatal("net-a denied after reload")
	}
	if s.tailnetRate.admit("net-c") {
		t.Fatal("net-c accepted without policy")
	}
}

func TestApplyTailnetRateConfigBytesWithoutRevision(t *testing.T) {
	s := New(key.NewNode(), t.Logf)
	defer s.Close()
	rev, err := s.ApplyTailnetRateConfig([]byte(`{"tailnets":{"net-a":{"upload_bytes_per_second":0,"download_bytes_per_second":0}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if rev != 0 {
		t.Fatalf("revision=%d", rev)
	}
	if s.tailnetRate == nil || !s.tailnetRate.admit("net-a") {
		t.Fatal("legacy document did not install registry")
	}
}

func TestApplyTailnetRateConfigBytesRejectsAccountsWithoutCapability(t *testing.T) {
	s := New(key.NewNode(), t.Logf)
	defer s.Close()
	_, err := s.ApplyTailnetRateConfig([]byte(`{"tailnets":{"net-a":{"upload_bytes_per_second":0,"download_bytes_per_second":0,"accounts":{"default":{"upload_bytes_per_second":1,"download_bytes_per_second":1}}}},"policyRevision":5}`))
	if err == nil {
		t.Fatal("accounts accepted without startup account identity capability")
	}
	if s.tailnetRate != nil {
		t.Fatal("registry was created for rejected accounts config")
	}
}
