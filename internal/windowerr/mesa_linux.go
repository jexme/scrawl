//go:build linux

package windowerr

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"syscall"

	"github.com/jexme/scrawl/internal/i18n"
)

// When the GPU driver cannot give a window an OpenGL context, the program starts again with the
// Mesa EGL vendor: Mesa falls back to software rendering, so the window opens on any machine.
// The typical case is the NVIDIA driver updated without a reboot: the kernel module and the
// libraries differ in version, and NVIDIA's eglInitialize fails with EGL_BAD_ACCESS (0x3002).
// libglvnd picks the vendor once per process, so it cannot be switched without a new start.
const (
	vendorEnv  = "__EGL_VENDOR_LIBRARY_FILENAMES"
	retriedEnv = "SCRAWL_MESA_RETRY" // set in the restarted process, so it does not restart again
)

var (
	mesaVendorFiles = []string{
		"/usr/share/glvnd/egl_vendor.d/50_mesa.json",
		"/etc/glvnd/egl_vendor.d/50_mesa.json",
	}
	execProgram = syscall.Exec // returns only if the start failed

	// RestartEnv holds extra NAME=value pairs for the restarted process only: the caller sets it
	// before opening a window whose choice the new start could not make on its own.
	RestartEnv []string

	retryMu   sync.Mutex
	retryDone bool
)

// retryWithMesa replaces the process with a new start of the same command on Mesa, if err is a
// GPU error and this has not been tried yet. Otherwise (or if the start fails) it returns.
func retryWithMesa(err error) {
	if !gpuError(err) || os.Getenv(retriedEnv) != "" {
		return
	}
	mesa := mesaVendorFile()
	if mesa == "" || os.Getenv(vendorEnv) == mesa {
		return
	}
	exe, e := os.Executable()
	if e != nil {
		return
	}
	// Every window of the process fails the same way: the first one restarts, the rest wait
	// here and vanish with the process.
	retryMu.Lock()
	defer retryMu.Unlock()
	if retryDone {
		return
	}
	retryDone = true
	fmt.Fprintf(os.Stderr, i18n.T("the GPU driver could not open the window (%v); starting again with Mesa software rendering")+"\n", err)
	env := append(withoutEnv(os.Environ(), vendorEnv, retriedEnv), vendorEnv+"="+mesa, retriedEnv+"=1")
	env = append(env, RestartEnv...)
	execProgram(exe, os.Args, env)
}

// gpuError reports whether err came from creating the OpenGL (EGL) or Vulkan context.
func gpuError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "egl") || strings.Contains(s, "vulkan")
}

func mesaVendorFile() string {
	for _, f := range mesaVendorFiles {
		if _, err := os.Stat(f); err == nil {
			return f
		}
	}
	return ""
}

func withoutEnv(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		keep := true
		for _, n := range names {
			if strings.HasPrefix(kv, n+"=") {
				keep = false
			}
		}
		if keep {
			out = append(out, kv)
		}
	}
	return out
}
