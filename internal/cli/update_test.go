package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nedanwr/vario/internal/selfupdate"
)

// updateEnv is a fake release server, an installed "vario" (a shell script
// printing its version) and a background service that runs it.
type updateEnv struct {
	exe   string
	svc   *fakeService
	files map[string][]byte // "<tag>/<file>"
	tags  []string
}

func setupUpdate(t *testing.T, installed string) *updateEnv {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake vario executables are shell scripts")
	}
	_, cfgPath := initFixture(t)
	e := &updateEnv{files: map[string][]byte{}}

	dir := t.TempDir()
	e.exe = filepath.Join(dir, "vario")
	if err := os.WriteFile(e.exe, script(installed), 0o755); err != nil {
		t.Fatal(err)
	}
	prevExe, prevVer, prevSrc := executable, currentVersion, updateSource
	executable = func() (string, error) { return e.exe, nil }
	currentVersion = func() string { return installed }

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/repos/nedanwr/vario/releases" {
			var parts []string
			for _, tag := range e.tags {
				parts = append(parts, fmt.Sprintf(`{"tag_name":%q}`, tag))
			}
			fmt.Fprintf(w, "[%s]", strings.Join(parts, ","))
			return
		}
		if rest, ok := strings.CutPrefix(r.URL.Path, "/gh/nedanwr/vario/releases/download/"); ok {
			if b, ok := e.files[rest]; ok {
				w.Write(b)
				return
			}
		}
		http.NotFound(w, r)
	}))
	updateSource = func() *selfupdate.Source {
		return &selfupdate.Source{Client: srv.Client(), GitHubURL: srv.URL + "/gh", APIURL: srv.URL + "/api", Repo: selfupdate.Repo}
	}
	t.Cleanup(func() {
		srv.Close()
		executable, currentVersion, updateSource = prevExe, prevVer, prevSrc
	})

	e.svc = &fakeService{installed: true, running: true, pid: 42, program: e.exe, args: []string{"run", "--config", cfgPath}}
	useFakeService(t, e.svc)
	return e
}

// script is a fake vario that reports version.
func script(version string) []byte {
	return []byte("#!/bin/sh\necho " + version + "\n")
}

// publish adds a release whose binary for this platform reports reports.
func (e *updateEnv) publish(tag, reports string) {
	archive, dir := selfupdate.Asset(tag, runtime.GOOS, runtime.GOARCH)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	bin := script(reports)
	tw.WriteHeader(&tar.Header{Name: dir + "/vario", Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(bin))})
	tw.Write(bin)
	tw.Close()
	zw.Close()
	sum := sha256.Sum256(buf.Bytes())
	e.files[tag+"/"+archive] = buf.Bytes()
	e.files[tag+"/checksums.txt"] = []byte(hex.EncodeToString(sum[:]) + "  " + archive + "\n")
	e.tags = append(e.tags, tag)
}

func (e *updateEnv) installed(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(e.exe)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUpdate(t *testing.T) {
	e := setupUpdate(t, "v0.1.0-beta.4")
	e.publish("v0.1.0-beta.4", "v0.1.0-beta.4")
	e.publish("v0.1.0-beta.5", "v0.1.0-beta.5")
	e.publish("v0.2.0-alpha.1", "v0.2.0-alpha.1") // not on the beta channel

	r := vario(t, "", "update", "--check")
	if r.code != 0 || !strings.Contains(r.stdout, "v0.1.0-beta.5 is available") {
		t.Fatalf("check: %+v", r)
	}
	if e.installed(t) != string(script("v0.1.0-beta.4")) || e.svc.restarts != 0 {
		t.Fatal("--check must not change anything")
	}

	r = vario(t, "", "update")
	if r.code != 0 || !strings.Contains(r.stdout, "Updated Vario v0.1.0-beta.4 -> v0.1.0-beta.5") || !strings.Contains(r.stdout, "Restarted the background service") {
		t.Fatalf("update: %+v", r)
	}
	if e.installed(t) != string(script("v0.1.0-beta.5")) {
		t.Fatalf("installed: %q", e.installed(t))
	}
	if e.svc.restarts != 1 {
		t.Fatalf("restarts: %d", e.svc.restarts)
	}
	if fi, _ := os.Stat(e.exe); fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(e.exe), ".vario.update.*")); len(left) != 0 {
		t.Fatalf("staged files left behind: %v", left)
	}

	currentVersion = func() string { return "v0.1.0-beta.5" }
	if r := vario(t, "", "update"); r.code != 0 || !strings.Contains(r.stdout, "is up to date") || e.svc.restarts != 1 {
		t.Fatalf("up to date: %+v (restarts %d)", r, e.svc.restarts)
	}
	if r := vario(t, "", "update", "--version", "v0.1.0-beta.4"); r.code != ExitUsage || !strings.Contains(r.stderr, "Downgrades are not supported") {
		t.Fatalf("downgrade: %+v", r)
	}
}

