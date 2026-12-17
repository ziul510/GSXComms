// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"github.com/ziul510/GSXCommsGo/internal/gsx"
	"golang.org/x/sys/windows"
)

type remoteControl interface {
	Snapshot() gsx.RemoteSnapshot
	Changes() <-chan struct{}
	OpenMenu(context.Context, uint64) error
	ToggleMenu(context.Context, uint64) error
	CloseMenu(context.Context, uint64) error
	CloseMenuAt(context.Context, uint64, uint64) error
	Pick(context.Context, uint64, uint64, int) error
	SubmitInput(context.Context, uint64, uint64, string) error
	CancelInput(context.Context, uint64, uint64) error
}

type menuRef struct{ generation, revision uint64 }
type promptRef struct{ generation, token uint64 }

func pageOf(s gsx.RemoteSnapshot) menuRef { return menuRef{s.Generation, s.Menu.Revision} }

type menuControl struct {
	remote   remoteControl
	owned    *menuRef
	shown    *menuRef
	picked   *menuRef
	answered promptRef
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	remote := gsx.NewRemote()
	// Keep the connection alive through guarded cleanup on exit
	remoteCtx, stopRemote := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRemote()
	go remote.Run(remoteCtx)
	menu := &menuControl{remote: remote}
	defer func() { menu.releaseIdle() }()
	if len(os.Args) > 1 && os.Args[1] == "--ipc" {
		ipc(ctx, menu, os.Stdin, os.Stdout)
		return
	}
	console(ctx, menu)
}

