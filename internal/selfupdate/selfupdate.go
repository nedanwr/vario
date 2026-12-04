// Package selfupdate finds, downloads, verifies and installs Vario releases
// for `vario update`. It follows the same rules as the installers
// (scripts/install.sh and scripts/install.ps1): releases come from GitHub
// Releases, a channel's newest release is the highest published tag on it,
// and an archive is used only if its SHA-256 matches the release's
// checksums.txt.
package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// The download source. The installers name the same repository
// (GITHUB_REPO, $GitHubRepo); moving releases to another host means changing
// all three (see docs/distribution.md).
const (
	Repo         = "nedanwr/vario"
	GitHubURL    = "https://github.com"
	GitHubAPIURL = "https://api.github.com"
)

// Channels a release can be found on (see InChannel).
const (
	ChannelBeta   = "beta"
	ChannelStable = "stable"
)

// Size limits for downloads.
const (
	maxListBytes      = 8 << 20
	maxChecksumsBytes = 1 << 20
	maxArchiveBytes   = 256 << 20
	maxBinaryBytes    = 256 << 20
)

// Source is where releases are downloaded from.
type Source struct {
	Client    *http.Client
	GitHubURL string // e.g. https://github.com
	APIURL    string // e.g. https://api.github.com
	Repo      string // owner/name
	UserAgent string
}

// DefaultSource returns the GitHub Releases of Vario's repository.
func DefaultSource(userAgent string) *Source {
	return &Source{
		Client:    &http.Client{CheckRedirect: checkRedirect},
		GitHubURL: GitHubURL,
		APIURL:    GitHubAPIURL,
		Repo:      Repo,
		UserAgent: userAgent,
	}
}

// checkRedirect follows at most 5 redirects and never from https to another
// scheme (GitHub's release downloads redirect to its storage host).
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect to %s", req.URL.Redacted())
	}
	return nil
}

var tagRe = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

// IsReleaseTag reports whether s is a release tag: vMAJOR.MINOR.PATCH with an
// optional prerelease and no build metadata.
func IsReleaseTag(s string) bool { return tagRe.MatchString(s) }

