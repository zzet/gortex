//go:build !linux && !darwin && !windows

package platform

import "errors"

func bootID() (string, error) { return "", errors.New("no boot identity on this platform") }

func sameBoot(recorded, current string) (bool, error) { return recorded == current, nil }
