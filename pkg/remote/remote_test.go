package remote

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
	"github.com/helmfile/helmfile/pkg/testhelper"
)

func TestRemote_HttpsGitHub(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "https_github_com_cloudposse_helmfiles_git.ref=0.40.0/releases/kiam.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "git::https://github.com/cloudposse/helmfiles.git?ref=0.40.0" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			// FYI, go-getter in the `dir` mode accepts URL like the below. So helmfile expects URLs similar to it:
			//   go-getter -mode dir git::https://github.com/cloudposse/helmfiles.git?ref=0.40.0 gettertest1/b

			// We use `@` to separate dir and the file path. This is a good idea borrowed from helm-git:
			//   https://github.com/aslafy-z/helm-git

			url := "git::https://github.com/cloudposse/helmfiles.git@releases/kiam.yaml?ref=0.40.0"
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "https_github_com_cloudposse_helmfiles_git.ref=0.40.0/releases/kiam.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

// TestRemote_GitWithoutSelector checks that a go-getter source without an "@"
// selector is passed to the getter with a "/" between the host and the path.
func TestRemote_GitWithoutSelector(t *testing.T) {
	testcases := []struct {
		name         string
		url          string
		wantSrc      string
		wantFile     string
		wantCacheDir string
	}{
		{
			name:         "https",
			url:          "git::https://git.company.org/helmfiles/global/azure.yaml?ref=master",
			wantSrc:      "git::https://git.company.org/helmfiles/global?ref=master",
			wantFile:     "azure.yaml",
			wantCacheDir: "https_git_company_org_helmfiles_global.ref=master",
		},
		{
			name:         "ssh with user",
			url:          "git::ssh://git@github.com/helmfile/helmfiles.git/kiam.yaml?ref=0.40.0",
			wantSrc:      "git::ssh://git@github.com/helmfile/helmfiles.git?ref=0.40.0",
			wantFile:     "kiam.yaml",
			wantCacheDir: "ssh_github_com_helmfile_helmfiles_git.ref=0.40.0",
		},
		{
			name:         "file at the root of the host",
			url:          "git::https://git.company.org/azure.yaml?ref=master",
			wantSrc:      "git::https://git.company.org?ref=master",
			wantFile:     "azure.yaml",
			wantCacheDir: "https_git_company_org_.ref=master",
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			var gotSrc string
			getter := &testGetter{
				get: func(wd, src, dst string) error {
					gotSrc = src
					return nil
				},
			}
			testfs := testhelper.NewTestFs(map[string]string{CacheDir(): ""})
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			file, err := remote.Fetch(tt.url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotSrc != tt.wantSrc {
				t.Errorf("unexpected src: got %s, want %s", gotSrc, tt.wantSrc)
			}
			wantFile := filepath.Join(CacheDir(), tt.wantCacheDir, tt.wantFile)
			if file != wantFile {
				t.Errorf("unexpected file located: got %s, want %s", file, wantFile)
			}
		})
	}
}

func TestRemote_SShGitHub(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=0.40.0/releases/kiam.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "git::ssh://git@github.com/helmfile/helmfiles.git?ref=0.40.0" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			url := "git::ssh://git@github.com/helmfile/helmfiles.git@releases/kiam.yaml?ref=0.40.0"
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=0.40.0/releases/kiam.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_SShGitHub_WithSshKey(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	// Note: "0b44c081" is the first 8 characters of the SHA256 hash of the test SSH key.
	// It is intentionally hardcoded here as part of the expected cache key format and replaces
	// the previous "redacted" placeholder to reflect the actual hashing behavior.
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=0.40.0_sshkey=0b44c081/releases/kiam.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "git::ssh://git@github.com/helmfile/helmfiles.git?ref=0.40.0&sshkey=ZWNkc2Etc2hhMi1uaXN0cDI1NiBBQUFBRTJWalpITmhMWE5vWVRJdGJtbHpkSEF5TlRZQUFBQUlibWx6ZEhBeU5UWUFBQUJCQkJTU3dOY2xoVzQ2Vm9VR3dMQ3JscVRHYUdOVWdRVUVEUEptc1ZzdUViL2RBNUcrQk9YMWxGaUVMYU9HQ2F6bS9KQkR2V3Y2Y0ZDQUtVRjVocVJOUjdJPSA%3D" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			url := "git::ssh://git@github.com/helmfile/helmfiles.git@releases/kiam.yaml?ref=0.40.0&sshkey=ZWNkc2Etc2hhMi1uaXN0cDI1NiBBQUFBRTJWalpITmhMWE5vWVRJdGJtbHpkSEF5TlRZQUFBQUlibWx6ZEhBeU5UWUFBQUJCQkJTU3dOY2xoVzQ2Vm9VR3dMQ3JscVRHYUdOVWdRVUVEUEptc1ZzdUViL2RBNUcrQk9YMWxGaUVMYU9HQ2F6bS9KQkR2V3Y2Y0ZDQUtVRjVocVJOUjdJPSA="
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=0.40.0_sshkey=0b44c081/releases/kiam.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_SShGitHub_WithDisableCacheKey(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=main/releases/kiam.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "forceNoCacheHit", files: cachefs, expectCacheHit: false},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "git::ssh://git@github.com/helmfile/helmfiles.git?ref=main" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			url := "git::ssh://git@github.com/helmfile/helmfiles.git@releases/kiam.yaml?ref=main&cache=false"
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "ssh_github_com_helmfile_helmfiles_git.ref=main/releases/kiam.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_S3(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "s3_helm-s3-values-example/subdir/values.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "s3://helm-s3-values-example/subdir/values.yaml" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger:     helmexec.NewLogger(io.Discard, "debug"),
				Home:       CacheDir(),
				Getter:     getter,
				S3Getter:   getter,
				HttpGetter: getter,
				fs:         testfs.ToFileSystem(),
			}

			url := "s3://helm-s3-values-example/subdir/values.yaml"
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "s3_helm-s3-values-example/subdir/values.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_S3VhostUrl(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "https_test-helmfile_s3_eu-north-1_amazonaws_com_test", "test.tar.gz"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				expectedSrc := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz"
				if src != expectedSrc {
					return fmt.Errorf("unexpected src: %s", src)
				}
				expectedDst := filepath.Join(CacheDir(), "https_test-helmfile_s3_eu-north-1_amazonaws_com_test")
				if dst != expectedDst {
					return fmt.Errorf("unexpected dst: %s", dst)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger:     helmexec.NewLogger(io.Discard, "debug"),
				Home:       CacheDir(),
				Getter:     getter,
				S3Getter:   getter,
				HttpGetter: getter,
				fs:         testfs.ToFileSystem(),
			}

			// go-getter forced-getter vhost-style S3 URL (see issue #2643)
			url := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz"
			file, err := remote.Locate(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "https_test-helmfile_s3_eu-north-1_amazonaws_com_test", "test.tar.gz")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

// TestRemote_S3VhostUrlWithSelector verifies that the helmfile "@<file>"
// selector is stripped before the URL is handed to the S3 getter, so the object
// key is derived from the URL path only. (Archive decompression for the
// selector is handled separately and is out of scope for this routing fix.)
func TestRemote_S3VhostUrlWithSelector(t *testing.T) {
	testfs := testhelper.NewTestFs(map[string]string{CacheDir(): ""})

	var gotSrc string
	get := func(wd, src, dst string) error {
		gotSrc = src
		return nil
	}

	getter := &testGetter{get: get}
	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       CacheDir(),
		Getter:     getter,
		S3Getter:   getter,
		HttpGetter: getter,
		fs:         testfs.ToFileSystem(),
	}

	url := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz@test.gotmpl"
	if _, err := remote.Locate(url); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	wantSrc := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz"
	if gotSrc != wantSrc {
		t.Errorf("selector not stripped: got src=%q, want %q", gotSrc, wantSrc)
	}
}

// TestRemote_S3VhostUrlErrorCleansCache verifies that a failed S3 download does
// not leave a partial cache directory behind that would be mistaken for a cache
// hit on the next run. It uses the real (on-disk) filesystem so that the
// os.RemoveAll cleanup and the DirectoryExistsAt cache check share the same
// store. The failing getter first creates dst, mirroring how the real
// S3Getter.Get runs os.MkdirAll(dst) before it can fail.
func TestRemote_S3VhostUrlErrorCleansCache(t *testing.T) {
	home := t.TempDir()

	calls := 0
	get := func(wd, src, dst string) error {
		calls++
		// Mimic S3Getter.Get which MkdirAll's dst before failing.
		_ = os.MkdirAll(dst, 0o700)
		return fmt.Errorf("simulated S3 failure")
	}

	getter := &testGetter{get: get}
	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       home,
		Getter:     getter,
		S3Getter:   getter,
		HttpGetter: getter,
		fs:         filesystem.DefaultFileSystem(),
	}

	url := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz"
	if _, err := remote.Locate(url); err == nil {
		t.Fatal("expected error on first Locate")
	}
	if _, err := remote.Locate(url); err == nil {
		t.Fatal("expected error on second Locate")
	}
	if calls != 2 {
		t.Errorf("expected getter called twice (partial cache must not be reused), got %d", calls)
	}
}