// Compare returns -1, 0 or 1 by SemVer 2.0 precedence. Both must be release tags.
func Compare(a, b string) int {
	a, b = strings.TrimPrefix(a, "v"), strings.TrimPrefix(b, "v")
	acore, apre, _ := strings.Cut(a, "-")
	bcore, bpre, _ := strings.Cut(b, "-")
	ac, bc := strings.Split(acore, "."), strings.Split(bcore, ".")
	for i := range 3 {
		if c := cmpNum(ac[i], bc[i]); c != 0 {
			return c
		}
	}
	switch {
	case apre == "" && bpre == "":
		return 0
	case apre == "":
		return 1
	case bpre == "":
		return -1
	}
	ai, bi := strings.Split(apre, "."), strings.Split(bpre, ".")
	for i := 0; i < len(ai) && i < len(bi); i++ {
		if c := cmpIdent(ai[i], bi[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(ai), len(bi))
}

func isNum(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// cmpNum compares digit strings of any length without overflow.
func cmpNum(x, y string) int {
	if len(x) != len(y) {
		return cmpInt(len(x), len(y))
	}
	return strings.Compare(x, y)
}

func cmpIdent(x, y string) int {
	xn, yn := isNum(x), isNum(y)
	switch {
	case xn && yn:
		return cmpNum(x, y)
	case xn:
		return -1
	case yn:
		return 1
	}
	return strings.Compare(x, y)
}

func cmpInt(x, y int) int {
	switch {
	case x < y:
		return -1
	case x > y:
		return 1
	}
	return 0
}

// IsPrerelease reports whether tag has a prerelease part.
func IsPrerelease(tag string) bool { return strings.Contains(tag, "-") }

// InChannel reports whether tag is on channel: stable releases are on both
// channels; beta and rc prereleases only on beta; other prereleases (alpha,
// ...) on neither. The installers follow the same rule.
func InChannel(channel, tag string) bool {
	_, pre, ok := strings.Cut(tag, "-")
	if !ok {
		return true
	}
	if channel != ChannelBeta {
		return false
	}
	id, _, _ := strings.Cut(pre, ".")
	return id == "beta" || id == "rc"
}

// Latest returns the newest published release on channel. Anonymous requests
// list only published releases, and the release workflow publishes a release
// only once all of its assets are uploaded.
func (s *Source) Latest(ctx context.Context, channel string) (string, error) {
	url := fmt.Sprintf("%s/repos/%s/releases?per_page=100", strings.TrimSuffix(s.APIURL, "/"), s.Repo)
	body, err := s.get(ctx, url, "application/vnd.github+json", maxListBytes, 30*time.Second)
	if err != nil {
		return "", fmt.Errorf("list Vario releases: %w (GitHub allows 60 anonymous API requests an hour per address; try again later, or pass --version)", err)
	}
	var releases []struct {
		TagName    string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", fmt.Errorf("list Vario releases: unexpected response from %s: %w", url, err)
	}
	newest := ""
	for _, r := range releases {
		if r.Draft || !IsReleaseTag(r.TagName) || !InChannel(channel, r.TagName) {
			continue
		}
		if newest == "" || Compare(r.TagName, newest) > 0 {
			newest = r.TagName
		}
	}
	if newest == "" {
		return "", fmt.Errorf("no %s release of Vario is published yet", channel)
	}
	return newest, nil
}

// Asset returns the archive name and the directory inside it for a release
// built for goos/goarch, as made by scripts/dist.sh.
func Asset(version, goos, goarch string) (archive, dir string) {
	dir = fmt.Sprintf("vario_%s_%s_%s", strings.TrimPrefix(version, "v"), goos, goarch)
	if goos == "windows" {
		return dir + ".zip", dir
	}
	return dir + ".tar.gz", dir
}

// Download fetches the release archive for goos/goarch, verifies it against
// the release's checksums.txt and writes the executable it contains to dest
// (mode 0755). Nothing is written to dest unless the checksum matches.
func (s *Source) Download(ctx context.Context, version, goos, goarch, dest string) error {
	if !IsReleaseTag(version) {
		return fmt.Errorf("invalid version %q", version)
	}
	archive, dir := Asset(version, goos, goarch)
	base := fmt.Sprintf("%s/%s/releases/download/%s/", strings.TrimSuffix(s.GitHubURL, "/"), s.Repo, version)

	sums, err := s.get(ctx, base+"checksums.txt", "*/*", maxChecksumsBytes, 2*time.Minute)
	if err != nil {
		return fmt.Errorf("download checksums.txt of %s: %w", version, err)
	}
	want, err := checksumFor(sums, archive)
	if err != nil {
		return err
	}
	data, err := s.get(ctx, base+archive, "*/*", maxArchiveBytes, 15*time.Minute)
	if err != nil {
		return fmt.Errorf("download %s: %w", archive, err)
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("checksum mismatch for %s (expected %s, got %s); the download is incomplete or corrupted", archive, want, got)
	}
	name := dir + "/vario"
	if goos == "windows" {
		name += ".exe"
	}
	var bin []byte
	if goos == "windows" {
		bin, err = extractZip(data, name)
	} else {
		bin, err = extractTarGz(data, name)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	return os.WriteFile(dest, bin, 0o755)
}

// checksumFor returns the SHA-256 listed for file in a checksums.txt
// (sha256sum format, optionally binary-mode "*name").
func checksumFor(sums []byte, file string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 2 || (f[1] != file && f[1] != "*"+file) {
			continue
		}
		h := strings.ToLower(f[0])
		if b, err := hex.DecodeString(h); err != nil || len(b) != sha256.Size {
			break
		}
		return h, nil
	}
	return "", fmt.Errorf("checksums.txt has no valid entry for %s; refusing to install", file)
}

func extractTarGz(data []byte, name string) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("the archive does not contain %s", name)
		}
		if err != nil {
			return nil, err
		}
		if h.Name != name && h.Name != "./"+name {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s in the archive is not a regular file", name)
		}
		return readLimited(tr, maxBinaryBytes)
	}
}

func extractZip(data []byte, name string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	for _, f := range zr.File {
		if f.Name != name {
			continue
		}
		if !f.Mode().IsRegular() {
			return nil, fmt.Errorf("%s in the archive is not a regular file", name)
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return readLimited(rc, maxBinaryBytes)
	}
	return nil, fmt.Errorf("the archive does not contain %s", name)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("larger than %d MiB", limit>>20)
	}
	return b, nil
}

// get fetches url, accepting only 200 responses of at most limit bytes.
func (s *Source) get(ctx context.Context, url, accept string, limit int64, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	if s.UserAgent != "" {
		req.Header.Set("User-Agent", s.UserAgent)
	}
	client := s.Client
	if client == nil {
		client = &http.Client{CheckRedirect: checkRedirect}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	b, err := readLimited(resp.Body, limit)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", url, err)
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("%s: empty response", url)
	}
	return b, nil
}

// StagePath returns a path next to target for staging its replacement, so
// that Replace can rename it into place atomically.
func StagePath(target string) string {
	base := filepath.Base(target)
	ext := filepath.Ext(base) // keeps .exe, which Windows needs to run it
	name := fmt.Sprintf(".%s.update.%d%s", strings.TrimSuffix(base, ext), os.Getpid(), ext)
	return filepath.Join(filepath.Dir(target), name)
}

// OldPath is where Replace moves the running executable on Windows, which
// cannot delete or overwrite a running executable but can rename it.
func OldPath(target string) string { return target + ".old" }

// RemoveOld deletes an executable left behind by an earlier update on
// Windows. It fails silently while that executable is still running.
func RemoveOld(target string) { _ = os.Remove(OldPath(target)) }
