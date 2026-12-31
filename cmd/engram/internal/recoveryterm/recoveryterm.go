// Package recoveryterm keeps dashboard recovery independent of terminal colors.
package recoveryterm

import (
	"os"

	"github.com/charmbracelet/lipgloss"
)

// Bubble Tea calls lipgloss.HasDarkBackground during init, before main can
// prevent a terminal query. Under the Go spec, ready packages initialize in
// import-path order: after lipgloss, github.com/Gentleman-Programming/... sorts
// before github.com/charmbracelet/bubbletea. Keep this dependency list minimal.
func init() {
	if len(os.Args) >= 4 && os.Args[1] == "cloud" && os.Args[2] == "bootstrap" && os.Args[3] == "recover-admin" {
		lipgloss.SetHasDarkBackground(true)
	}
}
