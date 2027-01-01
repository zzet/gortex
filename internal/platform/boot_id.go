package platform

// BootID names the current run of the operating system. It is meant to be
// stored and compared later with SameBoot, and fails where it can't be read.
func BootID() (string, error) { return bootID() }

// SameBoot reports whether the machine is still in the run of the operating
// system that recorded names. An id that can't be read or parsed is an error.
func SameBoot(recorded string) (bool, error) {
	current, err := bootID()
	if err != nil {
		return false, err
	}
	return sameBoot(recorded, current)
}
