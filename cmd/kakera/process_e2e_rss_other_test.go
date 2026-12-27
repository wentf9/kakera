//go:build e2e && !linux

package main

func readProcessRSSBytes(int) (int64, bool, error) {
	return 0, false, nil
}
