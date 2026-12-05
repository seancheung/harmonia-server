//go:build !windows

package app

import "os"

func openGrowingWAV(path string) (*os.File, error) { return os.Open(path) }
