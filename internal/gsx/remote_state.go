// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"encoding/json"
	"maps"
	"slices"
)

// RemoteCapabilities describe the supported GSX features this client uses
type RemoteCapabilities struct {
	Services bool
	Menu     bool
	Prompts  bool
}

// RemoteSnapshot contains the latest accepted state for one Couatl generation
type RemoteSnapshot struct {
	Connected        bool
	Ready            bool
	Restarting       bool
	Generation       uint64
	Capabilities     RemoteCapabilities
	Menu             RemoteMenu
	Prompt           *RemotePrompt
	Services         map[string]RemoteService
	ServicesRevision uint64
	timers           map[string]RemoteGPUConnection
}

// RemoteMenu pairs the current page with its live visibility and revision
type RemoteMenu struct {
	Visible  bool
	Revision uint64
	Title    string
	Entries  []RemoteMenuEntry
}

// RemoteMenuEntry keeps the wire index even when options are disabled
type RemoteMenuEntry struct {
	Index    int
	Text     string
	Disabled bool
}

// RemotePrompt identifies one observed text prompt within a generation
type RemotePrompt struct {
	Token       uint64
	Title       string
	Description string
	Default     string
	MaxLength   int
	gen         uint64
}

// RemoteService reports the lifecycle of one exact Couatl service ID
type RemoteService struct {
	ID           string                 `json:"id"`
	DisplayName  string                 `json:"displayName"`
	State        string                 `json:"state"`
	StateRaw     int                    `json:"stateRaw"`
	StateText    string                 `json:"stateText"`
	CanTrigger   bool                   `json:"canTrigger"`
	Waiting      bool                   `json:"waiting"`
	ProgressText string                 `json:"progressText"`
	StatusText   string                 `json:"statusText"`
	Progress     *RemoteServiceProgress `json:"progress"`
	Detail       RemoteServiceDetail    `json:"detail"`
	// Couatl sends equipment billing separately from the service list
	Timer RemoteGPUConnection `json:"-"`
}

// Equal compares service values across independently decoded state updates
func (service RemoteService) Equal(other RemoteService) bool {
	a, b := service.Progress, other.Progress
	service.Progress, other.Progress = nil, nil
	return service == other && (a == nil && b == nil || a != nil && b != nil && *a == *b)
}

// RemoteServiceDetail retains the GPU signal without depending on other service data
type RemoteServiceDetail struct {
	Connected RemoteGPUConnection `json:"connected,omitempty"`
	// Optional equipment flags use the same strict boolean decoder as GPU
	Docked   RemoteGPUConnection `json:"docked,omitempty"`
	Deployed RemoteGPUConnection `json:"deployed,omitempty"`
	Phase    string              `json:"phase,omitempty"`
}

// Keep the subscription alive when optional service detail is not an object
func (detail *RemoteServiceDetail) UnmarshalJSON(data []byte) error {
	type wireDetail RemoteServiceDetail
	// Free-form phases may be objects, only strings can describe attachment
	var value struct {
		wireDetail
		Phase json.RawMessage `json:"phase"`
	}
	if len(data) != 0 && data[0] == '{' {
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
	}
	*detail = RemoteServiceDetail(value.wireDetail)
	// Ignore unexpected optional types without dropping the subscription
	if len(value.Phase) > 0 && value.Phase[0] == '"' {
		return json.Unmarshal(value.Phase, &detail.Phase)
	}
	return nil
}

// RemoteGPUConnection distinguishes a reported false from an absent value
type RemoteGPUConnection string

const (
	GPUConnectionUnknown RemoteGPUConnection = ""
	GPUConnected         RemoteGPUConnection = "connected"
	GPUDisconnected      RemoteGPUConnection = "disconnected"
)

// Decode only the boolean values verified on the Couatl wire
func (connection *RemoteGPUConnection) UnmarshalJSON(data []byte) error {
	switch string(data) {
	case "true":
		*connection = GPUConnected
	case "false":
		*connection = GPUDisconnected
	default:
		*connection = GPUConnectionUnknown
	}
	return nil
}

// Encode the same boolean shape used by Couatl
func (connection RemoteGPUConnection) MarshalJSON() ([]byte, error) {
	switch connection {
	case GPUConnected:
		return []byte("true"), nil
	case GPUDisconnected:
		return []byte("false"), nil
	default:
		return []byte("null"), nil
	}
}

// RemoteServiceProgress is the optional numeric progress reported by Couatl
type RemoteServiceProgress struct {
	Current float64 `json:"current"`
	Total   float64 `json:"total"`
	Unit    string  `json:"unit"`
}

// RemoteUpdate carries an ordered state change and marks silent audio baselines
type RemoteUpdate struct {
	Snapshot        RemoteSnapshot
	Baseline        bool
	ServicesChanged bool
}

