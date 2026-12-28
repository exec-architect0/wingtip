//go:build !desktop

package pipewire

import "testing"

func TestStubUnavailableOutsideDesktopBuild(t *testing.T) {
	// the pure build must fail cleanly with the install hint, not panic
	_, err := New(0, 0, 0)
	if err != ErrUnavailable {
		t.Fatalf("New = %v, want ErrUnavailable", err)
	}
}
