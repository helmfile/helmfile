package remote

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/helmfile/helmfile/pkg/filesystem"
	"github.com/helmfile/helmfile/pkg/helmexec"
)

func TestFetchRetriesAfterPartialHTTPDownload(t *testing.T) {
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if gets.Add(1) == 1 {
			w.Header().Set("Content-Length", "20")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial")
			return
		}
		_, _ = io.WriteString(w, "complete body content")
	}))
	defer server.Close()

	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       t.TempDir(),
		Getter:     &testGetter{},
		S3Getter:   &testGetter{},
		HttpGetter: &HttpGetter{Logger: helmexec.NewLogger(io.Discard, "debug")},
		fs:         filesystem.DefaultFileSystem(),
	}
	src := server.URL + "/values.yaml"
	if _, err := remote.Fetch(src); err == nil {
		t.Fatal("first Fetch should fail when the server truncates its response")
	}

	path, err := remote.Fetch(src)
	if err != nil {
		t.Fatalf("retry Fetch failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "complete body content" || gets.Load() != 2 {
		t.Fatalf("retry returned %q after %d GETs; want complete body content after 2 GETs", got, gets.Load())
	}
}

func TestFailedConcurrentHTTPDownloadKeepsSuccessfulCacheFile(t *testing.T) {
	var gets atomic.Int32
	firstGetStarted := make(chan struct{})
	releaseFirstGet := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if gets.Add(1) == 1 {
			close(firstGetStarted)
			<-releaseFirstGet
			w.Header().Set("Content-Length", "20")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "partial")
			return
		}
		_, _ = io.WriteString(w, "complete body content")
	}))
	defer server.Close()

	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       t.TempDir(),
		Getter:     &testGetter{},
		S3Getter:   &testGetter{},
		HttpGetter: &HttpGetter{Logger: helmexec.NewLogger(io.Discard, "debug")},
		fs:         filesystem.DefaultFileSystem(),
	}
	src := server.URL + "/values.yaml"
	firstFetch := make(chan error, 1)
	go func() {
		_, err := remote.Fetch(src)
		firstFetch <- err
	}()
	<-firstGetStarted

	path, err := remote.Fetch(src)
	if err != nil {
		t.Fatalf("second Fetch failed: %v", err)
	}
	close(releaseFirstGet)
	if err := <-firstFetch; err == nil {
		t.Fatal("first Fetch should fail when the server truncates its response")
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("successful cache file was removed: %v", err)
	}
	if string(got) != "complete body content" {
		t.Fatalf("cache contains %q; want complete body content", got)
	}
}

func TestFetchDoesNotCacheHTTPErrorResponse(t *testing.T) {
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		if gets.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "429: Too Many Requests")
			return
		}
		_, _ = io.WriteString(w, "complete body content")
	}))
	defer server.Close()

	remote := &Remote{
		Logger:     helmexec.NewLogger(io.Discard, "debug"),
		Home:       t.TempDir(),
		Getter:     &testGetter{},
		S3Getter:   &testGetter{},
		HttpGetter: &HttpGetter{Logger: helmexec.NewLogger(io.Discard, "debug")},
		fs:         filesystem.DefaultFileSystem(),
	}
	src := strings.Replace(server.URL, "://", "://s3cret@", 1) + "/values.yaml?token=s3cret"
	_, err := remote.Fetch(src)
	if err == nil {
		t.Fatal("first Fetch should fail when the GET request returns 429")
	}
	msg := err.Error()
	if strings.Contains(msg, "s3cret") {
		t.Errorf("error leaks credentials: %v", err)
	}
	if !strings.Contains(msg, "http code 429") || !strings.Contains(msg, server.URL+"/values.yaml") {
		t.Errorf("error lacks the status code or the URL: %v", err)
	}

	path, err := remote.Fetch(src)
	if err != nil {
		t.Fatalf("retry Fetch failed: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "complete body content" || gets.Load() != 2 {
		t.Fatalf("retry returned %q after %d GETs; want complete body content after 2 GETs", got, gets.Load())
	}
}

func TestHttpFileExistsReturnsErrorForUnreachableURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := server.URL
	server.Close()

	if err := HttpFileExists(url); err == nil {
		t.Fatal("HttpFileExists returned no error for an unreachable URL")
	}
}