// clone isolates both subscribers and callers from the internal state
func (state RemoteSnapshot) clone() RemoteSnapshot {
	state.Menu.Entries = slices.Clone(state.Menu.Entries)
	if state.Prompt != nil {
		prompt := *state.Prompt
		state.Prompt = &prompt
	}
	state.Services = maps.Clone(state.Services)
	for id, service := range state.Services {
		// Join independent patches only on the caller's copy of the services
		service.Timer = state.timers[id]
		if service.Progress != nil {
			progress := *service.Progress
			service.Progress = &progress
		}
		state.Services[id] = service
	}
	return state
}

// remoteFrame decodes only fields used by the app, even for large messages
type remoteFrame struct {
	Version      int               `json:"v"`
	Type         string            `json:"type"`
	Protocol     int               `json:"protocol"`
	GSXRunning   *bool             `json:"gsxRunning"`
	AuthRequired *bool             `json:"authRequired"`
	Capabilities []string          `json:"capabilities"`
	ID           string            `json:"id"`
	OK           *bool             `json:"ok"`
	Error        *CommandError     `json:"error"`
	Topic        string            `json:"topic"`
	Restarting   bool              `json:"restarting"`
	Path         string            `json:"path"`
	Menu         *remoteWireMenu   `json:"menu"`
	MenuShown    bool              `json:"menuShown"`
	Prompt       *remoteWirePrompt `json:"prompt"`
	Services     []RemoteService   `json:"services"`
	Billing      json.RawMessage   `json:"billing"`
}

// GSX bills manual equipment use from attachment until dismissal
func equipmentTimers(data json.RawMessage) map[string]RemoteGPUConnection {
	var billing struct {
		Timers []struct {
			SubService string
			Running    RemoteGPUConnection
		}
	}
	// Billing is optional and malformed data must not retire the connection
	if json.Unmarshal(data, &billing) != nil {
		return nil
	}
	result := make(map[string]RemoteGPUConnection)
	// Ignore passenger buses and other unrelated charges
	for _, timer := range billing.Timers {
		// Billing names differ from trigger IDs for stairs and jetways
		switch timer.SubService {
		case "PassengerStairs":
			result["OperateStairs"] = timer.Running
		case "Jetway", "Jetways":
			result["OperateJetways"] = timer.Running
		case "GPU":
			result["GPU"] = timer.Running
		}
	}
	return result
}

// remoteWireMenu keeps the menu fields needed for rendering and wire indices
type remoteWireMenu struct {
	Title    string   `json:"title"`
	Header   string   `json:"header"`
	Entries  []string `json:"entries"`
	Disabled []bool   `json:"disabled"`
}

// remoteWirePrompt keeps the numeric gen required by the input command
type remoteWirePrompt struct {
	Kind        string  `json:"kind"`
	Gen         *uint64 `json:"gen"`
	Title       string  `json:"title"`
	Description string  `json:"description"`
	Default     string  `json:"default"`
	MaxLength   int     `json:"maxLength"`
}

// replace updates the page without changing its separate visibility key
func (menu *RemoteMenu) replace(wire *remoteWireMenu) {
	*menu = RemoteMenu{Visible: menu.Visible, Revision: menu.Revision + 1}
	if wire == nil {
		return
	}
	menu.Title = wire.Title
	if menu.Title == "" {
		menu.Title = wire.Header
	}
	menu.Entries = make([]RemoteMenuEntry, len(wire.Entries))
	for i, text := range wire.Entries {
		menu.Entries[i] = RemoteMenuEntry{Index: i, Text: text, Disabled: i < len(wire.Disabled) && wire.Disabled[i]}
	}
}

// setPromptLocked preserves identity only while the same wire prompt remains live
func (r *Remote) setPromptLocked(wire *remoteWirePrompt) {
	if wire == nil || wire.Kind != "text" || wire.Gen == nil {
		r.state.Prompt = nil
		return
	}
	if r.state.Prompt == nil || r.state.Prompt.gen != *wire.Gen {
		r.promptToken++
	}
	r.state.Prompt = &RemotePrompt{
		Token: r.promptToken, gen: *wire.Gen, Title: wire.Title,
		Description: wire.Description, Default: wire.Default, MaxLength: wire.MaxLength,
	}
}

// servicesByID preserves the difference between absent services and an empty list
func servicesByID(services []RemoteService) map[string]RemoteService {
	if services == nil {
		return nil
	}
	byID := make(map[string]RemoteService, len(services))
	for _, service := range services {
		if service.ID != "" {
			byID[service.ID] = service
		}
	}
	return byID
}

// decodeRemotePatch leaves unrelated patch values out of the Go state entirely
func decodeRemotePatch[T any](data []byte) (T, error) {
	var patch struct {
		Value T `json:"value"`
	}
	err := json.Unmarshal(data, &patch)
	return patch.Value, err
}