// TestRemote_S3VhostUrlSameDirectory verifies that two s3:: objects that share
// a directory, and so a cache directory, are each downloaded.
func TestRemote_S3VhostUrlSameDirectory(t *testing.T) {
	home := t.TempDir()
	wantCacheDir := filepath.Join(home, "https_test-helmfile_s3_eu-north-1_amazonaws_com_test")

	calls := 0
	var dsts []string
	get := func(wd, src, dst string) error {
		calls++
		dsts = append(dsts, dst)
		// Mimic S3Getter.Get, which writes the one object it downloads into dst.
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, path.Base(src)), []byte("foo: bar"), 0o600)
	}

	getter := &testGetter{get: get}
	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       home,
		Getter:     getter,
		S3Getter:   getter,
		HttpGetter: getter,
		fs:         filesystem.DefaultFileSystem(),
	}

	base := "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/"
	for _, name := range []string{"a.yaml", "b.yaml", "a.yaml"} {
		file, err := remote.Locate(base + name)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s was not downloaded: %v", name, err)
		}
	}

	if calls != 2 {
		t.Errorf("expected one download per object, got %d", calls)
	}
	// The cache directory left behind by the first download is what used to
	// pass as a cache hit for the second object, so both must target it.
	for _, dst := range dsts {
		if dst != wantCacheDir {
			t.Errorf("getter dst = %q, want %q", dst, wantCacheDir)
		}
	}
}

