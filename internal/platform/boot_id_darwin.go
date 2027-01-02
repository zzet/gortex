package platform

import "golang.org/x/sys/unix"

func bootID() (string, error) { return unix.Sysctl("kern.bootsessionuuid") }

func sameBoot(recorded, current string) (bool, error) { return recorded == current, nil }
