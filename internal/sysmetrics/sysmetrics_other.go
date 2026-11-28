//go:build !linux && !darwin && !windows

package sysmetrics

import "errors"

func readCPU() (cpuTicks, error)                      { return cpuTicks{}, errors.ErrUnsupported }
func readMem() (used, total uint64, err error)        { return 0, 0, errors.ErrUnsupported }
func readDisk(string) (used, total uint64, err error) { return 0, 0, errors.ErrUnsupported }
