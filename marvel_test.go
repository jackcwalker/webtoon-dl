package main

import (
	"archive/zip"
	"bytes"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func mockMarvel(t *testing.T, handler func(*http.Request) string) *marvelClient {
	return &marvelClient{device: "device", token: "test", cookie: "session=fixture", http: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "www.marvelcomicsapp.com" {
			if strings.HasPrefix(r.URL.Path, "/api/v1/viewer/issues/") {
				if r.Header.Get("Cookie") != "session=fixture" || r.Header.Get("D-Comics-Token") != "test" {
					t.Fatal("missing viewer session")
				}
			} else if r.Header.Get("Cookie") != "" || r.Header.Get("D-Comics-Token") != "" {
				t.Fatal("viewer credentials on catalog request")
			}
			if r.Header.Get("D-Comics-Device-Id") != "device" {
				t.Fatal("missing session headers")
			}
		} else if r.Header.Get("Cookie") != "" || r.Header.Get("D-Comics-Token") != "" || r.Header.Get("D-Comics-Device-Id") != "" {
			t.Fatal("session sent outside Marvel")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(handler(r)))}, nil
	})}}
}

func TestMarvelPagination(t *testing.T) {
	c := mockMarvel(t, func(r *http.Request) string {
		if r.URL.Path != "/api/v1/series/4644/issues" || r.URL.Query().Get("sort") != "OLDEST" {
			t.Fatal(r.URL)
		}
		switch r.URL.Query().Get("offset") {
		case "0":
			return `{"success":true,"data":{"issues":[{"issueId":9}],"hasNext":true}}`
		case "1":
			return `{"success":true,"data":{"offset":1,"issues":[{"issueId":4}]}}`
		}
		t.Fatal(r.URL)
		return ""
	})
	issues, err := c.issues("series", "4644", 10)
	if err != nil || len(issues) != 2 || issues[0].IssueID != 9 || issues[1].IssueID != 4 {
		t.Fatal(issues, err)
	}
}

func TestMarvelViewerArchive(t *testing.T) {
	for _, layout := range []string{"horizontal", "vertical"} {
		var pngData bytes.Buffer
		if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 64, 64))); err != nil {
			t.Fatal(err)
		}
		c := mockMarvel(t, func(r *http.Request) string {
			if r.URL.Path == "/api/v1/viewer/issues/9" {
				return fmt.Sprintf(`{"success":true,"data":{"imageTokenEnabled":true,"imageToken":"exp=123~acl=/*","%s":{"pages":[{"imageUrl":"https://cdn.example/a?size=1"},{"imageUrl":"https://cdn.example/b"}]}}}`, layout)
			}
			if r.URL.Query().Get("__token__") != "exp=123~acl=/*" {
				t.Fatal("image token missing")
			}
			return pngData.String()
		})
		links, err := c.pages(9)
		if err != nil || len(links) != 2 || !strings.Contains(links[0], "/a?size=1&") || !strings.Contains(links[1], "/b?") {
			t.Fatal(links, err)
		}
		cbz, err := newCBZComicFile()
		if err != nil {
			t.Fatal(err)
		}
		for _, link := range links {
			if err := c.addPage(cbz, link); err != nil {
				t.Fatal(err)
			}
		}
		if err := cbz.zipWriter.Close(); err != nil {
			t.Fatal(err)
		}
		z, err := zip.NewReader(bytes.NewReader(cbz.buffer.Bytes()), int64(cbz.buffer.Len()))
		if err != nil || len(z.File) != 2 {
			t.Fatal("invalid archive", err)
		}
	}
}

func TestMarvelUnavailable(t *testing.T) {
	for _, body := range []string{`{"success":false,"error":{"code":"COM_0003"}}`, `{"success":true,"data":{}}`} {
		c := mockMarvel(t, func(*http.Request) string { return body })
		if _, err := c.pages(9); err == nil {
			t.Fatal("accepted unavailable issue")
		}
	}
}

func TestViewerDenialStopsWithoutRetry(t *testing.T) {
	calls := 0
	c := marvelClient{delay: time.Second, http: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 403, Body: http.NoBody}, nil
	})}}
	start := time.Now()
	if _, err := c.pages(1); err == nil || calls != 1 || c.next.Before(start.Add(c.delay)) {
		t.Fatal("expected a single denied request and a delay")
	}
}
