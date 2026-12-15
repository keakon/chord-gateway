//go:build !darwin && !windows

package gateway

import "os"

func checkConfigExtendedACL(*os.File) error { return nil }

func configHasExtendedACL(*os.File) (bool, error) { return false, nil }

func removeConfigExtendedACL(*os.File) error { return nil }
