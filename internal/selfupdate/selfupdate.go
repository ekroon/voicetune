package selfupdate

import (
	"archive/tar"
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
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// DefaultRepo is the GitHub repository used for release checks and upgrades.
const DefaultRepo = "ekroon/voicetune"

// BinaryIdentity records the executable path and content digest captured at process startup.
type BinaryIdentity struct {
	Path           string
	SHA256         string
	RunningVersion string
}

// BinaryStatus compares the running process binary against what is currently on disk.
type BinaryStatus struct {
	RunningVersion string `json:"running_version"`
	BinaryPath     string `json:"binary_path,omitempty"`
	BinaryVersion  string `json:"binary_version,omitempty"`
	BinaryChanged  bool   `json:"binary_changed"`
	RestartNeeded  bool   `json:"restart_needed"`
}

// ReleaseAsset describes one downloadable file attached to a GitHub Release.
type ReleaseAsset struct {
	Name               string `json:"name"`
	APIURL             string `json:"url"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// ReleaseInfo summarizes a GitHub Release.
type ReleaseInfo struct {
	TagName     string         `json:"tag_name"`
	HTMLURL     string         `json:"html_url"`
	PublishedAt string         `json:"published_at,omitempty"`
	Assets      []ReleaseAsset `json:"assets,omitempty"`
}

// UpgradeOptions controls downloading and replacing the installed binary.
type UpgradeOptions struct {
	Repo           string
	CurrentVersion string
	TargetPath     string
	TargetVersion  string // empty or "latest" for latest release
	Force          bool
	APIBaseURL     string       // defaults to https://api.github.com
	HTTPClient     *http.Client // optional override for tests
	Token          string       // optional GitHub token override
	GOOS           string       // defaults to runtime.GOOS
	GOARCH         string       // defaults to runtime.GOARCH
}

// UpgradeResult reports the outcome of an upgrade attempt.
type UpgradeResult struct {
	Repo            string `json:"repo"`
	TargetPath      string `json:"target_path"`
	PreviousVersion string `json:"previous_version"`
	LatestVersion   string `json:"latest_version"`
	Upgraded        bool   `json:"upgraded"`
	AlreadyUpToDate bool   `json:"already_up_to_date"`
	ReleaseURL      string `json:"release_url,omitempty"`
}

// RepoName returns VOICETUNE_REPO if set, otherwise DefaultRepo.
func RepoName() string {
	if v := strings.TrimSpace(os.Getenv("VOICETUNE_REPO")); v != "" {
		return v
	}
	return DefaultRepo
}

// CaptureBinaryIdentity records the current executable path and SHA-256 at startup.
func CaptureBinaryIdentity(runningVersion string) BinaryIdentity {
	exe, err := os.Executable()
	if err != nil {
		return BinaryIdentity{RunningVersion: runningVersion}
	}
	// On Linux, if the binary was replaced via atomic rename while running, /proc/self/exe
	// may include a " (deleted)" suffix; strip it to keep pointing at the installed path.
	exe = strings.TrimSuffix(exe, " (deleted)")
	if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
		exe = resolved
	}
	sum, _ := fileSHA256(exe)
	return BinaryIdentity{
		Path:           exe,
		SHA256:         sum,
		RunningVersion: runningVersion,
	}
}

// InspectBinary checks whether the executable on disk has changed since startup.
func InspectBinary(id BinaryIdentity) BinaryStatus {
	st := BinaryStatus{
		RunningVersion: id.RunningVersion,
		BinaryPath:     id.Path,
	}
	if id.Path == "" {
		return st
	}
	curSHA, err := fileSHA256(id.Path)
	if err != nil {
		return st
	}
	if id.SHA256 != "" && curSHA != id.SHA256 {
		st.BinaryChanged = true
		st.RestartNeeded = true
		if v := probeBinaryVersion(id.Path); v != "" {
			st.BinaryVersion = v
		}
	} else {
		st.BinaryVersion = id.RunningVersion
	}
	return st
}

// probeBinaryVersion executes `<path> --version` with a short timeout to read the disk binary's version.
func probeBinaryVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	line = strings.TrimPrefix(line, "voicetune ")
	return strings.TrimSpace(line)
}

// CompareVersions compares two semver-like strings (e.g. "v0.1.2" vs "v0.1.3").
// Returns -1 if a < b, 0 if equal, 1 if a > b.
func CompareVersions(a, b string) int {
	na := normalizeVersion(a)
	nb := normalizeVersion(b)
	if na == nb {
		return 0
	}
	// Treat dev/untagged builds as older than any release tag.
	if na == "" || na == "dev" {
		return -1
	}
	if nb == "" || nb == "dev" {
		return 1
	}
	pa, okA := parseSemverParts(na)
	pb, okB := parseSemverParts(nb)
	if !okA || !okB {
		if na < nb {
			return -1
		}
		return 1
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func normalizeVersion(v string) string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "voicetune ")
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "v")
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	return strings.TrimSpace(v)
}

func parseSemverParts(v string) ([3]int, bool) {
	var parts [3]int
	raw := strings.Split(v, ".")
	if len(raw) == 0 || len(raw) > 3 {
		return parts, false
	}
	for i, s := range raw {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return parts, false
		}
		parts[i] = n
	}
	return parts, true
}

// LatestRelease fetches the latest GitHub Release metadata for repo.
func LatestRelease(ctx context.Context, repo string) (ReleaseInfo, error) {
	return fetchRelease(ctx, UpgradeOptions{Repo: repo})
}

func fetchRelease(ctx context.Context, opts UpgradeOptions) (ReleaseInfo, error) {
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = RepoName()
	}
	base := strings.TrimRight(opts.APIBaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	endpoint := fmt.Sprintf("%s/repos/%s/releases/latest", base, repo)
	if v := strings.TrimSpace(opts.TargetVersion); v != "" && !strings.EqualFold(v, "latest") {
		endpoint = fmt.Sprintf("%s/repos/%s/releases/tags/%s", base, repo, v)
	}

	token := strings.TrimSpace(opts.Token)
	if token == "" {
		token = resolveGitHubToken(ctx)
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ReleaseInfo{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "voicetune-selfupdate")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := client.Do(req)
	if err != nil {
		return ReleaseInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return ReleaseInfo{}, fmt.Errorf("github release lookup failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var rel ReleaseInfo
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return ReleaseInfo{}, fmt.Errorf("decode release metadata: %w", err)
	}
	if rel.TagName == "" {
		return ReleaseInfo{}, errors.New("release metadata missing tag_name")
	}
	return rel, nil
}

// Upgrade downloads the latest (or requested) GitHub Release binary, verifies SHA-256,
// and atomically replaces TargetPath on disk.
func Upgrade(ctx context.Context, opts UpgradeOptions) (UpgradeResult, error) {
	if strings.TrimSpace(opts.Repo) == "" {
		opts.Repo = RepoName()
	}
	if strings.TrimSpace(opts.TargetPath) == "" {
		exe, err := os.Executable()
		if err != nil {
			return UpgradeResult{}, fmt.Errorf("resolve executable path: %w", err)
		}
		exe = strings.TrimSuffix(exe, " (deleted)")
		if resolved, err := filepath.EvalSymlinks(exe); err == nil && resolved != "" {
			exe = resolved
		}
		opts.TargetPath = exe
	}
	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}
	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}
	if opts.Token == "" {
		opts.Token = resolveGitHubToken(ctx)
	}

	rel, err := fetchRelease(ctx, opts)
	if err != nil {
		return UpgradeResult{}, err
	}

	res := UpgradeResult{
		Repo:            opts.Repo,
		TargetPath:      opts.TargetPath,
		PreviousVersion: opts.CurrentVersion,
		LatestVersion:   rel.TagName,
		ReleaseURL:      rel.HTMLURL,
	}

	if !opts.Force && opts.CurrentVersion != "" && CompareVersions(opts.CurrentVersion, rel.TagName) >= 0 {
		res.AlreadyUpToDate = true
		return res, nil
	}

	assetName := fmt.Sprintf("voicetune_%s_%s.tar.gz", opts.GOOS, opts.GOARCH)
	asset, ok := findAsset(rel.Assets, assetName)
	if !ok {
		return res, fmt.Errorf("release %s does not include asset %s", rel.TagName, assetName)
	}

	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	tmpDir, err := os.MkdirTemp("", "voicetune-upgrade-*")
	if err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	archivePath := filepath.Join(tmpDir, assetName)
	if err := downloadAsset(ctx, client, asset, opts.Token, archivePath); err != nil {
		return res, fmt.Errorf("download %s: %w", assetName, err)
	}

	if sumAsset, hasSum := findAsset(rel.Assets, "checksums.txt"); hasSum {
		sumPath := filepath.Join(tmpDir, "checksums.txt")
		if err := downloadAsset(ctx, client, sumAsset, opts.Token, sumPath); err != nil {
			return res, fmt.Errorf("download checksums.txt: %w", err)
		}
		if err := verifyChecksum(archivePath, assetName, sumPath); err != nil {
			return res, err
		}
	}

	binName := "voicetune"
	if opts.GOOS == "windows" {
		binName = "voicetune.exe"
	}
	extractedPath := filepath.Join(tmpDir, binName)
	if err := extractBinaryFromTarGz(archivePath, binName, extractedPath); err != nil {
		return res, fmt.Errorf("extract %s: %w", binName, err)
	}

	if err := atomicReplaceFile(extractedPath, opts.TargetPath); err != nil {
		return res, fmt.Errorf("replace %s: %w", opts.TargetPath, err)
	}

	res.Upgraded = true
	return res, nil
}

func findAsset(assets []ReleaseAsset, name string) (ReleaseAsset, bool) {
	for _, a := range assets {
		if a.Name == name {
			return a, true
		}
	}
	return ReleaseAsset{}, false
}

func downloadAsset(ctx context.Context, client *http.Client, asset ReleaseAsset, token, dest string) error {
	url := asset.APIURL
	accept := "application/octet-stream"
	if url == "" {
		url = asset.BrowserDownloadURL
		accept = "*/*"
	}
	if url == "" {
		return errors.New("asset has no download URL")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "voicetune-selfupdate")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	// Preserve auth only on GitHub API hosts; strip Authorization on cross-host redirects (e.g. S3).
	dlClient := *client
	dlClient.CheckRedirect = func(r *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		if len(via) > 0 && r.URL.Host != via[0].URL.Host {
			r.Header.Del("Authorization")
		}
		return nil
	}

	resp, err := dlClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	f, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func verifyChecksum(archivePath, assetName, checksumPath string) error {
	raw, err := os.ReadFile(checksumPath)
	if err != nil {
		return err
	}
	expected := ""
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name == assetName {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("checksums.txt does not list %s", assetName)
	}
	actual, err := fileSHA256(archivePath)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("checksum mismatch for %s (expected %s, got %s)", assetName, expected, actual)
	}
	return nil
}

func extractBinaryFromTarGz(archivePath, targetName, destPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if filepath.Base(hdr.Name) != targetName {
			continue
		}
		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, io.LimitReader(tr, 200<<20))
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	return fmt.Errorf("%s not found in archive", targetName)
}

func atomicReplaceFile(srcPath, targetPath string) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".voicetune-upgrade-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	src, err := os.Open(srcPath)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	_, copyErr := io.Copy(tmp, src)
	_ = src.Close()
	chmodErr := tmp.Chmod(0o755)
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if chmodErr != nil {
		return chmodErr
	}
	if closeErr != nil {
		return closeErr
	}

	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func resolveGitHubToken(ctx context.Context) string {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	ghCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ghCtx, "gh", "auth", "token").Output(); err == nil {
		if tok := strings.TrimSpace(string(out)); tok != "" {
			return tok
		}
	}
	return ""
}
