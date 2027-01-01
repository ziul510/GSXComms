// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"context"
	"os"
	"testing"
	"time"
)

// Check the installed Couatl connection without changing the simulator session.
func TestLiveCouatlRemote(t *testing.T) {
	if os.Getenv("GSXCOMMS_TEST_LIVE_GSX") != "1" {
		t.Skip("set GSXCOMMS_TEST_LIVE_GSX=1 in a loaded flight with the GSX Remote Control server enabled")
	}
	client := NewRemote()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	for {
		changed := client.Changes()
		snapshot := client.Snapshot()
		// Some builds fill the service list with patches after the initial snapshot.
		if snapshot.Ready && len(snapshot.Services) != 0 {
			if !snapshot.Capabilities.Services || !snapshot.Capabilities.Menu {
				t.Fatalf("installed GSX lacks service or menu support: %+v", snapshot.Capabilities)
			}
			t.Logf("Couatl v2 ready with %d live services and menu visible=%t", len(snapshot.Services), snapshot.Menu.Visible)
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("no running Couatl v2 session with services: connected=%t ready=%t services=%d",
				snapshot.Connected, snapshot.Ready, len(snapshot.Services))
		}
	}
}
