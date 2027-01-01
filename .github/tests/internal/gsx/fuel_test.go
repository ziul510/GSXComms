// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import "testing"

func TestFuelChoicesUseLiveRows(t *testing.T) {
	menu := RemoteMenu{Visible: true, Title: "Select refueling level", Entries: []RemoteMenuEntry{
		{Index: 0, Text: "GSX Choice"},
		{Index: 1, Text: "50%", Disabled: true},
		{Index: 2, Text: "Fill to 80 per cent"},
		{Index: 3, Text: "100%"},
		{Index: 4, Text: "Reserve 100%"},
	}}
	if !menu.IsFuelQuantity() {
		t.Fatal("visible refueling menu did not expose a fuel quantity prompt")
	}
	for _, tc := range []struct {
		input string
		want  int
	}{
		{"one", 0},
		{"option three", 2},
		{"80%", 2},
		{"Fill to 80 per cent", 2},
		{"reserve 100%", 4},
		{"50%", -1},
		{"number two", -1},
		{"100%", -1}, // Duplicate percentages require a slot or unique label.
		{"option nine", -1},
	} {
		if got := menu.FuelChoice(tc.input); got != tc.want {
			t.Errorf("%q resolved to %d, want %d", tc.input, got, tc.want)
		}
	}
	menu.Visible = false
	if menu.IsFuelQuantity() {
		t.Fatal("hidden menu exposed a fuel quantity prompt")
	}
}