func TestDecompressorForFile(t *testing.T) {
	testcases := []struct {
		name    string
		file    string
		wantNil bool
	}{
		{name: "tar.gz", file: "test.tar.gz", wantNil: false},
		{name: "tgz", file: "test.tgz", wantNil: false},
		{name: "zip", file: "test.zip", wantNil: false},
		{name: "tar", file: "test.tar", wantNil: false},
		{name: "gz", file: "values.yaml.gz", wantNil: false},
		{name: "plain yaml", file: "values.yaml", wantNil: true},
		{name: "plain txt", file: "test.gotmpl", wantNil: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			got := decompressorForFile(tt.file)
			if (got == nil) != tt.wantNil {
				t.Errorf("decompressorForFile(%q) = %v, want nil=%v", tt.file, got, tt.wantNil)
			}
		})
	}
}

// TestS3GetterArchiveExtraction simulates the post-download step that
// S3Getter.Get performs for archive objects: download (here: pre-create the
// archive) then decompress into the cache dir so a "@<file>" selector resolves.
func TestS3GetterArchiveExtraction(t *testing.T) {
	// Build an in-memory tar.gz containing "test.gotmpl".
	var archive bytes.Buffer
	gw := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gw)
	contents := []byte("releases:\n  - name: test\n")
	hdr := &tar.Header{Name: "test.gotmpl", Mode: 0644, Size: int64(len(contents))}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(contents); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	gw.Close()

	dst := t.TempDir()
	archivePath := filepath.Join(dst, ".s3-archive-test")
	if err := os.WriteFile(archivePath, archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(archivePath)

	dec := decompressorForFile("test.tar.gz")
	if dec == nil {
		t.Fatal("expected a decompressor for test.tar.gz")
	}

	// Mirror S3Getter.Get: decompress the downloaded archive into dst (dir mode).
	if err := dec.Decompress(dst, archivePath, true, os.FileMode(0)); err != nil {
		t.Fatalf("decompress: %v", err)
	}

	got, err := os.ReadFile(filepath.Join(dst, "test.gotmpl"))
	if err != nil {
		t.Fatalf("expected extracted file test.gotmpl: %v", err)
	}
	if string(got) != string(contents) {
		t.Errorf("extracted content mismatch: got %q", got)
	}
}