// Own only the first visible page opened by this client
func (c *menuControl) open(ctx context.Context, toggle bool) bool {
	previous := c.remote.Snapshot()
	if !previous.Ready || (!toggle && previous.Prompt != nil && !previous.Menu.Visible) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if toggle {
		if err := c.remote.ToggleMenu(ctx, previous.Generation); err != nil {
			return false
		}
		if previous.Menu.Visible {
			c.owned = nil
			return true
		}
	} else if !previous.Menu.Visible {
		if err := c.remote.OpenMenu(ctx, previous.Generation); err != nil {
			return false
		}
	}
	for {
		changed := c.remote.Changes()
		current := c.remote.Snapshot()
		if !current.Ready || current.Generation != previous.Generation {
			return false
		}
		if current.Menu.Visible && len(current.Menu.Entries) > 0 {
			ref := pageOf(current)
			c.shown = &ref
			if !previous.Menu.Visible && current.Prompt == nil {
				c.owned = &ref
			}
			return true
		}
		if current.Prompt != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// Drop ownership when another client, a choice, or the engine replaces the page
func (c *menuControl) active(s gsx.RemoteSnapshot) bool {
	return c.owned != nil && pageOf(s) == *c.owned && s.Ready && s.Menu.Visible && s.Prompt == nil
}

func (c *menuControl) releaseIdle() {
	s := c.remote.Snapshot()
	if c.active(s) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.remote.CloseMenuAt(ctx, s.Generation, s.Menu.Revision)
	}
	c.owned = nil
}

// Close the current menu only for an explicit close command
func (c *menuControl) close(ctx context.Context) bool {
	s := c.remote.Snapshot()
	if !s.Ready {
		return false
	}
	if !s.Menu.Visible {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	err := c.remote.CloseMenu(ctx, s.Generation)
	if err == nil || errors.Is(err, gsx.ErrOutcomeUnknown) {
		c.owned = nil
	}
	return err == nil
}

// Bind SELECT to the most recent page returned to this client
func (c *menuControl) selectRow(ctx context.Context, current gsx.RemoteSnapshot, index int) bool {
	ref := pageOf(current)
	if !current.Ready || !current.Menu.Visible ||
		(c.shown != nil && *c.shown != ref) || (c.picked != nil && *c.picked == ref) {
		return false
	}
	for _, entry := range current.Menu.Entries {
		if entry.Index != index || entry.Disabled {
			continue
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		err := c.remote.Pick(ctx, ref.generation, ref.revision, index)
		// Retire the selected page if GSX could have processed the choice
		if err == nil || errors.Is(err, gsx.ErrOutcomeUnknown) {
			c.shown, c.picked, c.owned = &ref, &ref, nil
		}
		return err == nil
	}
	return false
}

type ipcPrompt struct {
	Gen         uint64 `json:"gen"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Default     string `json:"default"`
	MaxLength   int    `json:"maxLength"`
}

// Report disabled slots in the same index order as the existing options array
func (c *menuControl) menuMessage(s gsx.RemoteSnapshot) map[string]any {
	if s.Ready && s.Menu.Visible {
		ref := pageOf(s)
		c.shown = &ref
	}
	title := "GSX Menu"
	options, disabled := []string{}, []bool{}
	if s.Menu.Visible {
		if s.Menu.Title != "" {
			title = s.Menu.Title
		}
		for _, entry := range s.Menu.Entries {
			options = append(options, entry.Text)
			disabled = append(disabled, entry.Disabled)
		}
	}
	var prompt *ipcPrompt
	if p := s.Prompt; p != nil {
		prompt = &ipcPrompt{p.Token, p.Title, p.Description, p.Default, p.MaxLength}
	}
	return map[string]any{"status": "ok", "title": title, "options": options, "disabled": disabled, "prompt": prompt, "active": s.Menu.Visible, "remote_active": c.active(s)}
}

func ipc(ctx context.Context, c *menuControl, in io.Reader, out io.Writer) {
	send := json.NewEncoder(out)
	msg := func(p map[string]any) { _ = send.Encode(p) }
	msg(map[string]any{"status": "ok", "ready": true, "connected": c.remote.Snapshot().Connected})
	// Read stdin separately so idle clients cannot block cleanup
	inputCtx, stopInput := context.WithCancel(ctx)
	defer stopInput()
	lines := make(chan string)
	go func() {
		defer close(lines)
		r := bufio.NewScanner(in)
		for r.Scan() {
			select {
			case lines <- strings.TrimSpace(r.Text()):
			case <-inputCtx.Done():
				return
			}
		}
	}()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if c.owned != nil && time.Since(last) >= 10*time.Second {
				c.releaseIdle()
			}
		case line, ok := <-lines:
			if !ok {
				return
			}
			s := c.remote.Snapshot()
			switch {
			case line == "":
			case line == "PING":
				msg(map[string]any{"status": "ok", "connected": s.Connected})
			case line == "OPEN_MENU":
				msg(map[string]any{"status": "ok", "menu_opened": c.open(ctx, false)})
			case line == "CLOSE_MENU":
				msg(map[string]any{"status": "ok", "menu_closed": c.close(ctx)})
			case line == "GET_MENU":
				msg(c.menuMessage(s))
			case strings.HasPrefix(line, "SELECT:"):
				n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "SELECT:")))
				if err != nil {
					msg(map[string]any{"status": "error", "message": "Invalid SELECT command: " + line})
					break
				}
				msg(map[string]any{"status": "ok", "selected": n, "success": c.selectRow(ctx, s, n)})
			case strings.HasPrefix(line, "SUBMIT_INPUT:"):
				var answer struct {
					Gen  uint64  `json:"gen"`
					Text *string `json:"text"`
				}
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "SUBMIT_INPUT:")), &answer); err != nil || answer.Gen == 0 || answer.Text == nil {
					msg(map[string]any{"status": "error", "message": "Invalid SUBMIT_INPUT command"})
					break
				}
				success := c.answer(ctx, s, answer.Gen, answer.Text)
				msg(map[string]any{"status": "ok", "submitted": success, "success": success})
			case strings.HasPrefix(line, "CANCEL_INPUT:"):
				gen, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "CANCEL_INPUT:")), 10, 64)
				if err != nil || gen == 0 {
					msg(map[string]any{"status": "error", "message": "Invalid CANCEL_INPUT command"})
					break
				}
				success := c.answer(ctx, s, gen, nil)
				msg(map[string]any{"status": "ok", "canceled": success, "success": success})
			case line == "SHUTDOWN":
				msg(map[string]any{"status": "ok", "shutdown": true})
				return
			default:
				msg(map[string]any{"status": "error", "message": "Unknown command: " + line})
			}
			last = time.Now()
		}
	}
}

// Validate the exact prompt token and the documented text length
func (c *menuControl) answer(ctx context.Context, s gsx.RemoteSnapshot, token uint64, value *string) bool {
	ref := promptRef{s.Generation, token}
	if !s.Ready || s.Prompt == nil || s.Prompt.Token != token || c.answered == ref {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var err error
	switch {
	case value == nil:
		err = c.remote.CancelInput(ctx, s.Generation, token)
	case s.Prompt.MaxLength > 0 && utf8.RuneCountInString(*value) > s.Prompt.MaxLength:
		return false
	default:
		err = c.remote.SubmitInput(ctx, s.Generation, token, *value)
	}
	if err == nil || errors.Is(err, gsx.ErrOutcomeUnknown) {
		c.answered = ref
	}
	return err == nil
}

// Match the Win32 INPUT_RECORD header and its KEY_EVENT_RECORD union member
type consoleInputRecord struct {
	eventType                   uint16
	_                           uint16
	keyDown                     int32
	repeat, virtualKey, scanKey uint16
	character                   uint16
	controlKeys                 uint32
}

// Use the Unicode field so an extended key cannot consume a printable character
func (r consoleInputRecord) typedCharacter() rune {
	const keyEvent = 1
	if r.eventType == keyEvent && r.keyDown != 0 {
		return rune(r.character)
	}
	return 0
}

func console(ctx context.Context, c *menuControl) {
	// Keep console input available when standard input is redirected
	consoleName, _ := windows.UTF16PtrFromString("CONIN$")
	inputHandle, err := windows.CreateFile(consoleName, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(inputHandle)
	kernel := windows.NewLazySystemDLL("kernel32.dll")
	pending := kernel.NewProc("GetNumberOfConsoleInputEvents")
	read := kernel.NewProc("ReadConsoleInputW")
	var events [64]consoleInputRecord
	fmt.Print("\x1b[2J\x1b[H")
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var frame string
	var last time.Time
	var prompt gsx.RemoteSnapshot
	var input []rune
	var highSurrogate rune
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var count uint32
		ok, _, _ := pending.Call(uintptr(inputHandle), uintptr(unsafe.Pointer(&count)))
		if ok == 0 {
			return
		}
		// Read only pending records so the menu redraw and idle timer keep running
		if count > 0 {
			ok, _, _ = read.Call(uintptr(inputHandle), uintptr(unsafe.Pointer(&events[0])), uintptr(min(count, uint32(len(events)))), uintptr(unsafe.Pointer(&count)))
			if ok == 0 {
				return
			}
		}
		for _, event := range events[:count] {
			k := event.typedCharacter()
			if k == 0 {
				continue
			}
			last = time.Now()
			if p := prompt.Prompt; p != nil {
				if c.answered == (promptRef{prompt.Generation, p.Token}) {
					continue
				}
				switch k {
				case 27:
					c.answer(ctx, c.remote.Snapshot(), p.Token, nil)
				case '\r':
					text := string(input)
					c.answer(ctx, c.remote.Snapshot(), p.Token, &text)
				case '\b':
					if len(input) > 0 {
						input = input[:len(input)-1]
					}
				default:
					r := rune(k)
					if r >= 0xd800 && r <= 0xdbff {
						highSurrogate = r
						continue
					}
					if highSurrogate != 0 {
						r = utf16.DecodeRune(highSurrogate, r)
						highSurrogate = 0
					}
					if r != unicode.ReplacementChar && unicode.IsPrint(r) && (p.MaxLength <= 0 || len(input) < p.MaxLength) {
						input = append(input, r)
					}
				}
				continue
			}
			switch {
			case k == 27 || k == 'q' || k == 'Q':
				return
			case k == 'm' || k == 'M':
				c.open(ctx, true)
			case k == '0':
				c.close(ctx)
			case k >= '1' && k <= '9':
				c.selectRow(ctx, c.remote.Snapshot(), int(k-'1'))
			}
		}
		if c.owned != nil && time.Since(last) >= 5*time.Second {
			c.releaseIdle()
		}
		s := c.remote.Snapshot()
		if s.Prompt == nil {
			input, highSurrogate = nil, 0
		} else if prompt.Prompt == nil || prompt.Generation != s.Generation || prompt.Prompt.Token != s.Prompt.Token {
			input, highSurrogate = []rune(s.Prompt.Default), 0
		}
		prompt = s
		var b strings.Builder
		if s.Menu.Visible {
			ref := pageOf(s)
			c.shown = &ref
			for _, entry := range s.Menu.Entries {
				fmt.Fprintf(&b, "%d. %s", entry.Index+1, entry.Text)
				if entry.Disabled {
					b.WriteString(" (disabled)")
				}
				b.WriteByte('\n')
			}
		}
		if p := s.Prompt; p != nil {
			fmt.Fprintln(&b, p.Title)
			if p.Description != "" {
				fmt.Fprintln(&b, p.Description)
			}
			if c.answered == (promptRef{s.Generation, p.Token}) {
				fmt.Fprintln(&b, "Waiting for GSX")
			} else {
				fmt.Fprintf(&b, "> %s\nEnter to submit, Esc to cancel\n", string(input))
			}
		}
		// Avoid clearing the console and repainting an identical menu every tick
		if next := b.String(); next != frame {
			fmt.Print("\x1b[2J\x1b[H", next)
			frame = next
		}
	}
}
