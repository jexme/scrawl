//go:build !linux

package windowerr

// RestartEnv is used only on Linux, where a GPU error restarts the program.
var RestartEnv []string

// retryWithMesa is Linux-only: elsewhere there is no libglvnd vendor to switch.
func retryWithMesa(error) {}