func TestUpdateRefusals(t *testing.T) {
	e := setupUpdate(t, "v0.1.0-beta.4")
	e.publish("v0.1.0-beta.5", "v0.1.0-beta.5")
	unchanged := func(name string) {
		t.Helper()
		if e.installed(t) != string(script("v0.1.0-beta.4")) || e.svc.restarts != 0 {
			t.Fatalf("%s: the installation was changed", name)
		}
	}

	// A corrupted download.
	archive, _ := selfupdate.Asset("v0.1.0-beta.5", runtime.GOOS, runtime.GOARCH)
	good := e.files["v0.1.0-beta.5/"+archive]
	e.files["v0.1.0-beta.5/"+archive] = append(append([]byte(nil), good...), 0)
	if r := vario(t, "", "update"); r.code == 0 || !strings.Contains(r.stderr, "checksum mismatch") || !strings.Contains(r.stderr, "nothing was changed") {
		t.Fatalf("corrupted: %+v", r)
	}
	unchanged("corrupted")
	e.files["v0.1.0-beta.5/"+archive] = good

	// A binary that does not report the expected version.
	e.publish("v0.1.0-beta.6", "v0.1.0-beta.1")
	if r := vario(t, "", "update", "--version", "v0.1.0-beta.6"); r.code == 0 || !strings.Contains(r.stderr, "does not run on this system") {
		t.Fatalf("wrong version: %+v", r)
	}
	unchanged("wrong version")

	// Development builds and symbolic links.
	currentVersion = func() string { return "dev" }
	if r := vario(t, "", "update"); r.code != ExitUsage || !strings.Contains(r.stderr, "not installed from a release") {
		t.Fatalf("dev build: %+v", r)
	}
	currentVersion = func() string { return "v0.1.0-beta.4" }
	link := filepath.Join(t.TempDir(), "vario")
	if err := os.Symlink(e.exe, link); err != nil {
		t.Fatal(err)
	}
	executable = func() (string, error) { return link, nil }
	if r := vario(t, "", "update"); r.code != ExitUsage || !strings.Contains(r.stderr, "symbolic link") {
		t.Fatalf("symlink: %+v", r)
	}
	unchanged("symlink")

	if r := vario(t, "", "update", "--channel", "nightly"); r.code != ExitUsage {
		t.Fatalf("unknown channel: %+v", r)
	}
}

func TestUpdateLeavesOtherServiceAlone(t *testing.T) {
	e := setupUpdate(t, "v0.1.0-beta.4")
	e.publish("v0.1.0-beta.5", "v0.1.0-beta.5")
	e.svc.program = "/opt/other/vario"
	r := vario(t, "", "update")
	if r.code != 0 || !strings.Contains(r.stdout, "runs /opt/other/vario") || e.svc.restarts != 0 {
		t.Fatalf("other service: %+v (restarts %d)", r, e.svc.restarts)
	}

	// --no-restart, and a stable installation follows the stable channel.
	e2 := setupUpdate(t, "v0.1.0")
	e2.publish("v0.2.0-beta.1", "v0.2.0-beta.1")
	if r := vario(t, "", "update"); r.code == 0 || !strings.Contains(r.stderr, "no stable release") {
		t.Fatalf("stable channel: %+v", r)
	}
	e2.publish("v0.1.1", "v0.1.1")
	if r := vario(t, "", "update", "--no-restart"); r.code != 0 || e2.svc.restarts != 0 || e2.installed(t) != string(script("v0.1.1")) {
		t.Fatalf("no-restart: %+v (restarts %d)", r, e2.svc.restarts)
	}
}