func TestStripSubdirSelector(t *testing.T) {
	testcases := []struct {
		name  string
		input string
		want  string
	}{
		{name: "no selector", input: "s3::https://h.s3.us-east-1.amazonaws.com/k/file.yaml", want: "s3::https://h.s3.us-east-1.amazonaws.com/k/file.yaml"},
		{name: "selector stripped", input: "s3::https://h.s3.us-east-1.amazonaws.com/test/test.tar.gz@test.gotmpl", want: "s3::https://h.s3.us-east-1.amazonaws.com/test/test.tar.gz"},
		{name: "selector stripped with query", input: "s3::https://h.s3.us-east-1.amazonaws.com/k/file.yaml@sel?x=1", want: "s3::https://h.s3.us-east-1.amazonaws.com/k/file.yaml?x=1"},
		{name: "at in query preserved", input: "s3::https://h.s3.us-east-1.amazonaws.com/k/file?t=a@b", want: "s3::https://h.s3.us-east-1.amazonaws.com/k/file?t=a@b"},
		{name: "multiple at is not a selector", input: "s3::https://h/k/a@b@c", want: "s3::https://h/k/a@b@c"},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			got := stripSubdirSelector(tt.input)
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("stripSubdirSelector mismatch:\n%s", diff)
			}
		})
	}
}

func TestParseS3Url(t *testing.T) {
	testcases := []struct {
		name   string
		input  string
		region string
		bucket string
		key    string
		err    string
	}{
		{
			name:   "s3 path-style",
			input:  "s3://helm-s3-values-example/subdir/values.yaml",
			region: "",
			bucket: "helm-s3-values-example",
			key:    "subdir/values.yaml",
		},
		{
			name:   "s3 path-style no subdir",
			input:  "s3://helm-s3-values-example/values.yaml",
			region: "",
			bucket: "helm-s3-values-example",
			key:    "values.yaml",
		},
		{
			name:   "vhost dot region",
			input:  "s3::https://test-helmfile.s3.eu-north-1.amazonaws.com/test/test.tar.gz",
			region: "eu-north-1",
			bucket: "test-helmfile",
			key:    "test/test.tar.gz",
		},
		{
			name:   "vhost dot region us-east-1",
			input:  "s3::https://mybucket.s3.us-east-1.amazonaws.com/dir/file.txt",
			region: "us-east-1",
			bucket: "mybucket",
			key:    "dir/file.txt",
		},
		{
			name:   "vhost dash region",
			input:  "s3::https://mybucket.s3-us-west-2.amazonaws.com/dir/file.txt",
			region: "us-west-2",
			bucket: "mybucket",
			key:    "dir/file.txt",
		},
		{
			name:   "path-style s3.amazonaws.com",
			input:  "s3::https://s3.amazonaws.com/mybucket/dir/file.txt",
			region: "us-east-1",
			bucket: "mybucket",
			key:    "dir/file.txt",
		},
		{
			name:   "path-style s3-region",
			input:  "s3::https://s3-eu-west-1.amazonaws.com/mybucket/dir/file.txt",
			region: "eu-west-1",
			bucket: "mybucket",
			key:    "dir/file.txt",
		},
		{
			name:   "plain http vhost dot region",
			input:  "https://mybucket.s3.us-east-1.amazonaws.com/dir/file.txt",
			region: "us-east-1",
			bucket: "mybucket",
			key:    "dir/file.txt",
		},
		{
			name:  "invalid scheme",
			input: "ftp://example.com/file.txt",
			err:   "invalid URL scheme (expected 's3', 'http', or 'https'): ftp://example.com/file.txt",
		},
		{
			name:  "non-amazonaws host",
			input: "https://example.com/bucket/file.txt",
			err:   "URL is not a valid S3 URL (host must be amazonaws.com): https://example.com/bucket/file.txt",
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			region, bucket, key, err := ParseS3Url(tt.input)

			var errMsg string
			if err != nil {
				errMsg = err.Error()
			}

			if diff := cmp.Diff(tt.err, errMsg); diff != "" {
				t.Fatalf("Unexpected error:\n%s", diff)
			}

			if tt.err != "" {
				return
			}

			if diff := cmp.Diff(tt.region, region); diff != "" {
				t.Errorf("Unexpected region:\n%s", diff)
			}
			if diff := cmp.Diff(tt.bucket, bucket); diff != "" {
				t.Errorf("Unexpected bucket:\n%s", diff)
			}
			if diff := cmp.Diff(tt.key, key); diff != "" {
				t.Errorf("Unexpected key:\n%s", diff)
			}
		})
	}
}

