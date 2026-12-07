// Copyright 2026 ziul510
// SPDX-License-Identifier: Apache-2.0

package gsx

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const defaultRemotePort = 8744

// discoverRemotePort reads the current Couatl port before each connection attempt
func discoverRemotePort() int {
	appData := os.Getenv("APPDATA")
	if appData == "" {
		return defaultRemotePort
	}
	file, err := os.Open(filepath.Join(appData, "Virtuali", "CouatlAddons.ini"))
	if err != nil {
		return defaultRemotePort
	}
	defer file.Close()

	inGSX := false
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\uFEFF"))
		if strings.HasPrefix(line, "[") {
			section, _, closed := strings.Cut(line, "]")
			inGSX = closed && strings.EqualFold(strings.TrimSpace(section[1:]), "gsx")
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if inGSX && found && strings.EqualFold(strings.TrimSpace(key), "remote_server_port") {
			value, _, _ = strings.Cut(value, ";")
			value, _, _ = strings.Cut(value, "#")
			port, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && port > 0 && port <= 65535 {
				return port
			}
			return defaultRemotePort
		}
	}
	return defaultRemotePort
}
