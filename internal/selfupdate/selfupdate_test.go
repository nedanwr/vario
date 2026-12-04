package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

var ctx = context.Background()

func TestCompare(t *testing.T) {
	ordered := []string{
		"v0.1.0-alpha.1", "v0.1.0-beta.1", "v0.1.0-beta.2", "v0.1.0-beta.10", "v0.1.0-beta.10.1",
		"v0.1.0-rc.1", "v0.1.0", "v0.1.1", "v0.2.0", "v0.10.0", "v1.0.0-beta.1", "v1.0.0", "v10.0.0",
	}
	for i := range ordered {
		for j := range ordered {
			want := 0
			if i < j {
				want = -1
			} else if i > j {
				want = 1
			}
			if got := Compare(ordered[i], ordered[j]); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
}

func TestTagsAndChannels(t *testing.T) {
	for tag, ok := range map[string]bool{
		"v0.1.0": true, "v0.1.0-beta.4": true, "v1.2.3-rc.1": true,
		"0.1.0": false, "v0.1": false, "v01.0.0": false, "v0.1.0+build": false, "v0.1.0-": false, "latest": false,
	} {
		if IsReleaseTag(tag) != ok {
			t.Errorf("IsReleaseTag(%q) != %t", tag, ok)
		}
	}
	for _, tc := range []struct {
		tag          string
		beta, stable bool
	}{
		{"v0.1.0", true, true},
		{"v0.1.0-beta.4", true, false},
		{"v0.1.0-beta", true, false},
		{"v0.1.0-rc.1", true, false},
		{"v0.1.0-alpha.1", false, false},
		{"v0.1.0-betamax", false, false},
	} {
		if InChannel(ChannelBeta, tc.tag) != tc.beta || InChannel(ChannelStable, tc.tag) != tc.stable {
			t.Errorf("%s: beta %t stable %t", tc.tag, InChannel(ChannelBeta, tc.tag), InChannel(ChannelStable, tc.tag))
		}
	}
}

// fakeReleases serves a GitHub REST API (/api) and release downloads (/gh)
// for the repository nedanwr/vario.
type fakeReleases struct {
	tags  []string          // listed releases
	draft map[string]bool   // listed as drafts
	files map[string][]byte // "<tag>/<file>" -> contents
}

func newFake(t *testing.T) (*fakeReleases, *Source) {
	t.Helper()
	f := &fakeReleases{draft: map[string]bool{}, files: map[string][]byte{}}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.CheckRedirect = checkRedirect
	return f, &Source{Client: client, GitHubURL: srv.URL + "/gh", APIURL: srv.URL + "/api", Repo: Repo, UserAgent: "vario/test"}
}

func (f *fakeReleases) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("User-Agent") != "vario/test" {
		http.Error(w, "no user agent", http.StatusBadRequest)
		return
	}
	if r.URL.Path == "/api/repos/nedanwr/vario/releases" {
		var b strings.Builder
		b.WriteString("[")
		for i, tag := range f.tags {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"tag_name":%q,"draft":%t,"prerelease":%t,"body":"see \"tag_name\": \"v9.9.9\""}`, tag, f.draft[tag], strings.Contains(tag, "-"))
		}
		b.WriteString("]")
		w.Write([]byte(b.String()))
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/gh/nedanwr/vario/releases/download/"); ok {
		if data, ok := f.files[rest]; ok {
			w.Write(data)
			return
		}
	}
	http.NotFound(w, r)
}

// release adds a release whose archive for goos/goarch contains bin.
func (f *fakeReleases) release(tag, goos, goarch string, bin []byte) {
	archive, dir := Asset(tag, goos, goarch)
	var data []byte
	if goos == "windows" {
		data = zipOf(dir+"/vario.exe", bin)
	} else {
		data = tarGzOf(dir+"/vario", bin)
	}
	f.files[tag+"/"+archive] = data
	sum := sha256.Sum256(data)
	f.files[tag+"/checksums.txt"] = append(f.files[tag+"/checksums.txt"],
		fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), archive)...)
	f.tags = append(f.tags, tag)
}

func tarGzOf(name string, data []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	dir, _, _ := strings.Cut(name, "/")
	tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: dir + "/LICENSE", Typeflag: tar.TypeReg, Mode: 0o644, Size: 3})
	tw.Write([]byte("MIT"))
	tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(data))})
	tw.Write(data)
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func zipOf(name string, data []byte) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create(name)
	w.Write(data)
	zw.Close()
	return buf.Bytes()
}

func TestLatest(t *testing.T) {
	f, src := newFake(t)
	f.tags = []string{"v0.1.0-beta.9", "v0.1.0-beta.10", "v0.0.9", "v0.2.0-alpha.1", "nightly", "v0.1.0-rc.1", "v0.3.0-beta.1"}
	f.draft["v0.3.0-beta.1"] = true
	if got, err := src.Latest(ctx, ChannelBeta); err != nil || got != "v0.1.0-rc.1" {
		t.Fatalf("beta: %q %v", got, err)
	}
	if got, err := src.Latest(ctx, ChannelStable); err != nil || got != "v0.0.9" {
		t.Fatalf("stable: %q %v", got, err)
	}
	f.tags = []string{"v0.1.0-beta.1"}
	if _, err := src.Latest(ctx, ChannelStable); err == nil || !strings.Contains(err.Error(), "no stable release") {
		t.Fatalf("no stable release: %v", err)
	}
}

func TestDownload(t *testing.T) {
	for _, goos := range []string{"darwin", "linux", "windows"} {
		t.Run(goos, func(t *testing.T) {
			f, src := newFake(t)
			f.release("v0.1.0-beta.5", goos, "arm64", []byte("new binary"))
			dest := filepath.Join(t.TempDir(), "vario")
			if err := src.Download(ctx, "v0.1.0-beta.5", goos, "arm64", dest); err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(dest); string(b) != "new binary" {
				t.Fatalf("installed %q", b)
			}
			if fi, _ := os.Stat(dest); runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
				t.Fatalf("not executable: %v", fi.Mode())
			}
		})
	}
}

func TestDownloadRefusesBadArchives(t *testing.T) {
	f, src := newFake(t)
	f.release("v0.1.0-beta.5", "linux", "amd64", []byte("new binary"))
	archive, _ := Asset("v0.1.0-beta.5", "linux", "amd64")
	good := f.files["v0.1.0-beta.5/"+archive]
	dest := filepath.Join(t.TempDir(), "vario")
	expect := func(name, want string) {
		t.Helper()
		err := src.Download(ctx, "v0.1.0-beta.5", "linux", "amd64", dest)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want %q", name, err, want)
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("%s: something was written", name)
		}
	}

	f.files["v0.1.0-beta.5/"+archive] = append(append([]byte(nil), good...), 0)
	expect("corrupted archive", "checksum mismatch")

	f.files["v0.1.0-beta.5/"+archive] = good
	sums := f.files["v0.1.0-beta.5/checksums.txt"]
	f.files["v0.1.0-beta.5/checksums.txt"] = []byte("deadbeef  " + archive + "\n")
	expect("malformed checksum", "no valid entry")
	f.files["v0.1.0-beta.5/checksums.txt"] = sums

	delete(f.files, "v0.1.0-beta.5/"+archive)
	expect("missing archive", "HTTP 404")
	if err := src.Download(ctx, "v0.1.0-beta.6", "linux", "amd64", dest); err == nil || !strings.Contains(err.Error(), "checksums.txt") {
		t.Fatalf("missing release: %v", err)
	}

	// An archive with the right checksum but without the executable.
	data := tarGzOf("other/vario", []byte("x"))
	sum := sha256.Sum256(data)
	f.files["v0.1.0-beta.5/"+archive] = data
	f.files["v0.1.0-beta.5/checksums.txt"] = []byte(hex.EncodeToString(sum[:]) + " *" + archive + "\n")
	expect("archive without vario", "does not contain")
}

func TestCheckRedirect(t *testing.T) {
	req := func(u string) *http.Request {
		p, _ := url.Parse(u)
		return &http.Request{URL: p}
	}
	if err := checkRedirect(req("https://objects.example/x"), []*http.Request{req("https://github.com/a")}); err != nil {
		t.Fatalf("https -> https: %v", err)
	}
	if err := checkRedirect(req("http://objects.example/x"), []*http.Request{req("https://github.com/a")}); err == nil {
		t.Fatal("https -> http must be refused")
	}
	via := make([]*http.Request, 5)
	for i := range via {
		via[i] = req("https://github.com/a")
	}
	if err := checkRedirect(req("https://github.com/b"), via); err == nil {
		t.Fatal("more than 5 redirects must be refused")
	}
}

func TestReplace(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "vario")
	os.WriteFile(target, []byte("old"), 0o755)
	staged := StagePath(target)
	if filepath.Dir(staged) != dir {
		t.Fatalf("staged outside the target's directory: %s", staged)
	}
	os.WriteFile(staged, []byte("new"), 0o755)
	if err := Replace(staged, target); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(target); string(b) != "new" {
		t.Fatalf("target holds %q", b)
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatal("staged file left behind")
	}
	if got := StagePath(filepath.Join(dir, "vario.exe")); !strings.HasSuffix(got, ".exe") {
		t.Fatalf("a staged Windows executable must keep .exe: %s", got)
	}
}