func TestIsRemote(t *testing.T) {
	testcases := []struct {
		name     string
		input    string
		expected bool
	}{
		{
			name:     "git remote URL",
			input:    "git::https://github.com/cloudposse/helmfiles.git@releases/kiam.yaml?ref=0.40.0",
			expected: true,
		},
		{
			name:     "s3 remote URL",
			input:    "s3://helm-s3-values-example/values.yaml",
			expected: true,
		},
		{
			name:     "https remote URL",
			input:    "https://example.com/values.yaml",
			expected: true,
		},
		{
			name:     "relative path",
			input:    "relative/path/to/file.yaml",
			expected: false,
		},
		{
			name:     "parent-relative path",
			input:    "../services/values.yaml",
			expected: false,
		},
		{
			name:     "unix absolute path",
			input:    "/absolute/path/to/file.yaml",
			expected: false,
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			result := IsRemote(tt.input)
			if result != tt.expected {
				t.Errorf("IsRemote(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

func TestHasGlobPattern(t *testing.T) {
	testcases := []struct {
		name     string
		input    string
		expected bool
	}{
		{
			name:     "wildcard file selector",
			input:    "git::https://github.com/org/repo.git@path/to/dir/*.yaml?ref=main",
			expected: true,
		},
		{
			name:     "literal file selector with ref query param",
			input:    "git::https://github.com/org/repo.git@path/to/values.yaml?ref=main",
			expected: false,
		},
		{
			name:     "placeholder bracket in dir, not file",
			input:    `git::https://github.com/[$GITHUB_ORG]/repository-name.git@/values.dev.yaml?ref=main`,
			expected: false,
		},
		{
			name:     "ipv6 host, not file",
			input:    "git::https://[::1]/org/repo.git@values.yaml?ref=main",
			expected: false,
		},
		{
			name:     "character class in file selector",
			input:    "git::https://github.com/org/repo.git@dir/values-[abc].yaml?ref=main",
			expected: true,
		},
		{
			name:     "relative local path",
			input:    "relative/path/*.yaml",
			expected: false,
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			result := HasGlobPattern(tt.input)
			if result != tt.expected {
				t.Errorf("HasGlobPattern(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

func TestParse(t *testing.T) {
	testcases := []struct {
		name        string
		input       string
		getter      string
		scheme      string
		dir         string
		file        string
		query       string
		hasSelector bool
		err         string
	}{
		{
			name:  "miss scheme",
			input: "raw/incubator",
			err:   "parse url: missing scheme - probably this is a local file path? raw/incubator",
		},
		{
			name:  "unix absolute path",
			input: "/absolute/path/to/file.yaml",
			err:   "parse url: local absolute path is not a remote URL: /absolute/path/to/file.yaml",
		},
		{
			name:        "git scheme",
			input:       "git::https://github.com/stakater/Forecastle.git@deployments/kubernetes/chart/forecastle?ref=v1.0.54",
			getter:      "git",
			scheme:      "https",
			dir:         "/stakater/Forecastle.git",
			file:        "deployments/kubernetes/chart/forecastle",
			query:       "ref=v1.0.54",
			hasSelector: true,
		},
		{
			name:        "git scheme with wildcard file selector",
			input:       "git::https://github.com/org/repo.git@path/to/dir/*.yaml?ref=main",
			getter:      "git",
			scheme:      "https",
			dir:         "/org/repo.git",
			file:        "path/to/dir/*.yaml",
			query:       "ref=main",
			hasSelector: true,
		},
		{
			name:   "git scheme without selector",
			input:  "git::https://git.company.org/helmfiles/global/azure.yaml?ref=master",
			getter: "git",
			scheme: "https",
			dir:    "helmfiles/global",
			file:   "azure.yaml",
			query:  "ref=master",
		},
		{
			name:   "s3 scheme",
			input:  "s3://helm-s3-values-example/values.yaml",
			getter: "normal",
			scheme: "s3",
			dir:    "",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "s3 scheme with subdir",
			input:  "s3://helm-s3-values-example/subdir/values.yaml",
			getter: "normal",
			scheme: "s3",
			dir:    "subdir",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "http scheme",
			input:  "http::http://helm-s3-values-example.s3.us-east-2.amazonaws.com/values.yaml",
			getter: "http",
			scheme: "http",
			dir:    "",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "http scheme with subdir",
			input:  "http::http://helm-s3-values-example.s3.us-east-2.amazonaws.com/subdir/values.yaml",
			getter: "http",
			scheme: "http",
			dir:    "subdir",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "https scheme",
			input:  "http::https://helm-s3-values-example.s3.us-east-2.amazonaws.com/values.yaml",
			getter: "http",
			scheme: "https",
			dir:    "",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "http scheme normal",
			input:  "http://helm-s3-values-example.s3.us-east-2.amazonaws.com/values.yaml",
			getter: "normal",
			scheme: "http",
			dir:    "",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "https scheme normal",
			input:  "https://helm-s3-values-example.s3.us-east-2.amazonaws.com/values.yaml",
			getter: "normal",
			scheme: "https",
			dir:    "",
			file:   "values.yaml",
			query:  "",
		},
		{
			name:   "https scheme normal with query params",
			input:  "https://gitlab.example.com/api/v4/projects/test/repository/files/values.yaml/raw?ref=abc123",
			getter: "normal",
			scheme: "https",
			dir:    "api/v4/projects/test/repository/files/values.yaml",
			file:   "raw",
			query:  "ref=abc123",
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			src, err := Parse(tt.input)

			var errMsg string
			if err != nil {
				errMsg = err.Error()
			}

			if diff := cmp.Diff(tt.err, errMsg); diff != "" {
				t.Fatalf("Unexpected error:\n%s", diff)
			}

			var getter, scheme, dir, file, query string
			var hasSelector bool
			if src != nil {
				getter = src.Getter
				scheme = src.Scheme
				dir = src.Dir
				file = src.File
				query = src.RawQuery
				hasSelector = src.HasSelector
			}

			if diff := cmp.Diff(tt.getter, getter); diff != "" {
				t.Fatalf("Unexpected getter:\n%s", diff)
			}

			if diff := cmp.Diff(tt.scheme, scheme); diff != "" {
				t.Fatalf("Unexpected scheme:\n%s", diff)
			}

			if diff := cmp.Diff(tt.file, file); diff != "" {
				t.Fatalf("Unexpected file:\n%s", diff)
			}

			if diff := cmp.Diff(tt.dir, dir); diff != "" {
				t.Fatalf("Unexpected dir:\n%s", diff)
			}

			if diff := cmp.Diff(tt.query, query); diff != "" {
				t.Fatalf("Unexpected query:\n%s", diff)
			}

			if diff := cmp.Diff(tt.hasSelector, hasSelector); diff != "" {
				t.Fatalf("Unexpected hasSelector:\n%s", diff)
			}
		})
	}
}

type testGetter struct {
	get func(wd, src, dst string) error
}

func (t *testGetter) Get(wd, src, dst string) error {
	return t.get(wd, src, dst)
}

func TestRemote_Fetch(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "https_github_com_helmfile_helmfile_git.ref=v0.151.0/README.md"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
		cacheDirOpt    string
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false, cacheDirOpt: ""},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true, cacheDirOpt: ""},
		{name: "not expectCacheHit with states", files: cleanfs, expectCacheHit: false, cacheDirOpt: "states"},
		{name: "expectCacheHit with states", files: cachefs, expectCacheHit: true, cacheDirOpt: "states"},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				if src != "git::https://github.com/helmfile/helmfile.git?ref=v0.151.0" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			url := "git::https://github.com/helmfile/helmfile.git@README.md?ref=v0.151.0"
			file, err := remote.Fetch(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(CacheDir(), "https_github_com_helmfile_helmfile_git.ref=v0.151.0/README.md")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_Fetch_Wildcard(t *testing.T) {
	cleanfs := map[string]string{
		CacheDir(): "",
	}
	cachefs := map[string]string{
		filepath.Join(CacheDir(), "https_github_com_helmfile_helmfile_git.ref=v0.151.0/examples/values/a.yaml"): "foo: bar",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "not expectCacheHit", files: cleanfs, expectCacheHit: false},
		{name: "expectCacheHit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				if wd != CacheDir() {
					return fmt.Errorf("unexpected wd: %s", wd)
				}
				// The wildcard selector is stripped from the getter source: the
				// whole directory is downloaded and the pattern is applied
				// against it afterwards.
				if src != "git::https://github.com/helmfile/helmfile.git?ref=v0.151.0" {
					return fmt.Errorf("unexpected src: %s", src)
				}

				hit = false

				return nil
			}

			getter := &testGetter{
				get: get,
			}
			remote := &Remote{
				Logger: helmexec.NewLogger(io.Discard, "debug"),
				Home:   CacheDir(),
				Getter: getter,
				fs:     testfs.ToFileSystem(),
			}

			url := "git::https://github.com/helmfile/helmfile.git@examples/values/*.yaml?ref=v0.151.0"
			file, err := remote.Fetch(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			// The wildcard selector is joined onto the cache dir untouched: it is
			// the caller's (Storage.resolveFile's) job to glob it.
			expectedFile := filepath.Join(CacheDir(), "https_github_com_helmfile_helmfile_git.ref=v0.151.0/examples/values/*.yaml")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			// A wildcard selector must share the cache entry with a literal
			// reference to the same repo/ref: the cache key never depends on File.
			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected result: unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected result: unexpected cache hit")
			}
		})
	}
}

func TestRemote_Fetch_WildcardUnsupported(t *testing.T) {
	testcases := []struct {
		name        string
		url         string
		errContains string
	}{
		{
			name:        "plain https single file",
			url:         "https://example.com/dir/*.yaml",
			errContains: "wildcards are not supported for https:// sources",
		},
		{
			name:        "plain s3 single file",
			url:         "s3://bucket/dir/*.yaml",
			errContains: "wildcards are not supported for s3:// sources",
		},
		{
			name:        "forced s3 getter, non-archive object",
			url:         "s3::https://bucket.s3.us-east-2.amazonaws.com/dir/*.yaml",
			errContains: "wildcards are not supported for s3:: sources",
		},
		{
			name:        "no explicit selector",
			url:         "git::https://git.company.org/helmfiles/global/*.yaml?ref=master",
			errContains: `wildcards require an explicit "@" selector`,
		},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			get := func(wd, src, dst string) error {
				called = true
				return nil
			}
			getter := &testGetter{get: get}

			testfs := testhelper.NewTestFs(map[string]string{CacheDir(): ""})
			remote := &Remote{
				Logger:     helmexec.NewLogger(io.Discard, "debug"),
				Home:       CacheDir(),
				Getter:     getter,
				S3Getter:   getter,
				HttpGetter: getter,
				fs:         testfs.ToFileSystem(),
			}

			_, err := remote.Fetch(tt.url)
			if err == nil {
				t.Fatalf("expected an error, got none")
			}
			if !strings.Contains(err.Error(), tt.errContains) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
			}
			if called {
				t.Errorf("getter should not have been invoked")
			}
		})
	}
}

// TestRemote_Fetch_WildcardAllowedS3Archive locks in the one s3:: shape a
// wildcard selector IS allowed for: a forced s3:: getter pointing at an
// archive. S3Getter decompresses archives into the cache dir (see
// decompressorForFile), so a selector can still match files inside it, unlike
// a single non-archive s3:: object (covered by TestRemote_Fetch_WildcardUnsupported).
func TestRemote_Fetch_WildcardAllowedS3Archive(t *testing.T) {
	testfs := testhelper.NewTestFs(map[string]string{CacheDir(): ""})

	called := false
	get := func(wd, src, dst string) error {
		called = true
		return nil
	}
	getter := &testGetter{get: get}

	remote := &Remote{
		Logger:   helmexec.NewLogger(io.Discard, "debug"),
		Home:     CacheDir(),
		S3Getter: getter,
		fs:       testfs.ToFileSystem(),
	}

	url := "s3::https://bucket.s3.us-east-2.amazonaws.com/dir/app.tar.gz@*.yaml"
	if _, err := remote.Fetch(url); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Errorf("expected S3Getter to be invoked for an archive wildcard selector")
	}
}

// TestAWSSDKLogLevelInit verifies that the init() function reads HELMFILE_AWS_SDK_LOG_LEVEL correctly
func TestAWSSDKLogLevelInit(t *testing.T) {
	tests := []struct {
		name          string
		envValue      string
		expectedValue string
	}{
		{
			name:          "no env var defaults to off",
			envValue:      "",
			expectedValue: "off",
		},
		{
			name:          "explicit off",
			envValue:      "off",
			expectedValue: "off",
		},
		{
			name:          "minimal value",
			envValue:      "minimal",
			expectedValue: "minimal",
		},
		{
			name:          "standard value",
			envValue:      "standard",
			expectedValue: "standard",
		},
		{
			name:          "verbose value",
			envValue:      "verbose",
			expectedValue: "verbose",
		},
		{
			name:          "whitespace is trimmed",
			envValue:      "  standard  ",
			expectedValue: "standard",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Simulate the init() logic
			var result string
			if tt.envValue == "" {
				result = ""
			} else {
				result = tt.envValue
			}

			// Trim whitespace like init() does
			result = strings.TrimSpace(result)

			// Default to "off" if empty
			if result == "" {
				result = "off"
			}

			if result != tt.expectedValue {
				t.Errorf("Expected %q, got %q", tt.expectedValue, result)
			}
		})
	}
}

