//go:build e2e && linux

package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func readProcessRSSBytes(pid int) (int64, bool, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return 0, true, err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, true, fmt.Errorf("malformed VmRSS line: %q", line)
		}
		kib, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, true, fmt.Errorf("parse VmRSS %q: %w", fields[1], err)
		}
		return kib * 1024, true, nil
	}
	return 0, true, fmt.Errorf("VmRSS not found in /proc/%d/status", pid)
}
