// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"reflect"
	"testing"

	"github.com/ziul510/GSXCommsGo/internal/gsx"
)

// Route spoken and typed fuel quantities against the live in-sim prompt
func TestFuelQuantityCommandUsesPendingGSXMenu(t *testing.T) {
	const full = "Fuel to 100% (24,000 lbs)"
	for _, tc := range []struct {
		name, input        string
		overlay, duplicate bool
		stale, disabled    bool
		choice             int
	}{
		{name: "bare number", input: "Seven.", choice: 6},
		{name: "displayed number", input: "option seven", overlay: true, choice: 6},
		{name: "bare percentage", input: "100", choice: 6},
		{name: "spoken percentage", input: "100 percent", choice: 6},
		{name: "word percentage", input: "one hundred per cent", choice: 6},
		{name: "full label", input: full, choice: 6},
		{name: "spoken full label", input: "Fuel to one hundred percent, 24,000 lbs", choice: 6},
		{name: "ambiguous percentage", input: "100 percent", duplicate: true, choice: -1},
		{name: "full label disambiguates", input: full, duplicate: true, choice: 6},
		{name: "unavailable quantity", input: "99 percent", choice: -1},
		{name: "unavailable slot", input: "option nine", choice: -1},
		{name: "stale overlay", input: "Seven", overlay: true, stale: true, choice: -1},
		{name: "disabled", input: "100 percent", disabled: true, choice: -1},
		{name: "ambiguous service command", input: "board and refuel", choice: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := testCouatlState(t)
			s.cfg.Put("enable_menu_matching", false)
			s.overlay = tc.overlay
			page := f.update(func(live *gsx.RemoteSnapshot) {
				labels := []string{"10%", "25%", "40%", "50%", "65%", "80%", full}
				if tc.duplicate {
					labels = append(labels, "100% (SimBrief block fuel)")
				}
				live.Menu = testPage(2, "Select refueling level", labels...)
				live.Menu.Entries[6].Disabled = tc.disabled
			})
			if tc.stale {
				page.Menu = testPage(1, "Ramp", "Refuel")
			}
			s.applyRemoteUpdate(gsx.RemoteUpdate{Snapshot: page})
			s.submitCommand(tc.input, true)
			runQueued(t, s, s.jobs)
			got := f.recorded()
			if tc.choice < 0 && len(got) != 0 || tc.choice >= 0 && !reflect.DeepEqual(got, []any{tc.choice}) {
				t.Fatalf("fuel command sent %v; want slot %d", got, tc.choice)
			}
		})
	}
}