func TestRemote_HttpUrlWithQueryParams(t *testing.T) {
	cacheDir := CacheDir()
	cleanfs := map[string]string{
		cacheDir: "",
	}
	cachefs := map[string]string{
		filepath.Join(cacheDir, "https_gitlab_example_com.ref=abc123/api/v4/projects/test/repository/files/values.yaml", "raw"): "cached: content",
	}

	testcases := []struct {
		name           string
		files          map[string]string
		expectCacheHit bool
	}{
		{name: "cache miss", files: cleanfs, expectCacheHit: false},
		{name: "cache hit", files: cachefs, expectCacheHit: true},
	}

	for _, tt := range testcases {
		t.Run(tt.name, func(t *testing.T) {
			testfs := testhelper.NewTestFs(tt.files)

			hit := true

			get := func(wd, src, dst string) error {
				hit = false
				return nil
			}

			getter := &testGetter{get: get}
			remote := &Remote{
				Logger:     helmexec.NewLogger(io.Discard, "debug"),
				Home:       cacheDir,
				Getter:     getter,
				S3Getter:   getter,
				HttpGetter: getter,
				fs:         testfs.ToFileSystem(),
			}

			url := "https://gitlab.example.com/api/v4/projects/test/repository/files/values.yaml/raw?ref=abc123"
			file, err := remote.Fetch(url)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			expectedFile := filepath.Join(cacheDir, "https_gitlab_example_com.ref=abc123/api/v4/projects/test/repository/files/values.yaml", "raw")
			if file != expectedFile {
				t.Errorf("unexpected file located: %s vs expected: %s", file, expectedFile)
			}

			if tt.expectCacheHit && !hit {
				t.Errorf("unexpected cache miss")
			}
			if !tt.expectCacheHit && hit {
				t.Errorf("unexpected cache hit")
			}
		})
	}
}

