//go:build linux

package windowerr

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// stubRetry replaces exec and the Mesa vendor file for one test and returns the recorded starts.
func stubRetry(t *testing.T, mesaExists bool) *[][]string {
	t.Helper()
	mesa := filepath.Join(t.TempDir(), "50_mesa.json")
	if mesaExists {
		if err := os.WriteFile(mesa, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var envs [][]string
	oldFiles, oldExec := mesaVendorFiles, execProgram
	mesaVendorFiles = []string{mesa}
	execProgram = func(_ string, _ []string, env []string) error {
		envs = append(envs, env)
		return errors.New("stub: no exec")
	}
	retryDone = false
	t.Cleanup(func() { mesaVendorFiles, execProgram, retryDone, RestartEnv = oldFiles, oldExec, false, nil })
	t.Setenv(retriedEnv, "")
	os.Unsetenv(retriedEnv)
	t.Setenv(vendorEnv, "/usr/share/glvnd/egl_vendor.d/10_nvidia.json")
	return &envs
}

func TestRetryWithMesaRestartsOnEGLError(t *testing.T) {
	envs := stubRetry(t, true)
	RestartEnv = []string{"SCRAWL_WELCOME=1"}
	retryWithMesa(errors.New("eglInitialize failed: 0x3002"))
	if len(*envs) != 1 {
		t.Fatalf("ожидался один перезапуск, было %d", len(*envs))
	}
	env := (*envs)[0]
	if !slices.Contains(env, vendorEnv+"="+mesaVendorFiles[0]) || !slices.Contains(env, retriedEnv+"=1") {
		t.Errorf("в окружении нет вендора Mesa или метки повтора: %v", env)
	}
	if !slices.Contains(env, "SCRAWL_WELCOME=1") {
		t.Error("RestartEnv должен попасть в окружение нового процесса")
	}
	if slices.Contains(env, vendorEnv+"=/usr/share/glvnd/egl_vendor.d/10_nvidia.json") {
		t.Error("старое значение вендора должно быть убрано")
	}
	retryWithMesa(errors.New("eglInitialize failed: 0x3002"))
	if len(*envs) != 1 {
		t.Error("второй раз в том же процессе перезапуск не повторяется")
	}
}

func TestRetryWithMesaSkips(t *testing.T) {
	envs := stubRetry(t, true)
	retryWithMesa(errors.New("x11: could not open display"))
	if len(*envs) != 0 {
		t.Error("ошибка не от GPU не должна перезапускать программу")
	}

	t.Setenv(retriedEnv, "1")
	retryWithMesa(errors.New("eglInitialize failed: 0x3002"))
	if len(*envs) != 0 {
		t.Error("уже перезапущенный процесс не должен перезапускаться снова")
	}

	envs = stubRetry(t, false)
	retryWithMesa(errors.New("vulkan: vkCreateInstance: VK_ERROR_INCOMPATIBLE_DRIVER"))
	if len(*envs) != 0 {
		t.Error("без Mesa перезапускать некуда")
	}
}
