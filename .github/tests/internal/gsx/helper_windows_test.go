// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestHelperTimesOutWithoutCallerDeadline(t *testing.T) {
	const child = "GSXCOMMS_TEST_STALLED_HELPER"
	if os.Getenv(child) == "1" {
		// Complete the handshake, then hold both pipes open without replying
		fmt.Println("{}")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Run this test binary as the helper so the timeout test needs no simulator install.
	cmd := exec.Command(exe, "-test.run=^TestHelperTimesOutWithoutCallerDeadline$")
	cmd.Env = append(cmd.Environ(), child+"=1")
	transport, err := connectHelper(t.Context(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	// Keep the regression test bounded even if the transport deadline is removed
	cleanup := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
	defer cleanup.Stop()
	// Leave the caller unbounded so only the transport's own timeout can unblock the read.
	_, err = transport.GroundSpeed(context.Background())
	if !errors.Is(err, ErrSimDisconnected) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled helper returned %v", err)
	}
}

// Exercise missing and zero speed values at the read-only helper boundary.
func TestHelperDistinguishesMissingFromZeroSpeed(t *testing.T) {
	const child = "GSXCOMMS_TEST_SPEED_HELPER"
	if os.Getenv(child) == "1" {
		fmt.Println("{}")
		lines := bufio.NewScanner(os.Stdin)
		for index := 0; lines.Scan(); index++ {
			var req helperRequest
			if err := json.Unmarshal(lines.Bytes(), &req); err != nil ||
				req.Op != "get" || req.Name != "GPS GROUND SPEED" {
				fmt.Println("{\"error\":\"unexpected telemetry request\",\"fatal\":true}")
				return
			}
			// The helper can briefly produce no reading while still connected.
			if index == 0 {
				fmt.Println("{}")
			} else {
				fmt.Println("{\"value\":0}")
			}
		}
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestHelperDistinguishesMissingFromZeroSpeed$")
	cmd.Env = append(cmd.Environ(), child+"=1")
	transport, err := connectHelper(t.Context(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer transport.Close()
	if _, err := transport.GroundSpeed(t.Context()); err == nil || errors.Is(err, ErrSimDisconnected) {
		t.Fatalf("missing speed returned %v", err)
	}
	if speed, err := transport.GroundSpeed(t.Context()); err != nil || speed != 0 {
		t.Fatalf("zero speed returned %v, %v", speed, err)
	}
}