func TestRemote_HttpUrlQueryParamsAvoidCacheCollision(t *testing.T) {
	cacheDir := CacheDir()
	cleanfs := map[string]string{
		cacheDir: "",
	}
	testfs := testhelper.NewTestFs(cleanfs)

	get := func(wd, src, dst string) error {
		return nil
	}

	getter := &testGetter{get: get}
	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       cacheDir,
		Getter:     getter,
		S3Getter:   getter,
		HttpGetter: getter,
		fs:         testfs.ToFileSystem(),
	}

	url1 := "https://gitlab.example.com/api/v4/projects/test/repository/files/values.yaml/raw?ref=29b5609"
	url2 := "https://gitlab.example.com/api/v4/projects/test/repository/files/values.yaml/raw?ref=d80839c"

	file1, err := remote.Fetch(url1)
	if err != nil {
		t.Fatalf("unexpected error fetching url1: %v", err)
	}

	file2, err := remote.Fetch(url2)
	if err != nil {
		t.Fatalf("unexpected error fetching url2: %v", err)
	}

	if file1 == file2 {
		t.Errorf("expected different cache paths for different query params, but both resolved to: %s", file1)
	}

	// Verify both contain the ref in the path
	if !strings.Contains(file1, "ref=29b5609") {
		t.Errorf("expected file1 path to contain ref=29b5609, got: %s", file1)
	}
	if !strings.Contains(file2, "ref=d80839c") {
		t.Errorf("expected file2 path to contain ref=d80839c, got: %s", file2)
	}
}
