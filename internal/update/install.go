package update

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jexme/scrawl/internal/i18n"
)

// Method is how this copy of the program can replace itself with a release.
type Method int

const (
	// MethodNone: the way of installing is not recognised (or is managed by another tool,
	// like Scoop): only a hint is shown.
	MethodNone Method = iota
	// MethodDeb: installed from the .deb into /usr/bin. The release .deb is installed with
	// apt-get through pkexec: the system asks for the administrator password once.
	MethodDeb
	// MethodReplace: a standalone binary in a folder the user can write to (the release
	// archive in ~/.local/bin, the Windows installer or zip). The file is replaced in place.
	MethodReplace
)

// Hooks replaced in tests.
var (
	executable   = os.Executable
	targetOS     = runtime.GOOS
	targetArch   = runtime.GOARCH
	debInstalled = func() bool {
		out, err := exec.Command("dpkg-query", "-W", "-f=${Status}", "scrawl").Output()
		return err == nil && strings.Contains(string(out), "install ok installed")
	}
	lookPath = exec.LookPath
	// runPrivileged runs a command as root through pkexec, which shows the system password
	// dialog.
	runPrivileged = func(ctx context.Context, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "pkexec", args...).CombinedOutput()
	}
	// downloadPrefix: files are downloaded only from the project's releases.
	downloadPrefix = "https://github.com/" + Repo + "/releases/download/"
)

// maxDownload limits a downloaded file: the releases are ≈10 MB.
const maxDownload = 256 << 20

// self returns the path of the running binary with symbolic links resolved: the file to
// replace is the one the link points to.
func self() (string, error) {
	exe, err := executable()
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	return exe, nil
}

