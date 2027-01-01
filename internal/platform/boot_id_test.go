package platform

import "testing"

func TestBootIDNamesTheCurrentBoot(t *testing.T) {
	id, err := BootID()
	if err != nil || id == "" {
		t.Fatalf("BootID() = %q, %v", id, err)
	}
	if same, err := SameBoot(id); err != nil || !same {
		t.Fatalf("SameBoot(%q) = %v, %v", id, same, err)
	}
	// The form of the id on Linux and macOS, and a longer run since 2001 on Windows.
	for _, other := range []string{"12345678-abcd-1234-5678-123456789abc", "1000000000 4000000000"} {
		if same, _ := SameBoot(other); same {
			t.Fatalf("SameBoot(%q) is true", other)
		}
	}
}
