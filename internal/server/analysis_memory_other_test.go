//go:build !windows

package server

func processPeakWorkingSetBytes() uint64 { return 0 }