// detect decides how the copy at exe can be updated.
func detect(exe string) Method {
	slash := strings.ToLower(strings.ReplaceAll(exe, `\`, "/"))
	switch targetOS {
	case "linux":
		if exe == "/usr/bin/scrawl" {
			if debInstalled() {
				return MethodDeb
			}
			return MethodNone
		}
	case "windows":
		if strings.Contains(slash, "/scoop/") {
			return MethodNone // Scoop keeps its own versions: scoop update scrawl
		}
	default:
		return MethodNone
	}
	if writable(filepath.Dir(exe)) {
		return MethodReplace
	}
	return MethodNone
}

// writable reports that a file can be created in dir.
func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".scrawl-write-test-*")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

// assetFor picks the release file that method installs on this system.
func assetFor(m Method, assets []Asset) (Asset, bool) {
	match := func(name string) bool { return false }
	switch {
	case m == MethodDeb:
		match = func(n string) bool {
			return strings.HasPrefix(n, "scrawl_") && strings.HasSuffix(n, "_"+targetArch+".deb")
		}
	case m == MethodReplace && targetOS == "linux":
		match = func(n string) bool { return strings.HasSuffix(n, "-linux-"+targetArch+".tar.gz") }
	case m == MethodReplace && targetOS == "windows":
		// The bare exe, not the installer (…-amd64-setup.exe) or the zip.
		match = func(n string) bool { return strings.HasSuffix(n, "-windows-"+targetArch+".exe") }
	}
	for _, a := range assets {
		// The name becomes a file name: nothing that could point elsewhere.
		if match(a.Name) && a.Name == path.Base(a.Name) && !strings.ContainsAny(a.Name, `\/`) {
			return a, true
		}
	}
	return Asset{}, false
}

// CanInstall reports that r is a newer version this copy can install by itself.
func CanInstall(r Result) bool {
	if !r.Newer {
		return false
	}
	exe, err := self()
	if err != nil {
		return false
	}
	m := detect(exe)
	if m == MethodNone {
		return false
	}
	_, ok := assetFor(m, r.Assets)
	return ok
}

// Install downloads the release r, checks its SHA-256 against the checksums published with
// it and installs it in place of the running copy. progress receives lines for the window.
// The running processes keep the old version: the tray icon notices the new file and
// restarts by itself (see cmd/scrawl), a screenshot already starts the new one.
func Install(ctx context.Context, r Result, progress func(string)) (string, error) {
	exe, err := self()
	if err != nil {
		return "", err
	}
	m := detect(exe)
	a, ok := assetFor(m, r.Assets)
	if !r.Newer || m == MethodNone || !ok {
		return "", errors.New(i18n.T("This copy cannot be updated from the program; see the releases page"))
	}
	sum, err := checksum(ctx, r.Assets, a.Name)
	if err != nil {
		return "", err
	}
	switch {
	case m == MethodDeb:
		err = installDeb(ctx, a, sum, progress)
	case targetOS == "windows":
		err = replaceWindows(ctx, exe, a, sum, progress)
	default:
		err = replaceFromArchive(ctx, exe, a, sum, progress)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(i18n.T("Version %s is installed. The tray icon restarts by itself; reopen this window to see the new version."), r.Latest), nil
}

// installDeb downloads the .deb into a private temporary folder and installs it with apt-get
// (which also pulls in new dependencies) as root.
func installDeb(ctx context.Context, a Asset, sum string, progress func(string)) error {
	if _, err := lookPath("pkexec"); err != nil {
		return errors.New(i18n.T("pkexec is not installed, so the program cannot ask for the administrator password. To update: sudo apt update && sudo apt install --only-upgrade scrawl"))
	}
	dir, err := os.MkdirTemp("", "scrawl-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, a.Name)
	if err := downloadTo(ctx, a, sum, file, progress); err != nil {
		return err
	}
	progress(i18n.T("Installing; the system asks for the administrator password…"))
	out, err := runPrivileged(ctx, "/usr/bin/apt-get", "install", "-y", file)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && (ee.ExitCode() == 126 || ee.ExitCode() == 127) {
			// pkexec: the dialog was dismissed or the password was not accepted.
			return errors.New(i18n.T("Installation cancelled: the administrator password was not entered"))
		}
		return fmt.Errorf(i18n.T("apt-get could not install the package: %s"), lastLine(out, err))
	}
	return nil
}

// replaceFromArchive takes the binary out of the release archive and puts it in place of exe.
// On Linux a running binary can be replaced by a rename: the running processes keep the
// old file.
func replaceFromArchive(ctx context.Context, exe string, a Asset, sum string, progress func(string)) error {
	dir, err := os.MkdirTemp("", "scrawl-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	archive := filepath.Join(dir, a.Name)
	if err := downloadTo(ctx, a, sum, archive, progress); err != nil {
		return err
	}
	progress(i18n.T("Installing…"))
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf(i18n.T("the archive is damaged: %v"), err)
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return errors.New(i18n.T("the archive has no scrawl binary"))
		}
		if err != nil {
			return fmt.Errorf(i18n.T("the archive is damaged: %v"), err)
		}
		// The binary is at <top folder>/scrawl.
		if h.Typeflag != tar.TypeReg || path.Base(h.Name) != "scrawl" || strings.Count(strings.Trim(h.Name, "/"), "/") != 1 {
			continue
		}
		tmp, err := os.CreateTemp(filepath.Dir(exe), ".scrawl-new-*")
		if err != nil {
			return err
		}
		_, err = io.Copy(tmp, io.LimitReader(tr, maxDownload))
		if cerr := tmp.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			err = os.Chmod(tmp.Name(), 0o755)
		}
		if err == nil {
			err = os.Rename(tmp.Name(), exe)
		}
		if err != nil {
			os.Remove(tmp.Name())
		}
		return err
	}
}

// replaceWindows downloads the new scrawl.exe next to the running one and swaps them. Windows
// does not let a running exe be overwritten or deleted, but lets it be renamed: the old one
// becomes scrawl.exe.old and is deleted at a later start (RemoveOld).
func replaceWindows(ctx context.Context, exe string, a Asset, sum string, progress func(string)) error {
	tmp, err := os.CreateTemp(filepath.Dir(exe), "scrawl-new-*.exe")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name()) // a no-op after a successful rename
	if err := downloadTo(ctx, a, sum, tmp.Name(), progress); err != nil {
		return err
	}
	progress(i18n.T("Installing…"))
	old := exe + ".old"
	os.Remove(old) // left by the previous update; fails harmlessly if still in use
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	return nil
}

// RemoveOld deletes scrawl.exe.old left by an update on Windows, once no process runs it.
func RemoveOld() {
	if targetOS != "windows" {
		return
	}
	if exe, err := self(); err == nil {
		os.Remove(exe + ".old")
	}
}

// checksum finds the SHA-256 of the file name among the checksums published with the
// release: "<name>.sha256" (Windows files) or the SHA256SUMS files (Linux).
func checksum(ctx context.Context, assets []Asset, name string) (string, error) {
	var sources []Asset
	for _, a := range assets {
		if a.Name == name+".sha256" {
			sources = append([]Asset{a}, sources...)
		} else if strings.HasPrefix(a.Name, "SHA256SUMS") {
			sources = append(sources, a)
		}
	}
	for _, a := range sources {
		data, err := fetchSmall(ctx, a.URL)
		if err != nil {
			return "", err
		}
		if sum, ok := findSum(string(data), name); ok {
			return sum, nil
		}
	}
	return "", fmt.Errorf(i18n.T("the release has no checksum for %s"), name)
}

// findSum reads lines "<sha256>  <name>" (sha256sum format; "*" before the name means
// binary mode).
func findSum(list, name string) (string, bool) {
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || strings.TrimPrefix(f[1], "*") != name {
			continue
		}
		if b, err := hex.DecodeString(f[0]); err == nil && len(b) == sha256.Size {
			return strings.ToLower(f[0]), true
		}
	}
	return "", false
}

func get(ctx context.Context, url string) (*http.Response, error) {
	if !strings.HasPrefix(url, downloadPrefix) {
		return nil, fmt.Errorf(i18n.T("unexpected download address: %s"), url)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "scrawl")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf(i18n.T("cannot reach GitHub: %w"), err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf(i18n.T("GitHub replied with code %d"), resp.StatusCode)
	}
	return resp, nil
}

func fetchSmall(ctx context.Context, url string) ([]byte, error) {
	resp, err := get(ctx, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 64<<10))
}

// downloadTo saves the asset to file and checks its SHA-256; a file that does not match is
// deleted.
func downloadTo(ctx context.Context, a Asset, sum, file string, progress func(string)) (err error) {
	resp, err := get(ctx, a.URL)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	f, err := os.OpenFile(file, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			os.Remove(file)
		}
	}()
	total := resp.ContentLength
	if total <= 0 {
		total = a.Size
	}
	h := sha256.New()
	w := &progressWriter{total: total, report: func(pct int) {
		progress(fmt.Sprintf(i18n.T("Downloading %s: %d%%"), a.Name, pct))
	}, last: -1}
	n, err := io.Copy(io.MultiWriter(f, h, w), io.LimitReader(resp.Body, maxDownload+1))
	if err != nil {
		return fmt.Errorf(i18n.T("download failed: %v"), err)
	}
	if n > maxDownload {
		return errors.New(i18n.T("the downloaded file is too large"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf(i18n.T("the checksum of %s does not match: the file is damaged or was replaced"), a.Name)
	}
	return nil
}

type progressWriter struct {
	total, done int64
	last        int
	report      func(pct int)
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.done += int64(len(p))
	if w.total > 0 {
		pct := int(w.done * 100 / w.total)
		if pct > 100 {
			pct = 100
		}
		if pct != w.last {
			w.last = pct
			w.report(pct)
		}
	}
	return len(p), nil
}

// lastLine is the last non-empty line of a command's output, or the error itself.
func lastLine(out []byte, err error) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if l := strings.TrimSpace(lines[len(lines)-1]); l != "" {
		return l
	}
	return err.Error()
}
