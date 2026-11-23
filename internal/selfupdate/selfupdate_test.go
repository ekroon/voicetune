package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.2", "v0.1.3", -1},
		{"v0.1.2", "v0.1.2", 0},
		{"0.1.10", "v0.1.2", 1},
		{"v0.2.0", "v0.1.9", 1},
		{"dev", "v0.1.0", -1},
		{"v0.1.0", "dev", 1},
		{"voicetune v0.1.2", "v0.1.2", 0},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestInspectBinaryDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "voicetune")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'voicetune v0.1.2'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sum, err := fileSHA256(bin)
	if err != nil {
		t.Fatal(err)
	}
	id := BinaryIdentity{Path: bin, SHA256: sum, RunningVersion: "v0.1.2"}

	st1 := InspectBinary(id)
	if st1.BinaryChanged || st1.RestartNeeded || st1.BinaryVersion != "v0.1.2" {
		t.Fatalf("expected unchanged binary, got %+v", st1)
	}

	// Atomically replace binary with newer version.
	if err := os.WriteFile(bin+".new", []byte("#!/bin/sh\necho 'voicetune v0.1.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(bin+".new", bin); err != nil {
		t.Fatal(err)
	}

	st2 := InspectBinary(id)
	if !st2.BinaryChanged || !st2.RestartNeeded || st2.BinaryVersion != "v0.1.3" {
		t.Fatalf("expected changed binary v0.1.3, got %+v", st2)
	}
}

func makeTarGz(t *testing.T, name string, content []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestUpgradeDownloadsVerifiesAndReplacesBinary(t *testing.T) {
	newBin := []byte("#!/bin/sh\necho 'voicetune v0.2.0'\n")
	archive := makeTarGz(t, "voicetune", newBin)
	sum := sha256.Sum256(archive)
	checksums := fmt.Sprintf("%s  voicetune_darwin_arm64.tar.gz\n", hex.EncodeToString(sum[:]))

	badChecksum := false
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/ekroon/voicetune/releases/latest":
			_ = json.NewEncoder(w).Encode(ReleaseInfo{
				TagName: "v0.2.0",
				HTMLURL: "https://github.com/ekroon/voicetune/releases/tag/v0.2.0",
				Assets: []ReleaseAsset{
					{Name: "voicetune_darwin_arm64.tar.gz", APIURL: srvURL + "/assets/archive"},
					{Name: "checksums.txt", APIURL: srvURL + "/assets/checksums"},
				},
			})
		case "/assets/archive":
			_, _ = w.Write(archive)
		case "/assets/checksums":
			if badChecksum {
				_, _ = w.Write([]byte("0000000000000000000000000000000000000000000000000000000000000000  voicetune_darwin_arm64.tar.gz\n"))
				return
			}
			_, _ = w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	target := filepath.Join(t.TempDir(), "voicetune")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Already up-to-date short-circuits without touching target.
	upToDate, err := Upgrade(context.Background(), UpgradeOptions{
		Repo:           "ekroon/voicetune",
		CurrentVersion: "v0.2.0",
		TargetPath:     target,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Token:          "test-tok",
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err != nil || !upToDate.AlreadyUpToDate || upToDate.Upgraded {
		t.Fatalf("expected AlreadyUpToDate, got (%+v, %v)", upToDate, err)
	}

	// Checksum mismatch fails cleanly and leaves target untouched.
	badChecksum = true
	_, err = Upgrade(context.Background(), UpgradeOptions{
		Repo:           "ekroon/voicetune",
		CurrentVersion: "v0.1.2",
		TargetPath:     target,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Token:          "test-tok",
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
	raw, _ := os.ReadFile(target)
	if string(raw) != "old" {
		t.Fatalf("target should not have been overwritten on checksum mismatch")
	}

	// Valid upgrade replaces binary atomically.
	badChecksum = false
	res, err := Upgrade(context.Background(), UpgradeOptions{
		Repo:           "ekroon/voicetune",
		CurrentVersion: "v0.1.2",
		TargetPath:     target,
		APIBaseURL:     srv.URL,
		HTTPClient:     srv.Client(),
		Token:          "test-tok",
		GOOS:           "darwin",
		GOARCH:         "arm64",
	})
	if err != nil || !res.Upgraded || res.LatestVersion != "v0.2.0" {
		t.Fatalf("expected successful upgrade, got (%+v, %v)", res, err)
	}
	raw, _ = os.ReadFile(target)
	if !bytes.Equal(raw, newBin) {
		t.Fatalf("upgraded binary content mismatch: got %q", string(raw))
	}
}
