// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestLiveSimConnect(t *testing.T) {
	// Reserve this test for a machine with the simulator running.
	if os.Getenv("GSXCOMMS_TEST_LIVE_MSFS") != "1" {
		t.Skip("enable with GSXCOMMS_TEST_LIVE_MSFS=1 while MSFS is running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Use the built helper to exercise the same process boundary as the app.
	helper, err := filepath.Abs(filepath.Join("..", "..", "build", "gsxsimconnect.exe"))
	if err != nil {
		t.Fatal(err)
	}
	sim, err := connectHelper(ctx, exec.Command(helper))
	if err != nil {
		t.Fatal(err)
	}
	defer sim.Close()
	speed, err := sim.GroundSpeed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	altitude, err := sim.Altitude(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := sim.Location(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("SimConnect telemetry available. Ground speed %.1f kt, altitude %.0f ft, and aircraft location received", speed, altitude)
}
