//go:build gtk

package ui

// ChatBackend reports which chat front end this build and machine
// will use; doctor prints it.
func ChatBackend() string {
	if err := loadGTK(); err != nil {
		return "terminal (GTK libraries not found)"
	}
	return "gtk4 chat + pill (terminal fallback)"
}
