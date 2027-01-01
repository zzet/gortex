package platform

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// bootIDTolerance is how far the computed start of the machine may move when
// the clock is corrected.
const bootIDTolerance = 60

// Windows has no id for a boot, so the time of the boot and the time since
// then, in seconds, stand for it.
func bootID() (string, error) {
	up := windows.DurationSinceBoot()
	return fmt.Sprintf("%d %d", time.Now().Add(-up).Unix(), int64(up.Seconds())), nil
}

func sameBoot(recorded, current string) (bool, error) {
	var boot, up, bootNow, upNow int64
	if _, err := fmt.Sscanf(recorded, "%d %d", &boot, &up); err != nil {
		return false, err
	}
	if _, err := fmt.Sscanf(current, "%d %d", &bootNow, &upNow); err != nil {
		return false, err
	}
	if upNow < up {
		return false, nil
	}
	if moved := bootNow - boot; moved < -bootIDTolerance || moved > bootIDTolerance {
		return false, errors.New("the machine has restarted or its clock was changed")
	}
	return true, nil
}
