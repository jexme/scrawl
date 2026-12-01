package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sumOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func targzWith(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// serveRelease serves files as a GitHub release and returns its assets; downloadPrefix points
// at the server for the duration of the test.
func serveRelease(t *testing.T, files map[string][]byte) []Asset {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/dl/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	old := downloadPrefix
	downloadPrefix = srv.URL + "/dl/"
	t.Cleanup(func() { downloadPrefix = old })
	var assets []Asset
	for name, b := range files {
		assets = append(assets, Asset{Name: name, URL: downloadPrefix + name, Size: int64(len(b))})
	}
	return assets
}

// fakeSystem makes the package see the given OS and running binary.
func fakeSystem(t *testing.T, goos, exe string, deb bool) {
	t.Helper()
	oldOS, oldArch, oldExe, oldDeb := targetOS, targetArch, executable, debInstalled
	targetOS, targetArch = goos, "amd64"
	executable = func() (string, error) { return exe, nil }
	debInstalled = func() bool { return deb }
	t.Cleanup(func() { targetOS, targetArch, executable, debInstalled = oldOS, oldArch, oldExe, oldDeb })
}

func TestFindSum(t *testing.T) {
	list := "cbdef134ea765f5d0791f3bc92f4cecc95482a7fc417a102d0b7c8f19b251d88  scrawl-v0.1.0-rc6-linux-amd64.tar.gz\n" +
		"7d4768244718effda216fcad4b9eee6f063941be575994c1196a1f7f53b93714 *scrawl_0.1.0.rc6_amd64.deb\n" +
		"nothex  broken.deb\n"
	if s, ok := findSum(list, "scrawl_0.1.0.rc6_amd64.deb"); !ok || !strings.HasPrefix(s, "7d47") {
		t.Errorf("сумма .deb (со звёздочкой): %q %v", s, ok)
	}
	if _, ok := findSum(list, "scrawl"); ok {
		t.Error("имя должно совпадать целиком")
	}
	if _, ok := findSum(list, "broken.deb"); ok {
		t.Error("строка без шестнадцатеричной суммы не годится")
	}
}

func TestAssetFor(t *testing.T) {
	assets := []Asset{
		{Name: "scrawl-v0.1.0-rc6-linux-amd64.tar.gz"}, {Name: "scrawl-v0.1.0-rc6-linux-arm64.tar.gz"},
		{Name: "scrawl-v0.1.0-rc6-windows-amd64-setup.exe"}, {Name: "scrawl-v0.1.0-rc6-windows-amd64.exe"},
		{Name: "scrawl-v0.1.0-rc6-windows-amd64.zip"}, {Name: "scrawl_0.1.0.rc6_amd64.deb"}, {Name: "scrawl_0.1.0.rc6_arm64.deb"},
		{Name: "SHA256SUMS"},
	}
	cases := []struct {
		goos, arch string
		m          Method
		want       string
	}{
		{"linux", "amd64", MethodDeb, "scrawl_0.1.0.rc6_amd64.deb"},
		{"linux", "arm64", MethodDeb, "scrawl_0.1.0.rc6_arm64.deb"},
		{"linux", "amd64", MethodReplace, "scrawl-v0.1.0-rc6-linux-amd64.tar.gz"},
		{"linux", "arm64", MethodReplace, "scrawl-v0.1.0-rc6-linux-arm64.tar.gz"},
		{"windows", "amd64", MethodReplace, "scrawl-v0.1.0-rc6-windows-amd64.exe"}, // not the installer
		{"linux", "amd64", MethodNone, ""},
	}
	defer func(o, a string) { targetOS, targetArch = o, a }(targetOS, targetArch)
	for _, c := range cases {
		targetOS, targetArch = c.goos, c.arch
		a, ok := assetFor(c.m, assets)
		if a.Name != c.want || ok != (c.want != "") {
			t.Errorf("%s/%s метод %d: %q %v, ожидали %q", c.goos, c.arch, c.m, a.Name, ok, c.want)
		}
	}
	targetOS, targetArch = "linux", "amd64"
	if _, ok := assetFor(MethodDeb, []Asset{{Name: "../scrawl_1_amd64.deb"}}); ok {
		t.Error("имя с путём не должно приниматься")
	}
}

func TestDetect(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "scrawl")

	fakeSystem(t, "linux", "/usr/bin/scrawl", true)
	if m := detect("/usr/bin/scrawl"); m != MethodDeb {
		t.Errorf("/usr/bin из .deb: %d", m)
	}
	debInstalled = func() bool { return false }
	if m := detect("/usr/bin/scrawl"); m != MethodNone {
		t.Errorf("/usr/bin без пакета (make install): %d", m)
	}
	if m := detect(exe); m != MethodReplace {
		t.Errorf("папка, куда можно писать: %d", m)
	}
	// Unix permissions: a folder without write access (root and Windows ignore the bits).
	if os.Geteuid() != 0 && runtime.GOOS != "windows" {
		ro := filepath.Join(dir, "ro")
		os.Mkdir(ro, 0o500)
		defer os.Chmod(ro, 0o700)
		if m := detect(filepath.Join(ro, "scrawl")); m != MethodNone {
			t.Errorf("папка только для чтения: %d", m)
		}
	}
	targetOS = "windows"
	if m := detect(`C:\Users\a\scoop\apps\scrawl\current\scrawl.exe`); m != MethodNone {
		t.Errorf("Scoop обновляет сам: %d", m)
	}
	targetOS = "darwin"
	if m := detect(exe); m != MethodNone {
		t.Errorf("другие системы: %d", m)
	}
}

