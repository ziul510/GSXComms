// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"math"
	"time"
	"unsafe"
)

var systemParametersInfo = user.NewProc("SystemParametersInfoW")

// Recover the line multiplier used by go-gui when it emits a Win32 wheel event
func win32WheelLines() uint32 {
	const spiGetWheelScrollLines = 0x0068
	var lines uint32
	result, _, _ := systemParametersInfo.Call(spiGetWheelScrollLines, 0, uintptr(unsafe.Pointer(&lines)), 0)
	// Match the backend fallback and its approximation for a page at a time
	switch {
	case result == 0 || lines == 0:
		return 3
	case lines == ^uint32(0):
		return 25
	default:
		return lines
	}
}

// Keep one partial Win32 wheel notch per Settings slider
type sliderWheel struct {
	units int
	at    time.Time
}

// Recover whole detents from high-resolution Win32 wheel packets
func (w *sliderWheel) add(now time.Time, scrollY float32, lines uint32) int {
	// shortcut: reverse v0.101.0's line conversion until go-gui exposes detents
	const unitsPerDetent = 120
	units := int(math.Round(float64(scrollY) * unitsPerDetent / float64(lines)))
	// Drop an old remainder when the gesture pauses or changes direction
	if now.Sub(w.at) > 500*time.Millisecond || (w.units < 0) != (units < 0) {
		w.units = 0
	}
	total := w.units + units
	w.units, w.at = total%unitsPerDetent, now
	return total / unitsPerDetent
}