func TestInstallFromArchive(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "scrawl")
	os.WriteFile(exe, []byte("OLD"), 0o755)
	fakeSystem(t, "linux", exe, false)
	tgz := targzWith(t, map[string]string{"scrawl-v9.0.0-linux-amd64/scrawl": "NEW", "scrawl-v9.0.0-linux-amd64/README.md": "x"})
	name := "scrawl-v9.0.0-linux-amd64.tar.gz"
	assets := serveRelease(t, map[string][]byte{name: tgz, "SHA256SUMS": []byte(sumOf(tgz) + "  " + name + "\n")})
	r := Result{Latest: "v9.0.0", Newer: true, Comparable: true, Assets: assets}
	if !CanInstall(r) {
		t.Fatal("копия из архива в папке, куда можно писать, обновляется сама")
	}
	var lines []string
	msg, err := Install(context.Background(), r, func(s string) { lines = append(lines, s) })
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "NEW" {
		t.Errorf("файл не заменён: %q", b)
	}
	if fi, _ := os.Stat(exe); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o755 {
		t.Errorf("права %v", fi.Mode())
	}
	if !strings.Contains(msg, "v9.0.0") || len(lines) == 0 {
		t.Errorf("сообщение %q, ход %q", msg, lines)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".scrawl-*")); len(left) != 0 {
		t.Errorf("остались временные файлы: %v", left)
	}
}

func TestInstallRejectsBadChecksum(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "scrawl")
	os.WriteFile(exe, []byte("OLD"), 0o755)
	fakeSystem(t, "linux", exe, false)
	tgz := targzWith(t, map[string]string{"x/scrawl": "EVIL"})
	name := "scrawl-v9.0.0-linux-amd64.tar.gz"
	assets := serveRelease(t, map[string][]byte{name: tgz, "SHA256SUMS": []byte(sumOf([]byte("other")) + "  " + name + "\n")})
	_, err := Install(context.Background(), Result{Latest: "v9.0.0", Newer: true, Assets: assets}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("ожидали ошибку контрольной суммы, получили %v", err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "OLD" {
		t.Errorf("при неверной сумме файл трогать нельзя: %q", b)
	}
}

func TestInstallWindowsSwapsTheRunningExe(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "scrawl.exe")
	os.WriteFile(exe, []byte("OLD"), 0o755)
	fakeSystem(t, "windows", exe, false)
	name := "scrawl-v9.0.0-windows-amd64.exe"
	body := []byte("NEW")
	assets := serveRelease(t, map[string][]byte{
		name: body, name + ".sha256": []byte(sumOf(body) + "  " + name + "\n"),
		"scrawl-v9.0.0-windows-amd64-setup.exe": []byte("SETUP"),
	})
	if _, err := Install(context.Background(), Result{Latest: "v9.0.0", Newer: true, Assets: assets}, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(exe); string(b) != "NEW" {
		t.Errorf("scrawl.exe: %q", b)
	}
	if b, _ := os.ReadFile(exe + ".old"); string(b) != "OLD" {
		t.Errorf("старый exe переименовывается в .old: %q", b)
	}
	RemoveOld()
	if _, err := os.Stat(exe + ".old"); !os.IsNotExist(err) {
		t.Error("RemoveOld должен удалить .old")
	}
}

func TestInstallDebThroughPkexec(t *testing.T) {
	fakeSystem(t, "linux", "/usr/bin/scrawl", true)
	oldLook, oldRun := lookPath, runPrivileged
	t.Cleanup(func() { lookPath, runPrivileged = oldLook, oldRun })
	lookPath = func(string) (string, error) { return "/usr/bin/pkexec", nil }
	name := "scrawl_9.0.0_amd64.deb"
	deb := []byte("DEB")
	assets := serveRelease(t, map[string][]byte{name: deb, "SHA256SUMS": []byte(sumOf(deb) + "  " + name + "\n")})
	r := Result{Latest: "v9.0.0", Newer: true, Assets: assets}

	var args []string
	var seen []byte
	runPrivileged = func(_ context.Context, a ...string) ([]byte, error) {
		args = a
		seen, _ = os.ReadFile(a[len(a)-1])
		return nil, nil
	}
	if _, err := Install(context.Background(), r, func(string) {}); err != nil {
		t.Fatal(err)
	}
	if len(args) != 4 || args[0] != "/usr/bin/apt-get" || args[1] != "install" || args[2] != "-y" || filepath.Base(args[3]) != name {
		t.Errorf("команда: %q", args)
	}
	if string(seen) != "DEB" {
		t.Errorf("apt-get должен получить скачанный пакет: %q", seen)
	}
	if _, err := os.Stat(args[3]); !os.IsNotExist(err) {
		t.Error("скачанный пакет удаляется после установки")
	}

	// The password dialog was closed: pkexec exits with 126.
	runPrivileged = func(context.Context, ...string) ([]byte, error) {
		return nil, exec.Command("sh", "-c", "exit 126").Run()
	}
	if _, err := Install(context.Background(), r, func(string) {}); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("отмена пароля: %v", err)
	}
	runPrivileged = func(context.Context, ...string) ([]byte, error) {
		return []byte("Reading package lists...\nE: Broken packages\n"), fmt.Errorf("exit status 100")
	}
	if _, err := Install(context.Background(), r, func(string) {}); err == nil || !strings.Contains(err.Error(), "Broken packages") {
		t.Errorf("ошибка apt-get: %v", err)
	}
	lookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	if _, err := Install(context.Background(), r, func(string) {}); err == nil || !strings.Contains(err.Error(), "pkexec") {
		t.Errorf("без pkexec: %v", err)
	}
}

func TestDownloadOnlyFromReleases(t *testing.T) {
	if _, err := get(context.Background(), "https://example.com/scrawl.deb"); err == nil {
		t.Error("скачивать можно только из релизов проекта")
	}
}
